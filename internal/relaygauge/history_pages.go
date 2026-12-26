package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

var errHistoryChanged = errors.New("历史数据已变化，请刷新后重新查看。")

// A consistency check, not an authorization token. Every read still applies
// session, scope and filter checks and uses its own short read-only transaction.
func historyBoundary(snapshot string) (time.Time, error) {
	if snapshot == "" {
		return time.Now().UTC().Truncate(time.Microsecond), nil
	}
	raw, hash, ok := strings.Cut(snapshot, ".")
	n, err := strconv.ParseInt(raw, 10, 64)
	t := time.UnixMicro(n).UTC()
	if !ok || len(hash) != 64 || err != nil || t.Year() < 1000 || t.Year() > 9999 {
		return time.Time{}, validationError("无效的历史快照，请刷新。")
	}
	return t, nil
}

func historySnapshot(to time.Time, fields ...any) string {
	data, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%d.%x", to.UnixMicro(), sha256.Sum256(data))
}

type HistoryPage struct {
	Snapshot string `json:"snapshot"`
	AsOf     string `json:"as_of"`
	Total    int64  `json:"total"`
	Page     int    `json:"page"`
	PageSize int    `json:"page_size"`
}

// Deliberately separate wire projection: never cache diagnostics, upstream
// identifiers, price provenance or other single-request details.
type requestSummary struct {
	ID                      string             `json:"id"`
	Protocol                *string            `json:"protocol"`
	Model                   string             `json:"model"`
	ReasoningEffort         *string            `json:"reasoning_effort,omitempty"`
	ReasoningEffortRecorded bool               `json:"reasoning_effort_recorded"`
	StationID               *int64             `json:"station_id,omitempty"`
	StationName             *string            `json:"station_name,omitempty"`
	GroupID                 int64              `json:"group_id"`
	GroupName               string             `json:"group_name"`
	EgressMode              *string            `json:"egress_mode,omitempty"`
	ProxyName               *string            `json:"proxy_name,omitempty"`
	StartedAt               string             `json:"started_at"`
	FirstByteMS             *float64           `json:"first_byte_ms"`
	DurationMS              *float64           `json:"duration_ms,omitempty"`
	OutputTPS               *float64           `json:"output_tps,omitempty"`
	InputTokens             *int64             `json:"input_tokens"`
	OutputTokens            *int64             `json:"output_tokens"`
	CachedTokens            *int64             `json:"cached_tokens,omitempty"`
	InputStatus             *string            `json:"input_tokens_status,omitempty"`
	CachedStatus            *string            `json:"cached_tokens_status,omitempty"`
	Estimate                *codexRequestMoney `json:"estimate"`
	Status                  string             `json:"status"`
	Summary                 bool               `json:"summary"`
}

const historyJoins = ` FROM codex_relay_requests r LEFT JOIN codex_relay_request_stations s ON s.request_id=r.id` + codexRequestDetailsJoin
const historyAmountSQL = `COALESCE(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(ce.basis,'$.amount')),'null'),fees.estimate_amount)`
const historyCostsSQL = ` LEFT JOIN codex_relay_request_costs fees ON fees.request_id=r.id LEFT JOIN codex_cache_estimates ce ON ce.request_id=r.id`

func queryRequestSummaries(ctx context.Context, tx *sql.Tx, ids string, args ...any) ([]requestSummary, error) {
	// Limit before touching the per-request tables, including for a deep offset.
	rows, err := tx.QueryContext(ctx, `SELECT r.id,d.protocol,r.model,x.reasoning_effort,x.request_id IS NOT NULL,`+codexRequestStationID+`,`+codexRequestStationName+`,`+codexRequestGroupID+`,r.group_name,
 e.mode,e.proxy_name,DATE_FORMAT(r.started_at,'%Y-%m-%dT%H:%i:%s.%fZ'),(`+codexRequestFirstByte+`)/1000e0,(`+codexRequestDuration+`)/1000e0,
 d.input_tokens,d.output_tokens,d.cached_tokens,
 COALESCE(u.input_status, CASE WHEN d.input_tokens IS NULL THEN 'missing' WHEN d.input_tokens < 0 THEN 'invalid' ELSE 'valid' END),
 COALESCE(u.cached_status, CASE WHEN d.cached_tokens IS NULL THEN 'missing' WHEN d.cached_tokens < 0 THEN 'invalid' ELSE 'valid' END),`+historyAmountSQL+`,fees.currency,fees.estimate_reason,`+codexRequestStatus+historyJoins+`
 JOIN (`+ids+`) page ON page.id=r.id`+codexInterruptionJoin+historyCostsSQL+`
 LEFT JOIN codex_relay_request_reasoning x ON x.request_id=r.id
 LEFT JOIN codex_relay_request_egress e ON e.request_id=r.id
 LEFT JOIN codex_relay_request_usage u ON u.request_id=r.id`+codexRequestOrder, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []requestSummary{}
	for rows.Next() {
		item := requestSummary{Summary: true}
		var money codexRequestMoney
		if err := rows.Scan(&item.ID, &item.Protocol, &item.Model, &item.ReasoningEffort, &item.ReasoningEffortRecorded, &item.StationID, &item.StationName, &item.GroupID, &item.GroupName, &item.EgressMode, &item.ProxyName, &item.StartedAt, &item.FirstByteMS, &item.DurationMS, &item.InputTokens, &item.OutputTokens, &item.CachedTokens, &item.InputStatus, &item.CachedStatus, &money.Amount, &money.Currency, &money.Reason, &item.Status); err != nil {
			return nil, err
		}
		if money.Amount != nil || money.Currency != nil || money.Reason != nil {
			item.Estimate = &money
		}
		if item.DurationMS != nil && *item.DurationMS > 0 && item.OutputTokens != nil {
			speed := float64(*item.OutputTokens) * 1000 / *item.DurationMS
			item.OutputTPS = &speed
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *store) readHistory(parent context.Context, q url.Values, page, size, offset int) (any, error) {
	where := " WHERE " + codexTerminalSQL
	var args []any
	node := ""
	if q.Get("scope") == "current" {
		node = s.nodeID
		where += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	if q.Get("status") == "error" {
		where += " AND r.status='error'"
	}
	var response any
	err := s.withCodexChannelRead(dbtraffic.History.Context(parent), func(ctx context.Context, tx *sql.Tx) error {
		if q.Has("id") {
			id := q.Get("id")
			if id == "" || len(id) > 80 || len(q["id"]) != 1 {
				return validationError("请求编号无效。")
			}
			items, err := queryCodexRequests(ctx, tx, where+" AND r.id=?", append(args, id)...)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				return sql.ErrNoRows
			}
			response = items[0]
			return nil
		}
		token := q.Get("snapshot")
		to, err := historyBoundary(token)
		if err != nil {
			return err
		}
		where := where + " AND r.started_at<?"
		args := append(args, to)
		result := struct {
			HistoryPage
			Requests []requestSummary `json:"requests"`
		}{HistoryPage: HistoryPage{Page: page, PageSize: size, AsOf: to.Format(time.RFC3339Nano)}}
		countWhere := where
		successSQL := "COUNT(IF(r.status='success',1,NULL))"
		var params []any
		if q.Get("scope") != "current" && q.Get("status") == "" {
			// Count the dominant status by subtraction in this same read view.
			// Keep the primary count unfiltered; the two disjoint exclusions
			// use started_at and (status, started_at) ranges. List the entire
			// non-success ENUM (including MySQL's invalid value) because <>
			// scans the whole index instead of seeking those ranges.
			successSQL = `(SELECT COUNT(*) FROM codex_relay_requests FORCE INDEX (PRIMARY))
 - (SELECT COUNT(*) FROM codex_relay_requests WHERE started_at>=?) - COUNT(*)`
			countWhere = " WHERE r.status IN ('running','error','disconnected','') AND r.started_at<?"
			params = append(params, to)
		}
		// A late finish can replace an interruption without changing the
		// disconnected count. Bind marker IDs against the original filter.
		// Both backfill tables are insert-once. Subtract newer requests via
		// the start index so ordinary new traffic does not invalidate browsing.
		var success, failed, disconnected, filled, bases int64
		var interrupted string
		params = append(params, to)
		params = append(params, args...)
		err = tx.QueryRowContext(ctx, `SELECT `+successSQL+`,COUNT(IF(r.status='error',1,NULL)),COUNT(IF(r.status='disconnected',1,NULL)),
 (SELECT COUNT(*) FROM official_price_backfills),
 (SELECT COUNT(*) FROM codex_cache_estimates)-(SELECT COUNT(*) FROM codex_relay_requests n JOIN codex_cache_estimates e ON e.request_id=n.id WHERE n.started_at>=?),
 (SELECT IF(COUNT(*)=0,'',HEX(BIT_XOR(UNHEX(SHA2(i.request_id,256)))))
  FROM codex_relay_interruptions i JOIN codex_relay_requests r ON r.id=i.request_id`+where+` AND r.status='disconnected')
 FROM codex_relay_requests r`+countWhere, append(params, args...)...).Scan(&success, &failed, &disconnected, &filled, &bases, &interrupted)
		if err != nil {
			return err
		}
		result.Total = success + failed + disconnected
		result.Snapshot = historySnapshot(to, "requests", q.Get("scope"), node, q.Get("status"), result.Total, success, failed, filled, bases, interrupted)
		if token != "" && token != result.Snapshot {
			return errHistoryChanged
		}
		result.Requests, err = queryRequestSummaries(ctx, tx, "SELECT r.id FROM codex_relay_requests r"+where+codexRequestOrder+" LIMIT ? OFFSET ?", append(args, size, offset)...)
		response = result
		return err
	})
	return response, err
}

func (h *benchmarkHandler) getHistory(w http.ResponseWriter, r *http.Request, q url.Values, page, size, offset int) {
	var result any
	var err error
	if q.Has("id") {
		result, err = h.workspace.shareWorkbenchRead(r, func(ctx context.Context, _ uint64) (any, error) {
			return h.workspace.readHistory(ctx, q, page, size, offset)
		})
	} else {
		result, err = h.workspace.readHistory(r.Context(), q, page, size, offset)
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "未找到该请求。")
		return
	}
	writeStoreResult(w, http.StatusOK, result, err)
}
