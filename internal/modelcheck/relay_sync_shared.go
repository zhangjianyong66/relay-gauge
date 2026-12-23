package modelcheck

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"slices"
	"time"
)

type storedRelaySyncJob struct {
	Only                int64
	Interrupted         bool
	Servers             map[int64]relayConnection
	StationResultsSaved bool
	RetryStationID      int64
	ID                  string
	Status              string
	Processed           int
	Total               int
	Results             []relaySyncResult
	UpdatedAt           time.Time
	Active              []relaySyncStation
	Pending             []relayConnection
	Browser             map[int64]storedRelayBrowserWork
	BrowserParallel     bool
	BrowserOwner        string
	BrowserAbandoned    map[string]bool
	BrowserDone         map[int64]string
	ServerOwners        map[int64]string
}

type storedRelayBrowserWork struct {
	Connection relayConnection
	Task       relaySyncBrowserTask
	Owner      string
	Deadline   time.Time
	Expired    bool
	Cooldown   *relaySyncCooldown
}

func (job *relaySyncJob) now() time.Time {
	if job.shared {
		return job.clock
	}
	return time.Now()
}

func loadSharedRelaySync(data []byte, now time.Time) (*relaySyncJob, error) {
	var saved storedRelaySyncJob
	if len(data) != 0 {
		if err := json.Unmarshal(data, &saved); err != nil {
			return nil, err
		}
	}
	job := &relaySyncJob{
		only: saved.Only, interrupted: saved.Interrupted, servers: saved.Servers, legacyBatch: !saved.StationResultsSaved, RetryStationID: saved.RetryStationID, shared: true, clock: now, ID: saved.ID, Status: saved.Status, Processed: saved.Processed,
		Total: saved.Total, Results: saved.Results, UpdatedAt: saved.UpdatedAt, active: saved.Active, pending: saved.Pending,
		browserParallel: saved.BrowserParallel, browserOwner: saved.BrowserOwner, browserAbandoned: saved.BrowserAbandoned,
		browserDone: saved.BrowserDone, serverOwners: saved.ServerOwners, browser: make(map[int64]*relaySyncBrowserWork),
	}
	if job.serverOwners == nil {
		job.serverOwners = make(map[int64]string)
	}
	for id, work := range saved.Browser {
		job.browser[id] = &relaySyncBrowserWork{
			connection: work.Connection, task: work.Task, owner: work.Owner, deadline: work.Deadline, expired: work.Expired, cooldown: work.Cooldown,
		}
	}
	return job, nil
}

func (job *relaySyncJob) encodeShared() ([]byte, error) {
	saved := storedRelaySyncJob{Only: job.only, Interrupted: job.interrupted, Servers: job.servers, StationResultsSaved: true, RetryStationID: job.RetryStationID,
		ID: job.ID, Status: job.Status, Processed: job.Processed, Total: job.Total,
		Results: job.Results, UpdatedAt: job.UpdatedAt, Active: job.active, Pending: job.pending,
		BrowserParallel: job.browserParallel, BrowserOwner: job.browserOwner, BrowserAbandoned: job.browserAbandoned,
		BrowserDone: job.browserDone, ServerOwners: job.serverOwners, Browser: make(map[int64]storedRelayBrowserWork, len(job.browser)),
	}
	for id, work := range job.browser {
		saved.Browser[id] = storedRelayBrowserWork{
			Connection: work.connection, Task: work.task, Owner: work.owner, Deadline: work.deadline, Expired: work.expired, Cooldown: work.cooldown,
		}
	}
	return json.Marshal(saved)
}

func (s *relayService) useSharedRelaySync() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db != nil && s.syncJob == nil
}

// The database serializes each state transition. Remote work is dispatched only
// after committing its owner and slot, so it never holds the batch row open.
func (s *relayService) changeSharedRelaySync(change func(context.Context, *sql.Tx, *relaySyncJob) error) error {
	return s.changeSharedRelaySyncContext(context.Background(), change)
}

func (s *relayService) changeSharedRelaySyncContext(parent context.Context, change func(context.Context, *sql.Tx, *relaySyncJob) error) error {
	var job *relaySyncJob
	err := s.db.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		var data []byte
		var clock string
		if err := tx.QueryRowContext(ctx, `SELECT state, CAST(UTC_TIMESTAMP(6) AS CHAR)
			FROM relay_sync_batch WHERE id = 1 FOR UPDATE`).Scan(&data, &clock); err != nil {
			return err
		}
		now, err := time.Parse("2006-01-02 15:04:05.999999", clock)
		if err != nil {
			return err
		}
		job, err = loadSharedRelaySync(data, now)
		if err != nil {
			return err
		}
		if job.legacyBatch {
			if err := seedLegacyStationResults(ctx, tx, job); err != nil {
				return err
			}
		}
		job.expireBrowserWork(now)
		if err := s.recoverSharedRelayStations(ctx, tx, job); err != nil {
			return err
		}
		if job.Status == "running" && slices.ContainsFunc(job.pending, func(c relayConnection) bool { return c.ResumeAt > 0 && c.ResumeAt <= now.UnixMilli() }) {
			s.startQueuedRelaySync(job)
		}
		if err := job.flushStationResults(ctx, tx); err != nil {
			return err
		}
		if err := change(ctx, tx, job); err != nil {
			return err
		}
		if err := job.flushStationResults(ctx, tx); err != nil {
			return err
		}
		if job.ID == "" {
			return nil
		}
		encoded, err := job.encodeShared()
		if err != nil {
			return err
		}
		if slices.Equal(encoded, data) {
			return nil
		}
		_, err = tx.ExecContext(ctx, "UPDATE relay_sync_batch SET state = ? WHERE id = 1", encoded)
		return err
	})
	if err != nil {
		return err
	}
	for _, connection := range job.dispatch {
		go s.runRelaySyncStation(job, connection)
	}
	return nil
}

func (s *relayService) recoverSharedRelayStations(ctx context.Context, tx *sql.Tx, job *relaySyncJob) error {
	alive := map[string]bool{s.db.instanceID: true}
	checked := map[string]bool{s.db.instanceID: true}
	for _, station := range slices.Clone(job.active) {
		owner := job.serverOwners[station.ConnectionID]
		if owner == "" {
			continue
		}
		if !checked[owner] {
			var running bool
			if err := tx.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?) IS NOT NULL", instanceLockPrefix+owner).Scan(&running); err != nil {
				return err
			}
			alive[owner], checked[owner] = running, true
		}
		if !alive[owner] {
			id := station.ConnectionID
			c, ok := job.servers[id]
			// The first group may have created a station since this slot
			// was dispatched. Older batches also lack server slot metadata.
			if !ok || c.StationID == 0 {
				var connected bool
				current, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`,
                session_ciphertext IS NOT NULL FROM relay_connections WHERE id=?`, id), &connected)
				if err != nil && err != sql.ErrNoRows {
					return err
				}
				if err == nil {
					current.Personal = supportsAccess(current.Provider)
					current.Recoveries = c.Recoveries
					c = current
				} else {
					c = relayConnection{ID: id, StationID: station.StationID, Name: station.StationName}
				}
			}
			delete(job.serverOwners, id)
			delete(job.servers, id)
			job.active = slices.DeleteFunc(job.active, func(a relaySyncStation) bool { return a.ConnectionID == id })
			job.pending = append(job.pending, c)
			job.interrupted = true
			job.UpdatedAt = job.now()
		}
	}
	if job.interrupted && len(job.active) == 0 {
		job.Status = "paused"
	}
	return nil
}

func (s *relayService) startSharedRelaySync(input relaySyncStart) (map[string]any, error) {
	var result map[string]any
	err := s.changeSharedRelaySync(func(ctx context.Context, tx *sql.Tx, job *relaySyncJob) error {
		resetTarget := func(id int64) error {
			if !input.ForceFull {
				return nil
			}
			// A paused batch does not own a station lease. A manual sync may have acquired it.
			lock, err := s.lockRelayStation(ctx, id, false)
			if err != nil {
				return err
			}
			if lock == nil {
				return validationError("站点正在同步，请稍后再试。")
			}
			defer lock.release()
			_, err = tx.ExecContext(ctx, "DELETE FROM relay_browser_progress WHERE connection_id=?", id)
			return err
		}
		if input.ResumeStation {
			if job.Status != "paused" || job.ID != input.JobID || job.browserAbandoned[input.Owner] {
				return validationError("更新批次已变化，请刷新后重试。")
			}
			// Release expired slots back into the queue before selecting one station.
			job.active = slices.DeleteFunc(job.active, func(a relaySyncStation) bool {
				w := job.browser[a.ConnectionID]
				if w == nil || !w.expired {
					return false
				}
				job.pending = append(job.pending, w.connection)
				delete(job.browser, a.ConnectionID)
				return true
			})
			i := slices.IndexFunc(job.pending, func(c relayConnection) bool { return c.StationID == input.StationID })
			if i < 0 || len(job.active) > 0 {
				return validationError("站点不在暂停队列中或仍有任务运行。")
			}
			target := job.pending[i]
			if err := resetTarget(target.ID); err != nil {
				return err
			}
			job.resumeBrowserWork(input)
			job.only = target.ID
			s.startQueuedRelaySync(job)
			result = job.viewLocked()
			result["browser_owned"] = true
			return nil
		}
		if input.StationID == 0 {
			switch job.Status {
			case "running":
				result = job.viewLocked()
				result["browser_owned"] = job.browserOwner == input.Owner
				return nil
			case "paused":
				if job.browserAbandoned[input.Owner] {
					return validationError("浏览器更新页面已过期，请重新继续更新。")
				}
				job.resumeBrowserWork(input)
				s.startQueuedRelaySync(job)
				result = job.viewLocked()
				result["browser_owned"] = job.browserOwner == input.Owner
				return nil
			}
		} else if job.Status != "completed" || job.ID != input.JobID {
			return validationError("更新批次已变化，请刷新后重试。")
		}
		connections, err := listRelaySyncConnections(ctx, tx)
		if err != nil {
			return err
		}
		previous := &relaySyncJob{ID: job.ID, Status: job.Status, Total: job.Total, Results: job.Results}
		var token [12]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		*job = relaySyncJob{ID: hex.EncodeToString(token[:]), Status: "running", Total: len(connections), Results: []relaySyncResult{},
			UpdatedAt: job.now(), pending: connections, browserParallel: input.BrowserParallel, browserOwner: input.Owner,
			shared: true, clock: job.clock, serverOwners: make(map[int64]string)}
		if input.StationID > 0 {
			if err := job.seedRetry(input, previous, connections); err != nil {
				return err
			}
			if err := resetTarget(job.pending[0].ID); err != nil {
				return err
			}
		}
		s.startQueuedRelaySync(job)
		result = job.viewLocked()
		result["browser_owned"] = job.browserOwner == input.Owner
		return nil
	})
	return result, err
}

func (s *relayService) sharedRelaySyncStatus(id string) (map[string]any, error) {
	var result map[string]any
	err := s.changeSharedRelaySync(func(ctx context.Context, tx *sql.Tx, job *relaySyncJob) error {
		nexo, err := accessViews(ctx, tx, nexoTokenBrowserSite.provider)
		if err != nil {
			return err
		}
		views, err := accessViews(ctx, tx, browserNewAPIProvider)
		if err != nil {
			return err
		}
		flags, err := browserStationFlags(ctx, tx)
		if err != nil {
			return err
		}
		statuses, err := readStationSyncStatuses(ctx, tx)
		if err != nil {
			return err
		}
		if job.ID == "" {
			result = map[string]any{"nexotoken_access": nexo, "newapi_access": views, "browser_stations": flags, "station_statuses": statuses, "status": "idle", "processed": 0, "total": 0, "results": []relaySyncResult{}, "active_stations": []relaySyncStation{}}
			return nil
		}
		if id != "" && id != job.ID {
			return validationError("没有找到正在运行或最近完成的更新。")
		}
		result = job.viewLocked()
		result["newapi_access"] = views
		result["nexotoken_access"] = nexo
		result["browser_stations"] = flags
		result["station_statuses"] = statuses
		return nil
	})
	return result, err
}

func (s *relayService) updateSharedRelaySyncGroup(id string, connectionID int64, groupName string) {
	err := s.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, job *relaySyncJob) error {
		if job.ID == id && job.serverOwners[connectionID] == s.db.instanceID {
			job.setStationGroup(connectionID, groupName)
			job.UpdatedAt = job.now()
		}
		return nil
	})
	if err != nil {
		slog.Error("relay_sync.progress_write_failed", "event", "relay_sync.progress_write_failed", "error", err.Error())
	}
}

func (s *relayService) finishSharedRelaySyncStation(id string, connectionID int64, results []relaySyncResult) {
	err := s.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, job *relaySyncJob) error {
		if job.ID == id && job.serverOwners[connectionID] == s.db.instanceID {
			s.finishRelaySyncStation(job, connectionID, results)
		}
		return nil
	})
	if err != nil {
		slog.Error("relay_sync.result_write_failed", "event", "relay_sync.result_write_failed", "error", err.Error())
	}
}

func (s *relayService) changeBrowserSyncJob(id, owner string, change func(*relaySyncJob) error) error {
	if s.useSharedRelaySync() {
		if id == "" || !validRelaySyncOwner(owner) {
			return validationError("浏览器更新任务或页面标识无效。")
		}
		return s.changeSharedRelaySync(func(_ context.Context, _ *sql.Tx, job *relaySyncJob) error {
			if job.ID != id {
				return validationError("没有找到此轮更新，请刷新更新状态。")
			}
			return change(job)
		})
	}
	job, err := s.browserSyncJob(id, owner)
	if err != nil {
		return err
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	return change(job)
}
