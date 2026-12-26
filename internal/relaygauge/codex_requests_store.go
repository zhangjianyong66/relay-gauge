package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

type codexRelayRequestView struct {
	ID                      string                     `json:"id"`
	Protocol                *string                    `json:"protocol"`
	Node                    *string                    `json:"node"`
	Model                   string                     `json:"model"`
	ReasoningEffort         *string                    `json:"reasoning_effort"`
	ReasoningEffortRecorded bool                       `json:"reasoning_effort_recorded"`
	StationID               *int64                     `json:"station_id,omitempty"`
	StationName             *string                    `json:"station_name,omitempty"`
	GroupID                 int64                      `json:"group_id"`
	GroupName               string                     `json:"group_name"`
	RoutePosition           *int                       `json:"route_position,omitempty"`
	RouteSwitched           *bool                      `json:"route_switched,omitempty"`
	RouteReason             *string                    `json:"route_reason,omitempty"`
	EgressMode              string                     `json:"egress_mode,omitempty"`
	ProxyNodeID             *string                    `json:"proxy_node_id,omitempty"`
	ProxyName               *string                    `json:"proxy_name,omitempty"`
	StartedAt               string                     `json:"started_at"`
	FirstByteAt             *string                    `json:"first_byte_at"`
	FinishedAt              *string                    `json:"finished_at,omitempty"`
	FirstByteMS             *float64                   `json:"first_byte_ms"`
	DurationMS              *float64                   `json:"duration_ms"`
	OutputTPS               *float64                   `json:"output_tps"`
	ReceivedBytes           int64                      `json:"received_bytes"`
	LastOutputAt            *string                    `json:"last_output_at"`
	InputTokens             *int64                     `json:"input_tokens"`
	InputTokensStatus       string                     `json:"input_tokens_status,omitempty"`
	OutputTokens            *int64                     `json:"output_tokens"`
	TotalTokens             *int64                     `json:"total_tokens"`
	CachedTokens            *int64                     `json:"cached_tokens"`
	CachedTokensStatus      string                     `json:"cached_tokens_status,omitempty"`
	CostAmount              *string                    `json:"cost_amount"`
	CostUnit                *string                    `json:"cost_unit"`
	Billing                 codexRequestBilling        `json:"billing"`
	EstimateBasis           *estimateBasis             `json:"estimate_basis,omitempty"`
	Estimate                *codexRequestMoney         `json:"estimate"`
	StandardCost            *codexRequestMoney         `json:"standard_cost"`
	PriceBackfill           *priceBackfillView         `json:"price_backfill,omitempty"`
	Comparable              bool                       `json:"comparable"`
	ExcludedReason          *string                    `json:"excluded_reason"`
	Status                  string                     `json:"status"`
	Error                   string                     `json:"error,omitempty"`
	UpstreamRequest         *responses.UpstreamRequest `json:"upstream_request"`
	RetryGroup              *string                    `json:"retry_group,omitempty"`
	RetryAttempt            int                        `json:"retry_attempt,omitempty"`
	ToolCallCount           int                        `json:"tool_call_count,omitempty"`
	ToolResultCount         int                        `json:"tool_result_count,omitempty"`
	ContinuityStatus        string                     `json:"continuity_status,omitempty"`
	FailureKind             string                     `json:"failure_kind,omitempty"`
}

type codexRequestMoney struct {
	Amount   *string `json:"amount"`
	Currency *string `json:"currency"`
	Reason   *string `json:"reason"`
}

const codexRequestLockPrefix = "relaygauge:request:"

// An instant ALTER can invalidate a snapshot before it reaches a related
// table. Retry only failed statements after rollback, never a failed commit.
// The request lock is acquired only after the final statement succeeds.
func requestSnapshotTransaction(ctx context.Context, conn *sql.Conn, write func(context.Context, *sql.Tx) error) error {
	for attempt := 0; ; attempt++ {
		var changed bool
		err := inTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
			err := write(ctx, tx)
			var server *mysql.MySQLError
			changed = errors.As(err, &server) && server.Number == 1412
			return err
		})
		if !changed || attempt >= 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond << attempt):
		}
	}
}

func (s *store) recordCodexRequest(record responses.RequestRecord) error {
	// Hash the ID so even legacy IDs fit MySQL's 64-character lock name limit.
	digest := sha256.Sum256([]byte(record.ID))
	lock := codexRequestLockPrefix + hex.EncodeToString(digest[:20])
	target := detectionTarget{StationID: record.StationID, GroupID: record.GroupID, Model: record.Model}
	var autoDue bool
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		var acquired bool
		err := requestSnapshotTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
			inserted, err := s.writeCodexRequest(ctx, tx, record)
			if err == nil && record.Status != "running" {
				err = s.queueRanking(ctx, tx, record.ID)
			}
			if err == nil && record.CodexCLI && record.Status == "success" && !record.FinishedAt.IsZero() {
				result, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_cli_requests (request_id)
					VALUES (?) ON DUPLICATE KEY UPDATE request_id = request_id`, record.ID)
				if err != nil {
					return fmt.Errorf("phase=write_cli_source: %w", err)
				}
				changed, err := result.RowsAffected()
				if err != nil || changed == 0 {
					return err
				}
				autoDue, err = countAutoPelicanRequest(ctx, tx, target)
				return err
			}
			if err != nil || !inserted || record.Status != "running" {
				return err
			}
			// Make the lock visible before the new running row commits. Replaying
			// updates must never increment the session's lock reference count.
			err = s.acquireLock(ctx, lock, 0)
			acquired = err == nil
			return err
		})
		if err == nil && record.Status != "running" && s.rankingSummary {
			signalBackground(s.rankingWake)
		}
		if err != nil && record.Status != "running" {
			err = fmt.Errorf("phase=write_terminal_snapshot: %w", err)
		}
		if record.Status != "running" || err != nil && acquired {
			// Keep ownership through commit. Named locks also survive rollback.
			releaseCtx, cancel := context.WithTimeout(context.Background(), storeTimeout)
			defer cancel()
			if _, releaseErr := conn.ExecContext(releaseCtx, "DO RELEASE_LOCK(?)", lock); releaseErr != nil {
				err = errors.Join(err, fmt.Errorf("phase=release_request_lock: %w", releaseErr))
			}
		}
		return err
	})
	if err == nil && record.CodexCLI && record.Status == "running" && record.StationID > 0 && record.GroupID > 0 && isGPTModel(record.Model) {
		if submitErr := s.pelicanChannelSelected(target); submitErr != nil {
			record.WarnStorageFailure("codex.pelican_submit_failed", "pelican_channel_selected", submitErr)
		}
	}
	if err == nil && !record.FinishedAt.IsZero() {
		if record.Status == "success" && record.QuoteEvidence != nil {
			s.observeQuote(record)
		}
		if autoDue {
			s.wakeScheduler()
		}
	}
	return err
}

func (s *store) writeCodexRequest(ctx context.Context, tx *sql.Tx, record responses.RequestRecord) (bool, error) {
	inserted, err := s.writeRequestSnapshot(ctx, tx, record)
	if err != nil {
		return false, err
	}
	// Attach identity only to newly inserted requests. Missing rows are legacy,
	// never inferred from the hostname or the process writing a later snapshot.
	if inserted && s.nodeID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_nodes (request_id,node_id) VALUES (?,?)`, record.ID, s.nodeID); err != nil {
			return false, fmt.Errorf("phase=write_service_node: %w", err)
		}
	}
	return inserted, nil
}

func (s *store) writeRequestSnapshot(ctx context.Context, tx *sql.Tx, record responses.RequestRecord) (inserted bool, err error) {
	step := record.WriteStep()
	if step == responses.AcceptRequest {
		return s.acceptCodexRequest(ctx, tx, record)
	}
	status := record.Status
	if status == "interrupted" {
		// Older nodes understand disconnected and exclude it from success rates.
		status = "disconnected"
	}
	if step != responses.StandaloneSnapshot {
		advanced, err := advanceCodexRequest(ctx, tx, record, step, status)
		if err != nil {
			return false, err
		}
		if !advanced {
			// Missing row or replay: restore the full idempotent write path.
			step = responses.StandaloneSnapshot
		}
	}
	var wasFinished bool
	if step == responses.StandaloneSnapshot {
		inserted, wasFinished, err = upsertCodexRequest(ctx, tx, record, status)
		if err != nil {
			return false, err
		}
	}
	routeCommitted := step == responses.FinishAfterRoute
	if record.Status != "running" {
		if record.Status == "interrupted" {
			_, err = tx.ExecContext(ctx, "INSERT INTO codex_relay_interruptions (request_id) VALUES (?) ON DUPLICATE KEY UPDATE request_id=request_id", record.ID)
		} else {
			_, err = tx.ExecContext(ctx, "DELETE FROM codex_relay_interruptions WHERE request_id=?", record.ID)
		}
		if err != nil {
			return false, fmt.Errorf("phase=write_interruption: %w", err)
		}
	}
	if !routeCommitted && record.StationID != 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO codex_relay_request_stations (request_id, station_id, station_name)
			VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE request_id = request_id`,
			record.ID, record.StationID, record.StationName)
		if err != nil {
			return false, fmt.Errorf("phase=write_station_snapshot: %w", err)
		}
	}
	if !routeCommitted && record.EgressMode != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_egress
			(request_id, mode, proxy_node_id, proxy_name) VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''))
			ON DUPLICATE KEY UPDATE
			proxy_node_id = IF(mode = 'pending', VALUES(proxy_node_id), proxy_node_id),
			proxy_name = IF(mode = 'pending', VALUES(proxy_name), proxy_name),
			mode = IF(mode = 'pending', VALUES(mode), mode)`,
			record.ID, record.EgressMode, record.ProxyNodeID, record.ProxyName); err != nil {
			return false, fmt.Errorf("phase=write_egress_snapshot: %w", err)
		}
	}
	if !routeCommitted && record.ReasoningCaptured {
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_reasoning (request_id, reasoning_effort)
			VALUES (?, ?) ON DUPLICATE KEY UPDATE reasoning_effort = COALESCE(VALUES(reasoning_effort), reasoning_effort)`,
			record.ID, record.ReasoningEffort); err != nil {
			return false, fmt.Errorf("phase=write_reasoning_snapshot: %w", err)
		}
	}
	if record.ContinuityStatus != "" || record.FailureKind != "" || record.RetryGroup != "" || record.RetryAttempt != 0 || record.ToolCallCount != 0 || record.ToolResultCount != 0 {
		retryAttempt := record.RetryAttempt
		if record.RetryGroup != "" && retryAttempt > 0 && !record.FinishedAt.IsZero() && !wasFinished {
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_attempt_groups (retry_group, attempt_count, updated_at)
				VALUES (?, 1, UTC_TIMESTAMP(6))
				ON DUPLICATE KEY UPDATE attempt_count=attempt_count+1, updated_at=VALUES(updated_at)`, record.RetryGroup); err != nil {
				return false, fmt.Errorf("phase=increment_request_attempt_group: %w", err)
			}
			if err := tx.QueryRowContext(ctx, `SELECT attempt_count FROM codex_relay_request_attempt_groups WHERE retry_group=?`, record.RetryGroup).Scan(&retryAttempt); err != nil {
				return false, fmt.Errorf("phase=read_request_attempt_group: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_attempts
			(request_id, retry_group, retry_attempt, tool_call_count, tool_result_count, continuity_status, failure_kind)
			VALUES (?, NULLIF(?, ''), ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE retry_group=COALESCE(NULLIF(VALUES(retry_group), ''), retry_group),
			retry_attempt=GREATEST(retry_attempt, VALUES(retry_attempt)),
			tool_call_count=GREATEST(tool_call_count, VALUES(tool_call_count)),
			tool_result_count=GREATEST(tool_result_count, VALUES(tool_result_count)),
			continuity_status=VALUES(continuity_status), failure_kind=COALESCE(NULLIF(VALUES(failure_kind), ''), failure_kind)`, record.ID, record.RetryGroup, retryAttempt, record.ToolCallCount, record.ToolResultCount, record.ContinuityStatus, record.FailureKind); err != nil {
			return false, fmt.Errorf("phase=write_request_attempt: %w", err)
		}
	}
	if !routeCommitted && record.Model != "" {
		var position any
		if record.RoutePosition > 0 {
			position = record.RoutePosition
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_routes
			(request_id, position, auto_switched, route_reason) VALUES (?, ?, ?, NULLIF(?, ''))
			ON DUPLICATE KEY UPDATE auto_switched=IF(position IS NULL, VALUES(auto_switched), auto_switched),
			route_reason=COALESCE(route_reason, VALUES(route_reason)), position=COALESCE(position, VALUES(position))`,
			record.ID, position, record.RouteSwitched, record.RouteReason); err != nil {
			return false, fmt.Errorf("phase=write_route_snapshot: %w", err)
		}
	}
	// Routing precedes forwarding: the accepted protocol, node and initial
	// upstream observation are unchanged and already committed together.
	if step != responses.RouteAfterAcceptance {
		if err := s.writeRequestDetails(ctx, tx, record, wasFinished); err != nil {
			return false, err
		}
	}
	if record.InputUsageStatus != nil || record.CachedUsageStatus != nil {
		inputStatus, cachedStatus := "missing", "missing"
		if record.InputUsageStatus != nil {
			inputStatus = *record.InputUsageStatus
		}
		if record.CachedUsageStatus != nil {
			cachedStatus = *record.CachedUsageStatus
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_usage
			(request_id, input_status, cached_status) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE
			input_status = IF(VALUES(input_status) = 'missing' AND input_status IN ('valid', 'invalid'), input_status, VALUES(input_status)),
			cached_status = IF(VALUES(cached_status) = 'missing' AND cached_status IN ('valid', 'invalid'), cached_status, VALUES(cached_status))`,
			record.ID, inputStatus, cachedStatus); err != nil {
			return false, fmt.Errorf("phase=write_usage_status: %w", err)
		}
	}
	if !wasFinished {
		if err := writeCodexRequestCost(ctx, tx, record, routeCommitted); err != nil {
			return false, fmt.Errorf("phase=write_cost_snapshot: %w", err)
		}
	}
	return inserted, nil
}

// Only advance an acknowledged predecessor. The conditional update checks the
// previous state under the row lock; a replay cannot count another attempt.
func advanceCodexRequest(ctx context.Context, tx *sql.Tx, record responses.RequestRecord, step responses.RequestWriteStep, status string) (bool, error) {
	var result sql.Result
	var err error
	switch step {
	case responses.RouteAfterAcceptance:
		result, err = tx.ExecContext(ctx, `UPDATE codex_relay_requests SET model=?, group_id=NULLIF(?,0), group_name=?
			WHERE id=? AND status='running' AND finished_at IS NULL AND model='' AND group_id IS NULL AND group_name=''`,
			record.Model, record.GroupID, record.GroupName, record.ID)
	case responses.FinishAfterRoute:
		result, err = tx.ExecContext(ctx, `UPDATE codex_relay_requests SET finished_at=?, status=?, error=NULLIF(?, '')
			WHERE id=? AND status='running' AND finished_at IS NULL`, record.FinishedAt, status, record.Error, record.ID)
	default:
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("phase=upsert_request: %w", err)
	}
	return oneRequestChanged(result)
}

func upsertCodexRequest(ctx context.Context, tx *sql.Tx, record responses.RequestRecord, status string) (inserted, wasFinished bool, err error) {
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM codex_relay_requests WHERE id = ? AND finished_at IS NOT NULL)`, record.ID).Scan(&wasFinished); err != nil {
		return false, false, fmt.Errorf("phase=read_previous_terminal_state: %w", err)
	}
	var finished any
	if !record.FinishedAt.IsZero() {
		finished = record.FinishedAt
	}
	base, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_requests
		(id, model, group_id, group_name, started_at, finished_at, status, error)
		VALUES (?, ?, NULLIF(?, 0), ?, ?, ?, ?, NULLIF(?, ''))
		ON DUPLICATE KEY UPDATE model = COALESCE(NULLIF(model, ''), VALUES(model)),
		group_id = COALESCE(group_id, VALUES(group_id)),
		group_name = COALESCE(NULLIF(group_name, ''), VALUES(group_name)),
		finished_at = COALESCE(VALUES(finished_at), finished_at),
		status = IF(VALUES(finished_at) IS NULL, status, VALUES(status)),
		error = IF(VALUES(finished_at) IS NULL, error, VALUES(error))`,
		record.ID, record.Model, record.GroupID, record.GroupName, record.StartedAt, finished, status, record.Error)
	if err != nil {
		return false, false, fmt.Errorf("phase=upsert_request: %w", err)
	}
	inserted, err = oneRequestChanged(base)
	return inserted, wasFinished, err
}

func oneRequestChanged(base sql.Result) (bool, error) {
	affected, err := base.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("phase=read_request_write_result: %w", err)
	}
	return affected == 1, nil
}

// The proxy accepts before reading the body. Only the initial observations
// exist here; duplicate delivery must not overwrite a later snapshot or relock.
func (s *store) acceptCodexRequest(ctx context.Context, tx *sql.Tx, record responses.RequestRecord) (bool, error) {
	base, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_requests (id, model, group_name, started_at, status)
		VALUES (?, '', '', ?, 'running') ON DUPLICATE KEY UPDATE id=id`, record.ID, record.StartedAt)
	if err != nil {
		return false, fmt.Errorf("phase=upsert_request: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_egress (request_id, mode)
		VALUES (?, ?) ON DUPLICATE KEY UPDATE request_id=request_id`, record.ID, record.EgressMode); err != nil {
		return false, fmt.Errorf("phase=write_egress_snapshot: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_upstreams (request_id, id_status, forwarding)
		VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE request_id=request_id`, record.ID, record.UpstreamRequest.IDStatus, record.UpstreamRequest.Forwarding); err != nil {
		return false, fmt.Errorf("phase=write_upstream_snapshot: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_details (request_id, protocol, node)
		VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE request_id=request_id`, record.ID, record.Protocol, s.node); err != nil {
		return false, fmt.Errorf("phase=write_request_details: %w", err)
	}
	return oneRequestChanged(base)
}

func (s *store) writeRequestDetails(ctx context.Context, tx *sql.Tx, record responses.RequestRecord, wasFinished bool) error {
	if upstream := record.UpstreamRequest; upstream.Forwarding != "" {
		// Keep the first response snapshot when progress or terminal updates are replayed.
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_upstreams
			(request_id, upstream_id, id_source, id_status, forwarding, http_status)
			VALUES (?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, 0))
			ON DUPLICATE KEY UPDATE upstream_id = IF(http_status IS NULL, COALESCE(VALUES(upstream_id), upstream_id), upstream_id),
			id_source = IF(http_status IS NULL, COALESCE(VALUES(id_source), id_source), id_source),
			id_status = IF(http_status IS NULL AND VALUES(http_status) IS NOT NULL, VALUES(id_status), id_status),
			forwarding = CASE WHEN forwarding = 'forwarded' OR VALUES(forwarding) = 'forwarded' THEN 'forwarded'
				WHEN forwarding = 'unknown' OR VALUES(forwarding) = 'unknown' THEN 'unknown' ELSE forwarding END,
			http_status = COALESCE(http_status, VALUES(http_status))`,
			record.ID, upstream.ID, upstream.Source, upstream.IDStatus, upstream.Forwarding, upstream.HTTPStatus); err != nil {
			return fmt.Errorf("phase=write_upstream_snapshot: %w", err)
		}
	}
	// Live progress stays separate from history until the terminal snapshot.
	var firstByte any
	if record.Status != "running" && !record.FirstByteAt.IsZero() {
		firstByte = record.FirstByteAt
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_details
		(request_id, protocol, node, first_byte_at,
		input_tokens, output_tokens, total_tokens, cached_tokens, cost_amount, cost_unit)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))
		ON DUPLICATE KEY UPDATE first_byte_at = COALESCE(first_byte_at, VALUES(first_byte_at)),
		input_tokens = IF(?, COALESCE(VALUES(input_tokens), input_tokens), COALESCE(input_tokens, VALUES(input_tokens))),
		output_tokens = IF(?, COALESCE(VALUES(output_tokens), output_tokens), COALESCE(output_tokens, VALUES(output_tokens))),
		total_tokens = IF(?, COALESCE(VALUES(total_tokens), total_tokens), COALESCE(total_tokens, VALUES(total_tokens))),
		cached_tokens = IF(?, COALESCE(VALUES(cached_tokens), cached_tokens), COALESCE(cached_tokens, VALUES(cached_tokens))),
		cost_unit = IF(? AND VALUES(cost_amount) IS NOT NULL, NULLIF(VALUES(cost_unit), ''), IF(cost_amount IS NULL, COALESCE(cost_unit, VALUES(cost_unit)), cost_unit)),
		cost_amount = IF(?, COALESCE(VALUES(cost_amount), cost_amount), COALESCE(cost_amount, VALUES(cost_amount)))`,
		record.ID, record.Protocol, s.node, firstByte,
		record.InputTokens, record.OutputTokens, record.TotalTokens, record.CachedTokens, record.CostAmount, record.CostUnit,
		!wasFinished, !wasFinished, !wasFinished, !wasFinished, !wasFinished, !wasFinished)
	if err != nil {
		return fmt.Errorf("phase=write_request_details: %w", err)
	}
	return nil
}

func writeCodexRequestCost(ctx context.Context, tx *sql.Tx, record responses.RequestRecord, routeCommitted bool) error {
	snapshot := record.CostSnapshot
	if snapshot.StationID == 0 && snapshot.ConnectionID == 0 && snapshot.Provider == "" && snapshot.RemoteGroupID == "" {
		return nil
	}
	var standardAmount, estimateAmount, estimateReason any
	var quoteCapturedAt any
	if !snapshot.QuoteCapturedAt.IsZero() {
		quoteCapturedAt = snapshot.QuoteCapturedAt.UTC().Format("2006-01-02 15:04:05.999999")
	}
	var batch estimateBatch
	estimateRecorded := !record.FinishedAt.IsZero()
	if estimateRecorded {
		calculation := estimateCodexRequestCost(codexRequestCostSnapshot{
			Model: record.Model, Currency: snapshot.Currency,
			QuoteUpdatedAt: snapshot.QuoteUpdatedAt, CachedPrice: snapshot.CachedPrice, LongCachedPrice: snapshot.LongCachedPrice,
			CachedTokens: record.CachedTokens, CacheInvalid: record.CachedUsageStatus != nil && *record.CachedUsageStatus == "invalid",
			InputPricePerMillion: snapshot.InputPricePerMillion, OutputPricePerMillion: snapshot.OutputPricePerMillion,
			LongContext: snapshot.LongContext, LongContextThreshold: snapshot.LongContextThreshold,
			LongContextInputMultiplier:  snapshot.LongContextInputMultiplier,
			LongContextOutputMultiplier: snapshot.LongContextOutputMultiplier,
			GroupMultiplier:             snapshot.GroupMultiplier,
		}, record.InputTokens, record.OutputTokens)
		if calculation.StandardAmount != nil {
			if err := batch.add(record.ID, calculation); err != nil {
				return err
			}
		}
		standardAmount = optionalCostString(calculation.StandardAmount)
		estimateAmount = optionalCostString(calculation.EstimateAmount)
		estimateReason = nullableCostString(calculation.Reason)
		if routeCommitted {
			result, err := tx.ExecContext(ctx, `UPDATE codex_relay_request_costs SET
				standard_amount=COALESCE(?, standard_amount), estimate_amount=COALESCE(?, estimate_amount),
				estimate_reason=COALESCE(?, estimate_reason), estimate_recorded=1
				WHERE request_id=? AND estimate_recorded=0`, standardAmount, estimateAmount, estimateReason, record.ID)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed == 1 {
				return batch.save(ctx, tx)
			}
			// A missing or already finalized row still needs the idempotent upsert.
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_costs
		(request_id, connection_id, provider, panel_origin, gateway_base_url, account_id_hash,
		remote_group_id, remote_key_id, group_multiplier, quote_captured_at, currency, price_version,
		input_price_per_million, output_price_per_million, long_context, long_context_threshold,
		long_context_input_multiplier, long_context_output_multiplier,
		standard_amount, estimate_amount, estimate_reason, estimate_recorded)
		VALUES (?, NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''),
		NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''),
		?, ?, ?, NULLIF(?, 0), ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
		standard_amount = IF(estimate_recorded = 0, COALESCE(VALUES(standard_amount), standard_amount), standard_amount),
		estimate_amount = IF(estimate_recorded = 0, COALESCE(VALUES(estimate_amount), estimate_amount), estimate_amount),
		estimate_reason = IF(estimate_recorded = 0, COALESCE(VALUES(estimate_reason), estimate_reason), estimate_reason),
		estimate_recorded = IF(estimate_recorded = 0, VALUES(estimate_recorded), estimate_recorded)`,
		record.ID, snapshot.ConnectionID, snapshot.Provider, snapshot.PanelURL, snapshot.BaseURL, snapshot.AccountIDHash,
		snapshot.RemoteGroupID, snapshot.RemoteKeyID, optionalCostString(snapshot.GroupMultiplier), quoteCapturedAt,
		nullableCostString(snapshot.Currency), nullableCostString(snapshot.PriceVersion), nullableCostString(snapshot.InputPricePerMillion),
		nullableCostString(snapshot.OutputPricePerMillion), snapshot.LongContext, snapshot.LongContextThreshold,
		nullableCostString(snapshot.LongContextInputMultiplier), nullableCostString(snapshot.LongContextOutputMultiplier),
		standardAmount, estimateAmount, estimateReason, estimateRecorded)
	if err != nil {
		return err
	}
	return batch.save(ctx, tx)
}

func optionalCostString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableCostString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

type codexRequestListResult struct {
	Requests []codexRelayRequestView `json:"requests"`
	Total    int64                   `json:"total"`
	Page     int                     `json:"page"`
	PageSize int                     `json:"page_size"`
}

func (s *store) listCodexRequestsPage(parent context.Context, page, pageSize, offset int, failuresOnly, current bool) (codexRequestListResult, error) {
	parent = dbtraffic.History.Context(parent)
	result := codexRequestListResult{Requests: []codexRelayRequestView{}, Page: page, PageSize: pageSize}
	err := s.withCodexChannelRead(parent, func(ctx context.Context, tx *sql.Tx) error {
		where := " WHERE " + codexTerminalSQL
		var args []any
		if current {
			where += " AND " + codexNodeScopeSQL
			args = append(args, s.nodeID)
		}
		if failuresOnly {
			where += " AND r.status = 'error'"
		}
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM codex_relay_requests r"+where, args...).Scan(&result.Total); err != nil {
			return err
		}
		query := where + codexRequestOrder + " LIMIT ? OFFSET ?"
		items, err := queryCodexRequests(ctx, tx, query, append(args, pageSize, offset)...)
		result.Requests = items
		return err
	})
	return result, err
}

func (s *store) listCodexRequests() ([]codexRelayRequestView, error) {
	var items []codexRelayRequestView
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		var err error
		items, err = queryCodexRequests(ctx, conn, codexRequestOrder)
		return err
	})
	return items, err
}

const (
	codexTerminalSQL        = "r.status IN ('success','error','disconnected')" // Includes recovered interruptions, even without finished_at.
	codexInterruptionJoin   = " LEFT JOIN codex_relay_interruptions interruption ON interruption.request_id=r.id"
	codexRequestStatus      = "IF(r.status='disconnected' AND interruption.request_id IS NOT NULL, 'interrupted', r.status)"
	codexRequestDetailsJoin = " LEFT JOIN codex_relay_request_details d ON d.request_id = r.id"
	codexRequestJoins       = ` FROM codex_relay_requests r
		LEFT JOIN codex_relay_request_stations s ON s.request_id = r.id` + codexRequestDetailsJoin +
		` LEFT JOIN codex_relay_request_routes route_snapshot ON route_snapshot.request_id = r.id` +
		` LEFT JOIN codex_relay_request_attempts attempt ON attempt.request_id = r.id` +
		` LEFT JOIN codex_relay_request_costs fees ON fees.request_id = r.id`
	codexRequestStationID   = "COALESCE(s.station_id, d.station_id)"
	codexRequestStationName = "IF(s.request_id IS NULL, d.station_name, s.station_name)"
	codexRequestGroupID     = "COALESCE(r.group_id, 0)"
	codexRequestOrder       = " ORDER BY r.started_at DESC, r.id DESC"
	codexRequestDuration    = `CASE WHEN r.finished_at >= r.started_at
		THEN TIMESTAMPDIFF(MICROSECOND, r.started_at, r.finished_at) END`
	codexRequestFirstByte = `CASE WHEN d.first_byte_at >= r.started_at
		THEN TIMESTAMPDIFF(MICROSECOND, r.started_at, d.first_byte_at) END`
)

type codexRequestQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryCodexRequests(ctx context.Context, db codexRequestQueryer, suffix string, args ...any) ([]codexRelayRequestView, error) {
	rows, err := db.QueryContext(ctx, `SELECT r.id, d.protocol, d.node, r.model,
			reasoning.reasoning_effort, reasoning.request_id IS NOT NULL,
			`+codexRequestStationID+`, `+codexRequestStationName+`, `+codexRequestGroupID+`, r.group_name,
			route_snapshot.position, route_snapshot.auto_switched, route_snapshot.route_reason,
			e.mode, e.proxy_node_id, e.proxy_name,
			DATE_FORMAT(r.started_at, '%Y-%m-%dT%H:%i:%s.%fZ'),
			DATE_FORMAT(d.first_byte_at, '%Y-%m-%dT%H:%i:%s.%fZ'),
			DATE_FORMAT(r.finished_at, '%Y-%m-%dT%H:%i:%s.%fZ'),
			(`+codexRequestFirstByte+`) / 1000e0,
			(`+codexRequestDuration+`) / 1000e0,
			0, NULL,
			d.input_tokens, d.output_tokens, d.total_tokens, d.cached_tokens,
			COALESCE(request_usage.input_status, CASE WHEN d.input_tokens IS NULL THEN 'missing' WHEN d.input_tokens < 0 THEN 'invalid' ELSE 'valid' END),
			COALESCE(request_usage.cached_status, CASE WHEN d.cached_tokens IS NULL THEN 'missing' WHEN d.cached_tokens < 0 THEN 'invalid' ELSE 'valid' END),
			d.cost_amount, d.cost_unit,
			ce.basis,DATE_FORMAT(ce.calculated_at,'%Y-%m-%dT%H:%i:%s.%fZ'),fees.standard_amount, fees.estimate_amount, fees.currency, fees.estimate_reason,
			price_fill.version, price_fill.kind, DATE_FORMAT(price_fill.at, '%Y-%m-%dT%H:%i:%s.%fZ'),
			price_fill.observed_at, price_fill.input_price, price_fill.output_price,
			`+codexRequestStatus+`, COALESCE(r.error, ''), upstreams.upstream_id, upstreams.id_source, upstreams.id_status, upstreams.forwarding, upstreams.http_status,
			attempt.retry_group, COALESCE(attempt.retry_attempt, 0), COALESCE(attempt.tool_call_count, 0), COALESCE(attempt.tool_result_count, 0), COALESCE(attempt.continuity_status, ''), COALESCE(attempt.failure_kind, '')`+codexRequestJoins+codexInterruptionJoin+`
		LEFT JOIN codex_relay_request_egress e ON e.request_id = r.id
		LEFT JOIN codex_cache_estimates ce ON ce.request_id=r.id
 LEFT JOIN official_price_backfills price_fill ON price_fill.request_id = r.id
		LEFT JOIN codex_relay_request_usage request_usage ON request_usage.request_id = r.id
		LEFT JOIN codex_relay_request_reasoning reasoning ON reasoning.request_id = r.id
			LEFT JOIN codex_relay_request_upstreams upstreams ON upstreams.request_id = r.id`+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]codexRelayRequestView, 0)
	for rows.Next() {
		var item codexRelayRequestView
		var egressMode, proxyNodeID, proxyName sql.NullString
		var upstreamID, upstreamSource, upstreamIDStatus, upstreamForwarding sql.NullString
		var upstreamHTTPStatus sql.NullInt16
		var rawBasis, calculatedAt sql.NullString
		var standardAmount, estimateAmount, costCurrency, estimateReason sql.NullString
		var fillVersion, fillKind, fillAt, fillObserved, fillInput, fillOutput sql.NullString
		var routePosition sql.NullInt64
		var routeSwitched sql.NullBool
		var routeReason sql.NullString
		if err := rows.Scan(&item.ID, &item.Protocol, &item.Node, &item.Model,
			&item.ReasoningEffort, &item.ReasoningEffortRecorded,
			&item.StationID, &item.StationName, &item.GroupID, &item.GroupName,
			&routePosition, &routeSwitched, &routeReason,
			&egressMode, &proxyNodeID, &proxyName,
			&item.StartedAt, &item.FirstByteAt, &item.FinishedAt, &item.FirstByteMS, &item.DurationMS,
			&item.ReceivedBytes, &item.LastOutputAt,
			&item.InputTokens, &item.OutputTokens, &item.TotalTokens, &item.CachedTokens,
			&item.InputTokensStatus, &item.CachedTokensStatus,
			&item.CostAmount, &item.CostUnit, &rawBasis, &calculatedAt, &standardAmount, &estimateAmount, &costCurrency, &estimateReason,
			&fillVersion, &fillKind, &fillAt, &fillObserved, &fillInput, &fillOutput,
			&item.Status, &item.Error,
			&upstreamID, &upstreamSource, &upstreamIDStatus, &upstreamForwarding, &upstreamHTTPStatus,
			&item.RetryGroup, &item.RetryAttempt, &item.ToolCallCount, &item.ToolResultCount, &item.ContinuityStatus, &item.FailureKind); err != nil {
			return nil, err
		}
		if egressMode.Valid {
			item.EgressMode = egressMode.String
		}
		if routePosition.Valid {
			value := int(routePosition.Int64)
			item.RoutePosition = &value
		}
		if routeSwitched.Valid {
			value := routeSwitched.Bool
			item.RouteSwitched = &value
		}
		if routeReason.Valid {
			item.RouteReason = &routeReason.String
		}
		item.ProxyNodeID = nullableStringPointer(proxyNodeID)
		item.ProxyName = nullableStringPointer(proxyName)
		if fillVersion.Valid {
			item.PriceBackfill = &priceBackfillView{Version: fillVersion.String, Kind: fillKind.String, At: fillAt.String, ObservedAt: fillObserved.String, Input: fillInput.String, Output: fillOutput.String}
		}
		if upstreamForwarding.Valid {
			item.UpstreamRequest = &responses.UpstreamRequest{ID: upstreamID.String, Source: upstreamSource.String,
				IDStatus: upstreamIDStatus.String, Forwarding: upstreamForwarding.String, HTTPStatus: int(upstreamHTTPStatus.Int16)}
		}
		if standardAmount.Valid || estimateAmount.Valid || costCurrency.Valid || estimateReason.Valid {
			currency := nullableStringPointer(costCurrency)
			standardReason := nullableStringPointer(estimateReason)
			if standardAmount.Valid || estimateReason.String == "group_quote_missing" {
				standardReason = nil
			}
			item.StandardCost = &codexRequestMoney{Amount: nullableStringPointer(standardAmount), Currency: currency, Reason: standardReason}
			item.Estimate = &codexRequestMoney{Amount: nullableStringPointer(estimateAmount), Currency: currency,
				Reason: nullableStringPointer(estimateReason)}
		}
		// Keep the legacy wire shape without implying a settlement or pending work.
		item.Billing.Status = "disabled"
		item.ExcludedReason = billingReason("billing_disabled")
		if rawBasis.Valid && item.Estimate != nil {
			var basis estimateBasis
			if err := json.Unmarshal([]byte(rawBasis.String), &basis); err != nil {
				return nil, err
			}
			basis.CalculatedAt = calculatedAt.String
			if basis.Amount != nil {
				item.Estimate.Amount = basis.Amount
			}
			item.EstimateBasis = &basis
		}
		if item.OutputTokens != nil && item.DurationMS != nil && *item.DurationMS > 0 {
			speed := float64(*item.OutputTokens) * 1000 / *item.DurationMS
			item.OutputTPS = &speed
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func nullableStringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	result := value.String
	return &result
}
