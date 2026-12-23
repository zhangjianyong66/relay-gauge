package modelcheck

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"
	"unicode"
)

const relaySyncBrowserLease = 30 * time.Second

type relaySyncBrowserTask struct {
	ConnectionID int64  `json:"connection_id"`
	StationID    int64  `json:"station_id"`
	StationName  string `json:"station_name"`
	SiteID       string `json:"site_id"`
	Origin       string `json:"origin"`
	Gateway      string `json:"gateway"`
}

type relaySyncBrowserWork struct {
	connection relayConnection
	task       relaySyncBrowserTask
	owner      string
	deadline   time.Time
	expired    bool
	timer      *time.Timer
	lease      uint64
	cooldown   *relaySyncCooldown
}

type relaySyncBrowserClaim struct {
	JobID           string             `json:"job_id"`
	Owner           string             `json:"owner"`
	BrowserParallel bool               `json:"browser_parallel"`
	ConnectionID    int64              `json:"connection_id"`
	Cooldown        *relaySyncCooldown `json:"cooldown,omitempty"`
}

type relaySyncBrowserFinish struct {
	JobID        string            `json:"job_id"`
	Owner        string            `json:"owner"`
	ConnectionID int64             `json:"connection_id"`
	Results      []relaySyncResult `json:"results"`
}

// A prepared browser connection has no imported groups yet and must not be
// included in a batch that updates existing stations.
func (s *store) listRelaySyncConnections() ([]relayConnection, error) {
	connections := []relayConnection{}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		connections, err = listRelaySyncConnections(ctx, tx)
		return err
	})
	return connections, err
}

func listRelaySyncConnections(ctx context.Context, tx *sql.Tx) ([]relayConnection, error) {
	connections := []relayConnection{}
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.station_id, s.name, c.provider,
		c.panel_url, c.base_url, c.account_id, c.revision, CASE WHEN c.provider=? THEN EXISTS (SELECT 1 FROM relay_newapi_access a WHERE a.connection_id=c.id)
 WHEN c.provider=? THEN EXISTS (SELECT 1 FROM relay_nexotoken_access a WHERE a.connection_id=c.id) ELSE c.session_ciphertext IS NOT NULL END
		FROM relay_connections AS c JOIN stations AS s ON s.id = c.station_id
		WHERE EXISTS (SELECT 1 FROM relay_group_bindings AS b WHERE b.connection_id = c.id)
		ORDER BY c.id`, browserNewAPIProvider, nexoTokenBrowserSite.provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var connected bool
		connection, err := scanRelayConnection(rows, &connected)
		if err != nil {
			return nil, err
		}
		connection.Connected = connected
		connection.Personal = supportsAccess(connection.Provider) && connected
		connections = append(connections, connection)
	}
	return connections, rows.Err()
}

func relaySyncBrowserTaskForConnection(connection relayConnection) (relaySyncBrowserTask, bool) {
	if connection.Personal {
		return relaySyncBrowserTask{}, false
	}
	site, ok := browserRelaySiteForConnection(connection)
	if !ok || connection.ID <= 0 || connection.StationID <= 0 {
		return relaySyncBrowserTask{}, false
	}
	return relaySyncBrowserTask{ConnectionID: connection.ID, StationID: connection.StationID,
		StationName: connection.Name, SiteID: site.id, Origin: site.origin, Gateway: connection.BaseURL}, true
}

// The caller holds job.mu. Timers make an abandoned job pause even when no
// browser is polling its status.
func (job *relaySyncJob) startBrowserWork(work *relaySyncBrowserWork, duration time.Duration) {
	if work.timer != nil {
		work.timer.Stop()
	}
	job.UpdatedAt = job.now()
	work.deadline = job.UpdatedAt.Add(duration)
	work.expired = false
	work.lease++
	if job.shared {
		return
	}
	lease := work.lease
	work.timer = time.AfterFunc(duration, func() {
		job.mu.Lock()
		defer job.mu.Unlock()
		if job.browser[work.task.ConnectionID] == work && work.lease == lease {
			job.expireBrowserWork(job.now())
		}
	})
}

func (job *relaySyncJob) expireBrowserWork(now time.Time) {
	if job.Status != "running" || len(job.browser) == 0 {
		return
	}
	hasLiveWork := false
	for id, work := range job.browser {
		if work.expired {
			continue
		}
		if now.Before(work.deadline) {
			hasLiveWork = true
			continue
		}
		work.expired = true
		if work.timer != nil {
			work.timer.Stop()
		}
		if !job.browserParallel {
			job.abandonBrowserOwner(work.owner)
		}
		work.owner = ""
		job.setStationGroup(id, "")
		job.UpdatedAt = now
	}
	if !hasLiveWork {
		job.Status, job.UpdatedAt = "paused", now
		job.abandonBrowserOwner(job.browserOwner)
		job.browserOwner = ""
	}
}

func (job *relaySyncJob) abandonBrowserOwner(owner string) {
	if owner == "" {
		return
	}
	if job.browserAbandoned == nil {
		job.browserAbandoned = make(map[string]bool)
	}
	job.browserAbandoned[owner] = true
}

func (job *relaySyncJob) resumeBrowserWork(input relaySyncStart) {
	job.only, job.interrupted = 0, false
	job.Status = "running"
	job.browserParallel, job.browserOwner = input.BrowserParallel, input.Owner
	var requeued []relayConnection
	keptBrowser := false
	job.active = slices.DeleteFunc(job.active, func(station relaySyncStation) bool {
		work := job.browser[station.ConnectionID]
		if work == nil {
			return false
		}
		if !job.browserParallel && keptBrowser {
			requeued = append(requeued, work.connection)
			delete(job.browser, station.ConnectionID)
			return true
		}
		keptBrowser = true
		job.startBrowserWork(work, relaySyncBrowserLease)
		return false
	})
	job.pending = slices.Insert(job.pending, 0, requeued...)
}

func validRelaySyncOwner(owner string) bool {
	return owner != "" && len(owner) <= 128 && strings.TrimSpace(owner) == owner &&
		!strings.ContainsFunc(owner, unicode.IsControl)
}

func (s *relayService) browserSyncJob(id, owner string) (*relaySyncJob, error) {
	if id == "" || !validRelaySyncOwner(owner) {
		return nil, validationError("浏览器更新任务或页面标识无效。")
	}
	s.mu.Lock()
	job := s.syncJob
	s.mu.Unlock()
	if job == nil || job.ID != id {
		return nil, validationError("没有找到此轮更新，请刷新更新状态。")
	}
	return job, nil
}

func (s *relayService) claimBrowserSync(input relaySyncBrowserClaim) (map[string]any, error) {
	if input.ConnectionID < 0 || (input.ConnectionID != 0 && !input.BrowserParallel) {
		return nil, validationError("浏览器更新任务参数无效。")
	}
	if input.Cooldown != nil && (input.ConnectionID <= 0 || !input.BrowserParallel ||
		input.Cooldown.RetryUntil <= 0 || input.Cooldown.ProcessedGroups < 0 || input.Cooldown.TotalGroups < 0 ||
		input.Cooldown.ProcessedGroups > input.Cooldown.TotalGroups || input.Cooldown.Recoveries < 1 || input.Cooldown.Recoveries > 3) {
		return nil, validationError("浏览器更新限流状态无效。")
	}
	var task any
	var cooldown *relaySyncCooldown
	err := s.changeBrowserSyncJob(input.JobID, input.Owner, func(job *relaySyncJob) error {
		job.expireBrowserWork(job.now())
		if job.Status != "running" || job.browserAbandoned[input.Owner] || job.browserParallel != input.BrowserParallel ||
			(job.browserOwner != "" && job.browserOwner != input.Owner) {
			return nil
		}
		claim := func(work *relaySyncBrowserWork) error {
			if input.Cooldown != nil {
				copy := *input.Cooldown
				work.cooldown = &copy
			} else {
				work.cooldown = nil
			}
			cooldown = work.cooldown
			if job.shared {
				key := batchBrowserStationKey(job.ID, input.Owner, work.task.ConnectionID)
				ready, err := s.renewBrowserStation(key, "", work.owner != "")
				if err != nil {
					return err
				}
				if !ready {
					if work.owner == "" {
						job.startBrowserWork(work, relaySyncBrowserLease)
					} else {
						work.deadline = job.now()
						job.expireBrowserWork(job.now())
					}
					return nil
				}
			}
			if cooldown != nil && cooldown.RetryUntil <= job.now().UnixMilli() {
				work.cooldown = nil
				cooldown = nil
			}
			job.startBrowserWork(work, relaySyncBrowserLease)
			work.owner = input.Owner
			task = work.task
			return nil
		}
		if input.ConnectionID != 0 {
			work := job.browser[input.ConnectionID]
			if work != nil && !work.expired && work.owner == input.Owner {
				return claim(work)
			}
			return nil
		}
		for _, station := range job.active {
			work := job.browser[station.ConnectionID]
			if work != nil && !work.expired && (work.owner == "" || (!job.browserParallel && work.owner == input.Owner)) {
				if err := claim(work); err != nil {
					return err
				}
				if task != nil {
					break
				}
			}
		}
		return nil
	})
	result := map[string]any{"task": task}
	if cooldown != nil {
		result["cooldown"] = cooldown
	}
	return result, err
}

func (s *relayService) validateBrowserSyncTask(jobID, owner string, connectionID int64, groupName ...string) error {
	return s.changeBrowserSyncJob(jobID, owner, func(job *relaySyncJob) error {
		if _, err := job.validateBrowserTask(owner, connectionID); err != nil {
			return err
		}
		if len(groupName) > 0 {
			job.setStationGroup(connectionID, groupName[0])
			job.UpdatedAt = job.now()
		}
		return nil
	})
}

func (job *relaySyncJob) validateBrowserTask(owner string, connectionID int64) (*relaySyncBrowserWork, error) {
	job.expireBrowserWork(job.now())
	work := job.browser[connectionID]
	if job.Status != "running" || work == nil || work.expired || work.owner != owner {
		return nil, validationError("浏览器更新任务已暂停或由其他页面处理，请刷新更新状态。")
	}
	return work, nil
}

func (s *relayService) finishBrowserSync(input relaySyncBrowserFinish) (map[string]any, error) {
	if input.ConnectionID <= 0 || input.Results == nil || len(input.Results) == 0 || len(input.Results) > 2000 {
		return nil, validationError("浏览器更新结果无效。")
	}
	for _, result := range input.Results {
		if !validBrowserSyncResult(result) {
			return nil, validationError("浏览器更新结果无效。")
		}
	}
	var result map[string]any
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	key := batchBrowserStationKey(input.JobID, input.Owner, input.ConnectionID)
	err := s.changeBrowserSyncJob(input.JobID, input.Owner, func(job *relaySyncJob) error {
		if job.browserDone[input.ConnectionID] == input.Owner {
			result = job.viewLocked()
			return nil
		}
		work, err := job.validateBrowserTask(input.Owner, input.ConnectionID)
		if err != nil {
			return err
		}
		if job.shared {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, release, err = s.useBrowserStation(ctx, key, "")
			if err != nil {
				return err
			}
		}
		if work.timer != nil {
			work.timer.Stop()
		}
		normalizeBrowserResults(work.task, input.Results)
		if job.browserDone == nil {
			job.browserDone = make(map[int64]string)
		}
		job.browserDone[input.ConnectionID] = input.Owner
		delete(job.browser, input.ConnectionID)
		s.finishRelaySyncStation(job, input.ConnectionID, input.Results)
		result = job.viewLocked()
		return nil
	})
	if err == nil && s.useSharedRelaySync() {
		s.releaseBrowserStation(key, "")
	}
	return result, err
}

func validBrowserSyncResult(result relaySyncResult) bool {
	// Older browsers can finish a shared job with channel results during an upgrade.
	switch result.Status {
	case "updated", "added", "multiplier_changed", "unavailable", "failed", "disconnected", "channel_pending", "models_pending", "prerequisite_pending", "unsupported", "skipped", "rate_limited", "paced":
	default:
		return false
	}
	if result.Kind != "" && result.Kind != "station" && result.Kind != "group" && result.Kind != "channel" {
		return false
	}
	for _, value := range []string{result.GroupName, result.Message, result.Error, result.Detail, result.OldValue, result.NewValue} {
		if len(value) > 4096 {
			return false
		}
	}
	if (result.Status == "rate_limited" || result.Status == "paced") && (result.Code != "site_"+result.Status || result.RetryUntil <= 0 || result.RetryUntil > 8640000000000000 ||
		result.ProcessedGroups < 0 || result.TotalGroups < 0 || result.Recoveries < 0 ||
		result.Recoveries > 3 || result.ProcessedGroups > result.TotalGroups || (result.Kind != "" && result.Kind != "station")) {
		return false
	}
	return true
}

func normalizeBrowserResults(task relaySyncBrowserTask, results []relaySyncResult) {
	for i, result := range results {
		result.StationName = task.StationName
		if result.Kind == "" {
			result.Kind = "station"
			if result.GroupName != "" {
				result.Kind = "group"
			}
		}
		result.StationID, result.SiteID, result.Origin = task.StationID, "", ""
		if result.Kind == "station" && result.GroupName == "" &&
			(result.Status == "disconnected" || result.Status == "failed") &&
			(result.Code == "permission_required" || result.Code == "login_required") {
			result.StationID, result.SiteID, result.Origin = task.StationID, task.SiteID, task.Origin
		} else if result.Status != "rate_limited" && result.Status != "paced" {
			result.Code = ""
		}
		// Shuai can report an expired session before the website redirects to its login page.
		shuaiLogin := result.SiteID == shuaiBrowserSite.id && result.Origin == shuaiBrowserSite.origin
		if result.Code == "login_required" && (shuaiLogin || result.LoginPath == "/sign-in") {
			result.LoginPath = "/sign-in"
		} else {
			result.LoginPath = ""
		}
		results[i] = result
	}
}
