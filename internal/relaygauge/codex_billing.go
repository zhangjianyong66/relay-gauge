package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"relaygauge/internal/relayprotocol"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
)

var billingRetryDelays = [...]time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second, 120 * time.Second, 600 * time.Second}

const codexBillingOneTimeKeyRecheckReason = "newapi_api_key_recheck"

type codexBillingJob struct {
	RequestID string
	Status    string
	Reason    string
	Attempt   int
	NextAt    time.Time
	Version   int64
}

// codexBillingRunner is injected by the protocol/session layer. It runs
// outside the database transaction and must perform read-only billing I/O.
type codexBillingRunner func(context.Context, codexBillingJob) (relayprotocol.BillingRecord, error)

var errCodexBillingLeaseLost = errors.New("账单任务租约已失效")

func (s *store) setCodexBillingRunner(runner codexBillingRunner) {
	s.billingMu.Lock()
	s.billingRunner = runner
	s.billingMu.Unlock()
	s.wakeCodexBilling()
}

func (s *store) billingRunnerSnapshot() codexBillingRunner {
	s.billingMu.RLock()
	defer s.billingMu.RUnlock()
	return s.billingRunner
}

func (s *store) wakeCodexBilling() {
	select {
	case s.billingWake <- struct{}{}:
	default:
	}
}

// scheduleCodexBilling claims only due rows. The protocol/session layer is
// injected as a runner, so the worker never reconstructs credentials or
// performs network work while holding a database transaction.
func (s *store) scheduleCodexBilling() {
	defer s.group.Done()
	// Billing retries are scheduled in seconds or minutes. A two-second idle
	// poll keeps due work responsive without querying MySQL four times a second.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		case <-s.billingWake:
		}
		for {
			runner := s.billingRunnerSnapshot()
			if runner == nil || s.ctx.Err() != nil {
				break
			}
			job, err := s.claimCodexBilling(time.Now().UTC(), s.instanceID)
			if err != nil || job == nil {
				break
			}
			_ = s.processCodexBillingRunner(s.ctx, *job, runner)
		}
	}
}

func billingNextAttempt(finished, now time.Time) (time.Time, bool) {
	var selected time.Time
	for _, delay := range billingRetryDelays {
		due := finished.Add(delay)
		if !now.Before(due) && now.Before(finished.Add(601*time.Second)) {
			selected = due
		}
	}
	return selected, !selected.IsZero()
}

// billingNextScheduledAttempt selects the next fixed retry round after the
// just-claimed round. A slow or delayed query skips rounds that have already
// passed instead of shifting the schedule relative to its completion time.
func billingNextScheduledAttempt(finished, now time.Time, attempted int, retryAfter time.Duration) (time.Time, bool) {
	if attempted < 1 {
		attempted = 1
	}
	earliest := now.Add(max(retryAfter, 0))
	for index := attempted; index < len(billingRetryDelays); index++ {
		due := finished.Add(billingRetryDelays[index])
		if due.After(now) && !due.Before(earliest) && due.Before(finished.Add(601*time.Second)) {
			return due, true
		}
	}
	return time.Time{}, false
}

func enqueueCodexBilling(ctx context.Context, tx *sql.Tx, record responses.RequestRecord) error {
	if record.FinishedAt.IsZero() || record.UpstreamRequest.IDStatus != "protocol" || record.UpstreamRequest.ID == "" || record.CostSnapshot.Provider == "" {
		return nil
	}
	next := record.FinishedAt.UTC().Add(billingRetryDelays[0])
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_billing
		(request_id, status, reason, attempt, next_at, lease_version, billing_source,
		 station_id, connection_id, provider, account_id_hash, remote_key_id)
		VALUES (?, 'pending', NULL, 0, ?, 0, ?, NULLIF(?, 0), NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''))
		ON DUPLICATE KEY UPDATE request_id = request_id`,
		record.ID, next, record.UpstreamRequest.Source,
		record.CostSnapshot.StationID, record.CostSnapshot.ConnectionID, record.CostSnapshot.Provider,
		record.CostSnapshot.AccountIDHash, record.CostSnapshot.RemoteKeyID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO codex_relay_billing_metadata
		(request_id, billing_request_id, billing_source, station_id, connection_id, provider, account_id_hash, remote_key_id)
		VALUES (?, ?, ?, NULLIF(?, 0), NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''))
		ON DUPLICATE KEY UPDATE request_id = request_id`,
		record.ID, record.UpstreamRequest.ID, record.UpstreamRequest.Source,
		record.CostSnapshot.StationID, record.CostSnapshot.ConnectionID, record.CostSnapshot.Provider,
		record.CostSnapshot.AccountIDHash, record.CostSnapshot.RemoteKeyID)
	return err
}

func (s *store) claimCodexBilling(_ time.Time, owner string) (*codexBillingJob, error) {
	var job codexBillingJob
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var nowText string
		if err := tx.QueryRowContext(ctx, `SELECT CAST(UTC_TIMESTAMP(6) AS CHAR)`).Scan(&nowText); err != nil {
			return err
		}
		now, err := parseCodexBillingDBTime(nowText)
		if err != nil {
			return err
		}
		if err := recoverExpiredCodexBillingLeases(ctx, tx, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE codex_relay_billing b
			JOIN codex_relay_requests r ON r.id = b.request_id
			SET b.status = 'expired', b.reason = 'retry_window_expired', b.lease_owner = NULL, b.lease_until = NULL
			WHERE b.status IN ('pending','retrying') AND r.finished_at IS NOT NULL
			AND COALESCE(b.reason, '') <> ?
			AND (b.lease_owner IS NULL OR b.lease_until <= UTC_TIMESTAMP(6))
			AND UTC_TIMESTAMP(6) >= DATE_ADD(r.finished_at, INTERVAL 601 SECOND)`, codexBillingOneTimeKeyRecheckReason); err != nil {
			return err
		}
		var nextAt string
		row := tx.QueryRowContext(ctx, `SELECT b.request_id, b.status, COALESCE(b.reason, ''), b.attempt, CAST(b.next_at AS CHAR), b.lease_version
			FROM codex_relay_billing b JOIN codex_relay_requests r ON r.id = b.request_id
			WHERE b.status IN ('pending','retrying') AND b.next_at <= ?
			AND (b.lease_until IS NULL OR b.lease_until <= ?)
			AND r.finished_at IS NOT NULL AND (b.reason = ? OR ? < DATE_ADD(r.finished_at, INTERVAL 601 SECOND))
			AND NOT EXISTS (SELECT 1 FROM relay_newapi_access a WHERE a.connection_id=b.connection_id
                AND a.billing_after > UNIX_TIMESTAMP(CURRENT_TIMESTAMP(6))*1000)
            ORDER BY (COALESCE(b.reason,'')=?), b.next_at, b.request_id LIMIT 1 FOR UPDATE`,
			now, now, codexBillingOneTimeKeyRecheckReason, now, codexBillingOneTimeKeyRecheckReason)
		if err := row.Scan(&job.RequestID, &job.Status, &job.Reason, &job.Attempt, &nextAt, &job.Version); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		parsedNextAt, parseErr := parseCodexBillingDBTime(nextAt)
		if parseErr != nil {
			return parseErr
		}
		job.NextAt = parsedNextAt
		job.Version++
		_, err = tx.ExecContext(ctx, `UPDATE codex_relay_billing SET lease_owner = ?, lease_until = UTC_TIMESTAMP(6) + INTERVAL 30 SECOND,
			lease_version = ?, attempt = attempt + 1 WHERE request_id = ? AND lease_version = ?`, owner, job.Version, job.RequestID, job.Version-1)
		job.Attempt++
		return err
	})
	if job.RequestID == "" {
		return nil, err
	}
	return &job, err
}

func parseCodexBillingDBTime(value string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02 15:04:05.999999", value, time.UTC)
}

func recoverExpiredCodexBillingLeases(ctx context.Context, tx *sql.Tx, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT b.request_id, b.attempt, CAST(r.finished_at AS CHAR), b.lease_version, COALESCE(b.reason, '')
		FROM codex_relay_billing b JOIN codex_relay_requests r ON r.id = b.request_id
		WHERE b.status IN ('pending','retrying') AND b.lease_owner IS NOT NULL AND b.lease_until <= ?
		AND r.finished_at IS NOT NULL FOR UPDATE`, now)
	if err != nil {
		return err
	}
	type abandoned struct {
		requestID  string
		attempt    int
		finishedAt time.Time
		version    int64
		reason     string
	}
	var jobs []abandoned
	for rows.Next() {
		var item abandoned
		var finished string
		if err := rows.Scan(&item.requestID, &item.attempt, &finished, &item.version, &item.reason); err != nil {
			rows.Close()
			return err
		}
		item.finishedAt, err = parseCodexBillingDBTime(finished)
		if err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range jobs {
		if item.reason == codexBillingOneTimeKeyRecheckReason {
			if _, err := tx.ExecContext(ctx, `UPDATE codex_relay_billing SET status = 'unavailable', reason = 'network_failure',
				lease_owner = NULL, lease_until = NULL, lease_version = lease_version + 1
				WHERE request_id = ? AND lease_version = ?`, item.requestID, item.version); err != nil {
				return err
			}
			continue
		}
		due, ok := billingNextScheduledAttempt(item.finishedAt, now, item.attempt, 0)
		status, reason := "retrying", item.reason
		if reason == "" {
			reason = "network_failure"
		}
		var nextAt any = due
		if !ok {
			status, reason, nextAt = "expired", "retry_window_expired", nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE codex_relay_billing SET status = ?, reason = NULLIF(?, ''), next_at = COALESCE(?, next_at),
			lease_owner = NULL, lease_until = NULL, lease_version = lease_version + 1
			WHERE request_id = ? AND lease_version = ?`, status, reason, nextAt, item.requestID, item.version); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) processCodexBilling(ctx context.Context, job codexBillingJob, querier relayprotocol.BillingQuerier, session *relayprotocol.Session, key string, query relayprotocol.BillingQuery) error {
	if querier == nil {
		return errors.New("账单查询器未配置")
	}
	result, queryErr := querier.QueryBilling(ctx, session, key, query)
	return s.applyCodexBillingResult(ctx, job, result, queryErr)
}

func (s *store) processCodexBillingRunner(ctx context.Context, job codexBillingJob, runner codexBillingRunner) error {
	if runner == nil {
		return errors.New("账单执行器未配置")
	}
	result, queryErr := runner(ctx, job)
	return s.applyCodexBillingResult(ctx, job, result, queryErr)
}

func (s *store) applyCodexBillingResult(_ context.Context, job codexBillingJob, result relayprotocol.BillingRecord, queryErr error) error {
	status, reason := result.Status, result.Reason
	if queryErr != nil {
		status, reason = "retrying", "network_failure"
		if errors.Is(queryErr, relaytransport.ErrProxyAddress) || errors.Is(queryErr, relaytransport.ErrProxyNotConfigured) || errors.Is(queryErr, relaytransport.ErrProxyUnavailable) {
			reason = "proxy_failure"
		}
	}
	if status == "retryable" {
		status = "retrying"
	}
	if status == "not_found" {
		status = "retrying"
	}
	if status == "" {
		status = "unavailable"
	}
	if job.Reason == codexBillingOneTimeKeyRecheckReason && status == "retrying" {
		status = "unavailable"
		if reason == "" {
			reason = "network_failure"
		}
	}
	return s.transaction(func(dbCtx context.Context, tx *sql.Tx) error {
		var nextAt any
		if status == "retrying" {
			var finishedText, nowText string
			if err := tx.QueryRowContext(dbCtx, `SELECT CAST(r.finished_at AS CHAR), CAST(UTC_TIMESTAMP(6) AS CHAR)
			FROM codex_relay_requests r WHERE r.id = ? AND r.finished_at IS NOT NULL`, job.RequestID).
				Scan(&finishedText, &nowText); err != nil {
				return err
			}
			parseDBTime := func(value string) (time.Time, error) {
				return time.ParseInLocation("2006-01-02 15:04:05.999999", value, time.UTC)
			}
			finishedAt, err := parseDBTime(finishedText)
			if err != nil {
				return err
			}
			now, err := parseDBTime(nowText)
			if err != nil {
				return err
			}
			if due, ok := billingNextScheduledAttempt(finishedAt, now, job.Attempt, result.RetryAfter); ok {
				nextAt = due
			} else {
				status, reason = "expired", "retry_window_expired"
			}
		}
		resultRow, err := tx.ExecContext(dbCtx, `UPDATE codex_relay_billing SET status = ?, reason = NULLIF(?, ''),
			raw_amount = NULLIF(?, ''), raw_unit = NULLIF(?, ''), amount = NULLIF(?, ''),
			currency = NULLIF(?, ''), billing_type = NULLIF(?, ''),
			lease_owner = NULL, lease_until = NULL, lease_version = lease_version + 1,
			next_at = CASE WHEN ? = 'retrying' THEN ? ELSE next_at END
			WHERE request_id = ? AND lease_version = ?`, status, reason, result.RawAmount, result.RawUnit,
			result.Amount, result.Currency, result.BillingType, status, nextAt, job.RequestID, job.Version)
		if err != nil {
			return err
		}
		if affected, _ := resultRow.RowsAffected(); affected != 1 {
			return errCodexBillingLeaseLost
		}
		if err := writeCodexBillingMetadata(dbCtx, tx, job.RequestID, result, status); err != nil {
			return err
		}
		if status == "matched" {
			if err := registerCodexBillingIdentities(dbCtx, tx, job.RequestID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *store) enqueueLegacyNewAPIBrowserBillingRechecks() error {
	return s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return inTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, `INSERT IGNORE INTO codex_relay_billing_recheck_runs (run_key)
				VALUES ('newapi_generic_browser_key_v3')`)
			if err != nil {
				return err
			}
			inserted, err := result.RowsAffected()
			if err != nil || inserted == 0 {
				return err
			}
			rows, err := tx.QueryContext(ctx, `SELECT b.request_id, sg.id, secrets.ciphertext
				FROM codex_relay_billing b
				JOIN codex_relay_requests ON codex_relay_requests.id = b.request_id
				JOIN codex_relay_billing_metadata m ON m.request_id = b.request_id
				JOIN codex_relay_request_costs costs ON costs.request_id = b.request_id
				JOIN codex_relay_request_upstreams upstreams ON upstreams.request_id = b.request_id
				JOIN relay_connections connection ON connection.id = COALESCE(m.connection_id, b.connection_id, costs.connection_id)
				JOIN relay_group_bindings bindings ON bindings.connection_id = connection.id
					AND BINARY bindings.remote_id = BINARY costs.remote_group_id
					AND BINARY bindings.remote_key_id = BINARY COALESCE(m.remote_key_id, b.remote_key_id, costs.remote_key_id)
					AND bindings.unavailable = 0
				JOIN station_groups sg ON sg.id = bindings.group_id AND sg.station_id = connection.station_id AND sg.active = 1
				JOIN station_group_secrets secrets ON secrets.group_id = sg.id
			WHERE (b.status IN ('expired', 'unavailable') OR (b.status IN ('pending', 'retrying')
				AND codex_relay_requests.finished_at IS NOT NULL
				AND UTC_TIMESTAMP(6) >= DATE_ADD(codex_relay_requests.finished_at, INTERVAL 601 SECOND)))
				AND (b.lease_owner IS NULL OR b.lease_until <= UTC_TIMESTAMP(6))
				AND COALESCE(m.provider, b.provider, costs.provider) = 'newapi-generic-browser'
				AND connection.provider = 'newapi-generic-browser'
				AND COALESCE(m.station_id, b.station_id) = connection.station_id
				AND LOWER(COALESCE(m.account_id_hash, b.account_id_hash, costs.account_id_hash)) = LOWER(HEX(connection.identity_hash))
				AND BINARY costs.provider = BINARY connection.provider
				AND BINARY costs.panel_origin = BINARY connection.panel_url
				AND BINARY costs.gateway_base_url = BINARY connection.base_url
				AND COALESCE(m.billing_source, b.billing_source) = 'X-Oneapi-Request-Id'
				AND m.billing_request_id IS NOT NULL AND OCTET_LENGTH(m.billing_request_id) > 0
				AND upstreams.id_status = 'protocol' AND upstreams.id_source = 'X-Oneapi-Request-Id'
				AND upstreams.forwarding = 'forwarded' AND upstreams.upstream_id IS NOT NULL AND OCTET_LENGTH(upstreams.upstream_id) > 0
				AND BINARY m.billing_request_id = BINARY upstreams.upstream_id
				AND COALESCE(m.remote_key_id, b.remote_key_id, costs.remote_key_id) <> ''
				ORDER BY b.request_id FOR UPDATE`)
			if err != nil {
				return err
			}
			type candidate struct {
				requestID string
				groupID   int64
				secret    []byte
			}
			var candidates []candidate
			for rows.Next() {
				var item candidate
				if err := rows.Scan(&item.requestID, &item.groupID, &item.secret); err != nil {
					rows.Close()
					return err
				}
				candidates = append(candidates, item)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			var recheckIDs []string
			for _, item := range candidates {
				if _, err := s.decryptGroupKey(item.groupID, item.secret); err != nil {
					continue
				}
				recheckIDs = append(recheckIDs, item.requestID)
			}
			for start := 0; start < len(recheckIDs); start += 500 {
				end := min(start+500, len(recheckIDs))
				batch := recheckIDs[start:end]
				placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
				arguments := make([]any, 0, len(batch)+1)
				arguments = append(arguments, codexBillingOneTimeKeyRecheckReason)
				for _, requestID := range batch {
					arguments = append(arguments, requestID)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE codex_relay_billing SET status = 'pending', reason = ?, attempt = 0,
					next_at = UTC_TIMESTAMP(6), lease_owner = NULL, lease_until = NULL, lease_version = lease_version + 1
					WHERE request_id IN (`+placeholders+`) AND status IN ('expired', 'unavailable', 'pending', 'retrying')`, arguments...); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

func writeCodexBillingMetadata(ctx context.Context, tx *sql.Tx, requestID string, result relayprotocol.BillingRecord, status string) error {
	var existing string
	err := tx.QueryRowContext(ctx, `SELECT request_id FROM codex_relay_billing_metadata WHERE request_id = ? FOR UPDATE`, requestID).Scan(&existing)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE codex_relay_billing_metadata SET
		detail_id = COALESCE(NULLIF(?, ''), detail_id), quota_per_unit = COALESCE(NULLIF(?, ''), quota_per_unit),
		obtained_at = COALESCE(obtained_at, IF(? = 'matched', UTC_TIMESTAMP(6), NULL))
			WHERE request_id = ?`, result.DetailID, result.QuotaPerUnit, status, requestID)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO codex_relay_billing_metadata
		(request_id, station_id, connection_id, provider, account_id_hash, remote_key_id,
		 billing_request_id, billing_source, detail_id, quota_per_unit, obtained_at)
		SELECT b.request_id, b.station_id, b.connection_id, b.provider, b.account_id_hash, b.remote_key_id,
			CAST(b.billing_id AS CHAR), b.billing_source, NULLIF(?, ''), NULLIF(?, ''),
			IF(? = 'matched', UTC_TIMESTAMP(6), NULL)
		FROM codex_relay_billing b WHERE b.request_id = ?`,
		result.DetailID, result.QuotaPerUnit, status, requestID)
	return err
}

func billingIdentityHash(kind, siteID, provider, accountHash, remoteKeyID, source, billingID string) []byte {
	value, _ := json.Marshal([]string{kind, siteID, provider, accountHash, remoteKeyID, source, billingID})
	digest := sha256.Sum256(value)
	return digest[:]
}

func registerCodexBillingIdentities(ctx context.Context, tx *sql.Tx, requestID string) error {
	var stationID, connectionID sql.NullInt64
	var provider, accountHash, remoteKeyID, source, billingID, detailID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(metadata.station_id, b.station_id),
		COALESCE(b.connection_id, metadata.connection_id), COALESCE(b.provider, metadata.provider),
		COALESCE(b.account_id_hash, metadata.account_id_hash), COALESCE(b.remote_key_id, metadata.remote_key_id),
		COALESCE(b.billing_source, metadata.billing_source),
		COALESCE(CAST(metadata.billing_request_id AS CHAR), CAST(b.billing_id AS CHAR)),
		CAST(metadata.detail_id AS CHAR)
		FROM codex_relay_billing b LEFT JOIN codex_relay_billing_metadata metadata ON metadata.request_id = b.request_id
		WHERE b.request_id = ? FOR UPDATE`, requestID).
		Scan(&stationID, &connectionID, &provider, &accountHash, &remoteKeyID, &source, &billingID, &detailID); err != nil {
		return err
	}
	identity := func(kind string, id sql.NullString) error {
		if !id.Valid || id.String == "" {
			return nil
		}
		siteID := nullableIntString(stationID)
		if siteID == "" {
			siteID = "connection:" + nullableIntString(connectionID)
		}
		hash := billingIdentityHash(kind, siteID, provider.String, accountHash.String, remoteKeyID.String, source.String, id.String)
		_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO codex_relay_billing_identity
			(scope_hash, request_id, identity_kind, station_id, connection_id, provider, account_id_hash, remote_key_id, billing_source, billing_id)
			VALUES (?, ?, ?, NULLIF(?, 0), NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?)`,
			hash, requestID, kind, nullableIntArg(stationID), nullableIntArg(connectionID), provider.String,
			accountHash.String, remoteKeyID.String, source.String, id.String)
		if err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRowContext(ctx, `SELECT request_id FROM codex_relay_billing_identity WHERE scope_hash = ? FOR UPDATE`, hash).Scan(&owner); err != nil {
			return err
		}
		if owner != requestID {
			_, err = tx.ExecContext(ctx, `UPDATE codex_relay_billing SET status = 'conflict', reason = 'ownership_conflict',
				lease_owner = NULL, lease_until = NULL, lease_version = lease_version + 1 WHERE request_id IN (?, ?)`, owner, requestID)
			return err
		}
		return nil
	}
	if err := identity("billing_request_id", billingID); err != nil {
		return err
	}
	if provider.Valid && (provider.String == "newapi" || provider.String == "new-api" || provider.String == browserNewAPIProvider) {
		return nil
	}
	return identity("detail_id", detailID)
}

func nullableIntString(value sql.NullInt64) string {
	if !value.Valid {
		return ""
	}
	return strconv.FormatInt(value.Int64, 10)
}

func nullableIntArg(value sql.NullInt64) any {
	if !value.Valid {
		return nil
	}
	return value.Int64
}
