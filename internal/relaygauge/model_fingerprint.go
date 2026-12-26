package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	fingerprintQuestionSetSHA256 = "73c3976a80e38d3a68aca3182ea92c21c0b618e12cb86f684f58d3ad8443489c"
	fingerprintQueueTimeout      = 5 * time.Minute
	fingerprintTotalTimeout      = 5 * time.Minute
	fingerprintIdleTimeout       = time.Minute
)

type fingerprintRunner func(context.Context, fingerprintTask) (fingerprintResult, error)

type fingerprintPackage struct {
	Version    string
	Candidates []string
	Metadata   []fingerprintCandidateMetadata
	Calibrated bool
	Directory  string
	Digest     string
}

type fingerprintCandidateMetadata struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Family      string `json:"family"`
	FamilyName  string `json:"family_name"`
}

var fingerprintVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

type fingerprintTask struct {
	Package    fingerprintPackage
	Parameters fingerprintParameters
	Price      fingerprintPrice
	runner     fingerprintRunner
	ID         int64
	WorkID     int64
	StationID  int64
	GroupID    int64
	Model      string
	BaseURL    string
	APIKey     string
	Relay      bool
	Route      egressSnapshot
	Total      time.Duration
	Idle       time.Duration
	progress   func(fingerprintResult)
	authorize  func(context.Context, int) error
	ctx        context.Context
	cancel     context.CancelFunc
}

type fingerprintRunView struct {
	PackageVersion  string          `json:"package_version"`
	SourceRoute     json.RawMessage `json:"source_route"`
	SamplingRoute   json.RawMessage `json:"sampling_route"`
	Parameters      json.RawMessage `json:"parameters"`
	Price           json.RawMessage `json:"price"`
	Result          json.RawMessage `json:"result"`
	QueueMS         int64           `json:"queue_timeout_ms"`
	TotalMS         int64           `json:"total_timeout_ms"`
	IdleMS          int64           `json:"idle_timeout_ms"`
	ID              int64           `json:"id"`
	WorkID          int64           `json:"work_id"`
	StationID       int64           `json:"station_id"`
	GroupID         int64           `json:"group_id"`
	Model           string          `json:"model"`
	Status          string          `json:"status"`
	Error           *string         `json:"error"`
	CreatedAt       time.Time       `json:"created_at"`
	StartedAt       *time.Time      `json:"started_at"`
	FinishedAt      *time.Time      `json:"finished_at"`
	CancelRequested bool            `json:"cancel_requested"`
}

type fingerprintPackageView struct {
	Enabled  bool   `json:"enabled"`
	Version  string `json:"version,omitempty"`
	Digest   string `json:"digest,omitempty"`
	Pending  string `json:"pending_version,omitempty"`
	Ready    int    `json:"ready_nodes"`
	Required int    `json:"required_nodes"`
}

type fingerprintRouteSnapshot struct {
	Mode     string `json:"mode"`
	NodeID   string `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	Name     string `json:"name,omitempty"`
	Version  int64  `json:"version"`
}

type fingerprintParameters struct {
	Protocol          string `json:"protocol"`
	ReasoningEffort   string `json:"reasoning_effort"`
	MaxOutputTokens   int    `json:"max_output_tokens"`
	Store             bool   `json:"store"`
	Stream            bool   `json:"stream"`
	QuestionSetSHA256 string `json:"question_set_sha256"`
	PackageDigest     string `json:"package_digest,omitempty"`
	Calibrated        bool   `json:"calibrated"`
}

var errFingerprintDisabled = validationError("模型指纹旁证尚未启用。")

func (s *store) fingerprintAvailable() bool {
	return s.fingerprintPackageStatus().Enabled
}

func (s *store) fingerprintRoute(route egressSnapshot) fingerprintRouteSnapshot {
	return fingerprintRouteSnapshot{Mode: route.mode(), NodeName: s.nodeID, NodeID: route.id, Name: route.name, Version: route.version}
}

func (s *store) previewFingerprintRoute(workID int64) (*fingerprintRouteSnapshot, error) {
	var route egressSnapshot
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var stationID int64
		if err := tx.QueryRowContext(ctx, `SELECT station_id FROM runs WHERE id=? AND status='success' AND html IS NOT NULL`, workID).Scan(&stationID); err != nil {
			return err
		}
		var err error
		route, err = s.siteEgressNode(ctx, tx, stationID)
		return err
	})
	if err != nil {
		return nil, validationError("当前采样路线不可用。")
	}
	snapshot := s.fingerprintRoute(route)
	return &snapshot, nil
}

func validFingerprintSubmissionID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	compact := strings.ReplaceAll(value, "-", "")
	if len(compact) != 32 {
		return false
	}
	_, err := hex.DecodeString(compact)
	return err == nil
}

func (s *store) loadFingerprintTarget(ctx context.Context, tx *sql.Tx, workID int64, task *fingerprintTask, source *fingerprintRouteSnapshot) error {
	var sealed []byte
	var unavailable, relay bool
	err := tx.QueryRowContext(ctx, `SELECT r.station_id,sg.id,r.model,
		COALESCE(generation.base_url,s.base_url),sgs.ciphertext,
		COALESCE(b.unavailable,0),b.group_id IS NOT NULL OR generation.base_url IS NOT NULL,
		IF(b.group_id IS NULL,sg.multiplier,q.multiplier),
		COALESCE(DATE_FORMAT(qt.updated_at,'%Y-%m-%dT%H:%i:%s.%fZ'),''),
		COALESCE(rd.egress_mode,''),COALESCE(rd.proxy_name,''),COALESCE(rd.node_name,'')
		FROM runs r JOIN run_groups rg ON rg.run_id=r.id
		JOIN stations s ON s.id=r.station_id
		JOIN station_groups sg ON sg.id=rg.group_id AND sg.station_id=r.station_id
		JOIN station_group_secrets sgs ON sgs.group_id=sg.id
		LEFT JOIN relay_group_bindings b ON b.group_id=sg.id
		LEFT JOIN relay_group_quotes q ON q.group_id=sg.id
		LEFT JOIN relay_quote_times qt ON qt.group_id=q.group_id AND qt.multiplier=q.multiplier
		LEFT JOIN station_generation_settings generation ON generation.station_id=s.id
		LEFT JOIN run_request_details rd ON rd.run_id=r.id
		WHERE r.id=? AND r.status='success' AND r.html IS NOT NULL AND sg.active=1 FOR UPDATE`, workID).
		Scan(&task.StationID, &task.GroupID, &task.Model, &task.BaseURL, &sealed,
			&unavailable, &relay, &task.Price.Multiplier, &task.Price.QuoteUpdatedAt, &source.Mode, &source.Name, &source.NodeName)
	if errors.Is(err, sql.ErrNoRows) {
		return validationError("作品不存在、尚不可评审或原分组已不可用。")
	}
	if err != nil {
		return err
	}
	if unavailable {
		return errRelayGroupUnavailable
	}
	if err := validateGPTModel(task.Model); err != nil {
		return err
	}
	task.APIKey, err = s.decryptGroupKey(task.GroupID, sealed)
	if err != nil {
		return err
	}
	task.WorkID = workID
	task.Relay = relay
	task.Route, err = s.siteEgressNode(ctx, tx, task.StationID)
	if err != nil {
		return err
	}
	return nil
}

func (s *store) recheckFingerprintTarget(ctx context.Context, tx *sql.Tx, task fingerprintTask) error {
	var current fingerprintTask
	if err := s.loadFingerprintTarget(ctx, tx, task.WorkID, &current, &fingerprintRouteSnapshot{}); err != nil {
		return err
	}
	if current.StationID != task.StationID || current.GroupID != task.GroupID || current.Model != task.Model ||
		current.BaseURL != task.BaseURL || current.Relay != task.Relay || current.APIKey != task.APIKey ||
		current.Route.auto != task.Route.auto || current.Route.id != task.Route.id || current.Route.version != task.Route.version {
		return validationError("模型指纹采样目标已失效。")
	}
	return nil
}

func (s *store) startFingerprintRun(workID int64, submissionID string) (int64, error) {
	if workID <= 0 || !validFingerprintSubmissionID(submissionID) {
		return 0, validationError("作品或提交编号无效。")
	}
	submissionID = strings.ToLower(submissionID)
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return 0, errStoreUnavailable
	}

	var task fingerprintTask
	var runID int64
	var created bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT id,COALESCE(source_work_id,0) FROM model_fingerprint_runs WHERE submission_id=?`, submissionID).
			Scan(&runID, &task.WorkID)
		if err == nil {
			if task.WorkID != workID {
				return validationError("提交编号已用于另一份作品。")
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		active, err := s.readFingerprintRelease(ctx, tx)
		if err != nil {
			return err
		}
		task.Package, task.runner = s.localFingerprintRelease(active)
		if task.runner == nil {
			return errFingerprintDisabled
		}
		task.Package.Candidates = slices.Clone(task.Package.Candidates)
		task.Package.Metadata = slices.Clone(task.Package.Metadata)

		var sourceRoute fingerprintRouteSnapshot
		if err := s.loadFingerprintTarget(ctx, tx, workID, &task, &sourceRoute); err != nil {
			return err
		}
		var occupied bool
		if err := tx.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM generation_jobs WHERE group_id=? AND phase IN ('queued','running')) OR
			EXISTS(SELECT 1 FROM auto_pelican_targets WHERE group_id=? AND run_id IS NULL) OR
			EXISTS(SELECT 1 FROM model_fingerprint_runs WHERE group_id=? AND status IN ('queued','running'))`,
			task.GroupID, task.GroupID, task.GroupID).Scan(&occupied); err != nil {
			return err
		}
		if occupied {
			return errGroupRunActive
		}
		task.Total = fingerprintTotalTimeout
		task.Idle = fingerprintIdleTimeout
		samplingRoute := s.fingerprintRoute(task.Route)
		sourceJSON, err := json.Marshal(sourceRoute)
		if err != nil {
			return err
		}
		samplingJSON, err := json.Marshal(samplingRoute)
		if err != nil {
			return err
		}
		task.Parameters = fingerprintParameters{
			Protocol: "responses", ReasoningEffort: "low", MaxOutputTokens: 4096,
			Store: false, Stream: true, QuestionSetSHA256: fingerprintQuestionSetSHA256,
			PackageDigest: task.Package.Digest, Calibrated: task.Package.Calibrated,
		}
		parametersJSON, err := json.Marshal(task.Parameters)
		if err != nil {
			return err
		}
		var priceJSON sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT data FROM official_model_prices WHERE model=?", priceModel(task.Model)).Scan(&priceJSON); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if priceJSON.Valid {
			var official modelPrice
			if err := json.Unmarshal([]byte(priceJSON.String), &official); err != nil {
				return err
			}
			task.Price.Rate, task.Price.Version = official.Active, official.Version
		}
		price, err := json.Marshal(task.Price)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO model_fingerprint_runs
			(submission_id,source_work_id,station_id,group_id,model,initiator,accepted_instance,base_url,
			source_egress_json,sampling_egress_json,parameters_json,question_set_sha256,package_version,price_json,
			queue_timeout_ms,total_timeout_ms,idle_timeout_ms,status)
			VALUES (?,?,?,?,?,'workspace_admin',?,?,?,?,?,?,?,?,?,?,?,'queued')`, submissionID, workID,
			task.StationID, task.GroupID, task.Model, s.instanceID, task.BaseURL, sourceJSON, samplingJSON,
			parametersJSON, fingerprintQuestionSetSHA256, task.Package.Version, price, fingerprintQueueTimeout.Milliseconds(),
			task.Total.Milliseconds(), task.Idle.Milliseconds())
		if err != nil {
			return err
		}
		runID, err = result.LastInsertId()
		created = err == nil
		return err
	})
	if err != nil {
		return 0, err
	}
	if created {
		task.ID = runID
		s.fingerprintPending[runID] = task
		s.wakeScheduler()
	}
	return runID, nil
}

func (s *store) fingerprintRunsForWork(workID int64) ([]fingerprintRunView, error) {
	if workID <= 0 {
		return nil, validationError("作品编号无效。")
	}
	runs := []fingerprintRunView{}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,source_work_id,station_id,group_id,model,status,COALESCE((SELECT reason FROM model_fingerprint_stops WHERE run_id=model_fingerprint_runs.id),error),created_at,started_at,finished_at,
			package_version,source_egress_json,sampling_egress_json,parameters_json,price_json,COALESCE(result_json,'null'),
			queue_timeout_ms,total_timeout_ms,idle_timeout_ms,
			EXISTS(SELECT 1 FROM model_fingerprint_cancel_requests c WHERE c.run_id=model_fingerprint_runs.id)
			FROM model_fingerprint_runs WHERE source_work_id=? ORDER BY id`, workID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var run fingerprintRunView
			if err := rows.Scan(&run.ID, &run.WorkID, &run.StationID, &run.GroupID, &run.Model, &run.Status,
				&run.Error, &run.CreatedAt, &run.StartedAt, &run.FinishedAt, &run.PackageVersion, &run.SourceRoute,
				&run.SamplingRoute, &run.Parameters, &run.Price, &run.Result, &run.QueueMS, &run.TotalMS, &run.IdleMS,
				&run.CancelRequested); err != nil {
				return err
			}
			if run.Status == "error" && run.Error != nil && *run.Error == "模型指纹运行已取消。" {
				run.Status = "cancelled"
			}
			runs = append(runs, run)
		}
		return rows.Err()
	})
	return runs, err
}

func (s *store) cancelFingerprintRun(workID, runID int64) error {
	if workID <= 0 || runID <= 0 {
		return validationError("作品或运行编号无效。")
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	var status string
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT status FROM model_fingerprint_runs WHERE id=? AND source_work_id=? FOR UPDATE`, runID, workID).Scan(&status); err != nil {
			return err
		}
		switch status {
		case "queued":
			_, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error='模型指纹运行已取消。',finished_at=CURRENT_TIMESTAMP(3) WHERE id=? AND source_work_id=? AND status='queued'`, runID, workID)
			return err
		case "running":
			_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_cancel_requests (run_id) VALUES (?)`, runID)
			return err
		case "error", "success":
			return nil
		default:
			return validationError("模型指纹运行状态无效。")
		}
	})
	if err != nil {
		return err
	}
	if status == "queued" {
		delete(s.fingerprintPending, runID)
		s.wakeScheduler()
	}
	if cancel := s.fingerprintCancels[runID]; cancel != nil {
		cancel()
	}
	return nil
}

func (s *store) dispatchNextFingerprint() error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil || len(s.fingerprintPending)+len(s.fingerprintCancels) == 0 {
		return nil
	}
	var expired []int64
	var cancelling []int64
	var queuedOwned []int64
	var task fingerprintTask
	var deadline time.Time
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if len(s.fingerprintCancels) > 0 {
			// The running fingerprint slot is globally unique. Only its owner
			// can cancel the local context; do not scan the queue to do so.
			var id int64
			err := tx.QueryRowContext(ctx, `SELECT r.id FROM model_fingerprint_runs r
    JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
    WHERE r.accepted_instance=? AND r.status='running'`, s.instanceID).Scan(&id)
			if err == nil {
				cancelling = append(cancelling, id)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if len(s.fingerprintPending) == 0 {
			return nil
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM model_fingerprint_runs WHERE accepted_instance=? AND status='queued'`, s.instanceID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			queuedOwned = append(queuedOwned, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT id FROM model_fingerprint_runs
			WHERE status='queued' AND accepted_instance=? AND TIMESTAMPDIFF(MICROSECOND,created_at,CURRENT_TIMESTAMP(3)) >= queue_timeout_ms*1000`, s.instanceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			expired = append(expired, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range expired {
			if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error='模型指纹排队超时。',finished_at=CURRENT_TIMESTAMP(3) WHERE id=? AND status='queued'`, id); err != nil {
				return err
			}
		}
		var running int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_fingerprint_runs WHERE status='running'`).Scan(&running); err != nil {
			return err
		}
		if running != 0 {
			return nil
		}
		var id int64
		var owner string
		err = tx.QueryRowContext(ctx, `SELECT id,accepted_instance FROM model_fingerprint_runs WHERE status='queued' ORDER BY id LIMIT 1`).Scan(&id, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		pending, mine := s.fingerprintPending[id]
		if !mine || owner != s.instanceID {
			return nil
		}
		started := time.Now()
		update, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='running',started_at=CURRENT_TIMESTAMP(3)
			WHERE id=? AND status='queued' AND accepted_instance=?
			AND TIMESTAMPDIFF(MICROSECOND,created_at,CURRENT_TIMESTAMP(3)) < queue_timeout_ms*1000`, id, s.instanceID)
		if err != nil {
			return err
		}
		count, err := update.RowsAffected()
		if count == 1 {
			task = pending
			deadline = started.Add(task.Total)
		}
		return err
	})
	if err != nil {
		return err
	}
	queued := make(map[int64]bool, len(queuedOwned))
	for _, id := range queuedOwned {
		queued[id] = true
	}
	for id := range s.fingerprintPending {
		if !queued[id] {
			delete(s.fingerprintPending, id)
		}
	}
	for _, id := range cancelling {
		if cancel := s.fingerprintCancels[id]; cancel != nil {
			cancel()
		}
	}
	for _, id := range expired {
		delete(s.fingerprintPending, id)
	}
	if task.ID == 0 {
		return nil
	}
	delete(s.fingerprintPending, task.ID)
	task.ctx, task.cancel = context.WithDeadline(s.ctx, deadline)
	s.fingerprintCancels[task.ID] = task.cancel
	s.group.Go(func() { s.executeFingerprint(task) })
	return nil
}

func (s *store) authorizeFingerprintSend(runContext context.Context, task fingerprintTask, number int) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		var previous []byte
		var cancelled, expired bool
		if err := tx.QueryRowContext(ctx, `SELECT r.result_json,c.run_id IS NOT NULL,
			TIMESTAMPDIFF(MICROSECOND,r.started_at,CURRENT_TIMESTAMP(3))>=r.total_timeout_ms*1000
			FROM model_fingerprint_runs r LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
			WHERE r.id=? AND r.accepted_instance=? AND r.status='running' FOR UPDATE`, task.ID, s.instanceID).
			Scan(&previous, &cancelled, &expired); err != nil {
			return err
		}
		if cancelled {
			return context.Canceled
		}
		if expired {
			return context.DeadlineExceeded
		}
		if err := s.recheckFingerprintTarget(ctx, tx, task); err != nil {
			return err
		}
		var result fingerprintResult
		if len(previous) != 0 {
			if err := json.Unmarshal(previous, &result); err != nil {
				return err
			}
		}
		if number != len(result.Questions)+1 || number > len(fingerprintChallenges) || number > 1 && !result.Questions[number-2].Completed {
			return validationError("采样题次已失效。")
		}
		result.Questions = append(result.Questions, fingerprintQuestion{Number: number, Status: "in_flight"})
		result.EstimateUSD = nil
		payload, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if err := runContext.Err(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET result_json=? WHERE id=?`, payload, task.ID)
		return err
	})
}

func interruptFingerprintRuns(ctx context.Context, tx *sql.Tx, instance string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error='受理实例已停止，采样请求尚未发出。',
		finished_at=CURRENT_TIMESTAMP(3) WHERE accepted_instance=? AND status='queued'`, instance); err != nil {
		return err
	}
	var id int64
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT id,result_json FROM model_fingerprint_runs WHERE accepted_instance=? AND status='running' FOR UPDATE`, instance).Scan(&id, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var result fingerprintResult
	if len(data) > 0 {
		if err := json.Unmarshal(data, &result); err != nil {
			return err
		}
	}
	result.interrupt()
	payload, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error=?,result_json=?,finished_at=CURRENT_TIMESTAMP(3) WHERE id=? AND status='running'`, fingerprintInterrupted, payload, id)
	return err
}

func (s *store) executeFingerprint(task fingerprintTask) {
	ctx := task.ctx
	task.authorize = func(runContext context.Context, number int) error {
		return s.authorizeFingerprintSend(runContext, task, number)
	}
	task.progress = func(result fingerprintResult) {
		data, err := json.Marshal(result)
		if err == nil {
			_ = s.updateFingerprintProgress(task.ID, data)
		}
	}
	result, err := task.runner(ctx, task)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	task.cancel()
	s.queueMu.Lock()
	delete(s.fingerprintCancels, task.ID)
	s.queueMu.Unlock()
	reason := result.finalize(task, err)
	data, err := json.Marshal(result)
	if err != nil {
		reason = "模型指纹结果无效。"
		data = nil
	}
	if s.ctx.Err() != nil {
		reason = fingerprintInterrupted
	}
	for s.finishFingerprintRun(task.ID, reason, data) != nil {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	s.wakeScheduler()
}

func (s *store) updateFingerprintProgress(id int64, data []byte) error {
	return s.saveFingerprintReport(id, nil, data)
}

func (s *store) finishFingerprintRun(id int64, reason string, data []byte) error {
	return s.saveFingerprintReport(id, &reason, data)
}

func mergeFingerprintQuestions(previous, incoming []fingerprintQuestion, usageOnly bool) []fingerprintQuestion {
	for index, question := range incoming {
		number := question.Number
		if number == 0 {
			number = index + 1
		}
		if number < 1 || number > len(fingerprintChallenges) || number > len(previous)+1 {
			continue
		}
		if number > len(previous) {
			if !usageOnly {
				previous = append(previous, question)
			}
			continue
		}
		stored := &previous[number-1]
		if !usageOnly && stored.Status == "in_flight" {
			*stored = question
			continue
		}
		if !usageOnly && !stored.Completed && question.Sent {
			stored.Status, stored.Completed, stored.Sent = question.Status, question.Completed, true
			stored.Parsed, stored.Scoring, stored.DurationMS = question.Parsed, question.Scoring, question.DurationMS
			stored.ReturnedModel, stored.ResponseModelMissing, stored.ResponseModelDiffers = question.ReturnedModel, question.ResponseModelMissing, question.ResponseModelDiffers
			stored.Error, stored.FailureKind = question.Error, question.FailureKind
		}
		if !stored.Sent {
			continue
		}
		stored.mergeUsage(question)
	}
	return previous
}

func (s *store) saveFingerprintReport(id int64, finishReason *string, data []byte) error {
	var report fingerprintResult
	if len(data) != 0 {
		if err := json.Unmarshal(data, &report); err != nil {
			return err
		}
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		var current string
		var previousJSON, priceJSON []byte
		var cancelled, expired bool
		if err := tx.QueryRowContext(ctx, `SELECT r.status, r.result_json, r.price_json, c.run_id IS NOT NULL,
			TIMESTAMPDIFF(MICROSECOND,r.started_at,COALESCE(c.created_at,CURRENT_TIMESTAMP(3))) >= r.total_timeout_ms*1000
			FROM model_fingerprint_runs r LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
			WHERE r.id=? AND r.accepted_instance=? AND r.started_at IS NOT NULL FOR UPDATE`, id, s.instanceID).
			Scan(&current, &previousJSON, &priceJSON, &cancelled, &expired); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if current == "success" || len(report.Questions) == 0 && (current != "running" || finishReason == nil) {
			return nil
		}
		var previous fingerprintResult
		if len(previousJSON) > 0 {
			if err := json.Unmarshal(previousJSON, &previous); err != nil {
				return err
			}
		}
		var price fingerprintPrice
		if err := json.Unmarshal(priceJSON, &price); err != nil {
			return err
		}
		status, reason := "success", ""
		if finishReason != nil {
			reason = *finishReason
		}
		if expired {
			reason = "模型指纹运行超时。"
		} else if cancelled {
			reason = "模型指纹运行已取消。"
		}
		if reason != "" {
			status = "error"
		}
		questions := mergeFingerprintQuestions(previous.Questions, report.Questions, current != "running")
		if current != "running" {
			report = previous
		} else if finishReason == nil || reason != "" {
			report.Ranking, report.Calibration, report.RequestedRank, report.RequestedMatch = nil, "", 0, ""
		}
		report.Questions = questions
		if reason == fingerprintInterrupted {
			report.interrupt()
		}
		report.estimate(price)
		payload, err := json.Marshal(report)
		if err != nil {
			return err
		}
		if current != "running" || finishReason == nil {
			_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET result_json=? WHERE id=? AND status=? AND accepted_instance=?`, payload, id, current, s.instanceID)
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status=?,error=NULLIF(?,''),result_json=?,finished_at=CURRENT_TIMESTAMP(3)
			WHERE id=? AND status=? AND accepted_instance=?`, status, reason, payload, id, current, s.instanceID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM model_fingerprint_cancel_requests WHERE run_id=?`, id)
		return err
	})
}
