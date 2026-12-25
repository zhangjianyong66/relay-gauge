package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

const (
	codexRequestOwnerSQL = "IS_USED_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii), LEFT(SHA2(r.id, 256), 40)))"
	codexRunningOwnerSQL = "r.status = 'running' AND r.finished_at IS NULL AND " + codexRequestOwnerSQL
	codexTrendMinutes    = 60
	codexNodeScopeSQL    = "CAST(d.node AS BINARY) = CAST(? AS BINARY)"
)

type codexOverview struct {
	AsOf     time.Time               `json:"as_of"`
	Total    int64                   `json:"total"`
	Active   int64                   `json:"active"`
	RPM      int64                   `json:"rpm"`
	TPM      json.Number             `json:"tpm"`
	Trend    []codexOverviewMinute   `json:"trend"`
	Requests []codexRelayRequestView `json:"requests"`
}

type codexOverviewMinute struct {
	Minute time.Time   `json:"minute"`
	RPM    int64       `json:"rpm"`
	TPM    json.Number `json:"tpm"`
}

func (s *store) codexOverview(ctx context.Context, node string, now time.Time) (codexOverview, error) {
	return s.codexOverviewWithRecent(ctx, node, now, 100, false)
}

func (s *store) codexOverviewWithRecent(ctx context.Context, node string, now time.Time, limit int, failuresOnly bool) (codexOverview, error) {
	ctx = dbtraffic.Overview.Context(ctx)
	// Dashboard reads use a pooled connection so a full history count does not
	// block the worker's connection or risk its named locks on timeout.
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexOverview{}, err
	}
	defer tx.Rollback()

	asOf := now.UTC().Truncate(time.Microsecond)
	result := codexOverview{AsOf: asOf, TPM: "0", Trend: make([]codexOverviewMinute, codexTrendMinutes)}
	totalSQL := "SELECT COUNT(*) FROM codex_relay_requests r"
	activeSQL := totalSQL
	var scopeArgs []any
	if node != "" {
		totalSQL += codexRequestDetailsJoin + " WHERE " + codexNodeScopeSQL
		activeSQL += codexRequestDetailsJoin
		scopeArgs = []any{node}
	}
	// Check the live locks before scanning request history.
	activeSQL += " WHERE " + codexRunningOwnerSQL + " IS NOT NULL"
	if node != "" {
		activeSQL += " AND " + codexNodeScopeSQL
	}
	if err := tx.QueryRowContext(ctx, activeSQL, append([]any{codexRequestLockPrefix}, scopeArgs...)...).Scan(&result.Active); err != nil {
		return codexOverview{}, err
	}
	if err := tx.QueryRowContext(ctx, totalSQL, scopeArgs...).Scan(&result.Total); err != nil {
		return codexOverview{}, err
	}

	start := asOf.Truncate(time.Minute).Add(-(codexTrendMinutes - 1) * time.Minute)
	for i := range result.Trend {
		result.Trend[i] = codexOverviewMinute{Minute: start.Add(time.Duration(i) * time.Minute), TPM: "0"}
	}
	if err := readCodexTrend(ctx, tx, &result, node, start, asOf); err != nil {
		return codexOverview{}, err
	}

	conditions := make([]string, 0, 2)
	var recentArgs []any
	if node != "" {
		conditions = append(conditions, codexNodeScopeSQL)
		recentArgs = append(recentArgs, node)
	}
	if failuresOnly {
		conditions = append(conditions, "r.status = 'error'")
	}
	recentSQL := codexRequestOrder + " LIMIT ?"
	if len(conditions) > 0 {
		recentSQL = " WHERE " + strings.Join(conditions, " AND ") + recentSQL
	}
	recentArgs = append(recentArgs, limit)
	result.Requests, err = queryCodexRequests(ctx, tx, recentSQL, recentArgs...)
	if err != nil {
		return codexOverview{}, err
	}
	return result, tx.Commit()
}

func readCodexTrend(ctx context.Context, tx *sql.Tx, result *codexOverview, node string, start, now time.Time) error {
	recent := now.Add(-time.Minute)
	query := `SELECT TIMESTAMPDIFF(MINUTE, ?, r.finished_at) AS bucket,
		COUNT(*), COALESCE(SUM(d.total_tokens), 0),
		COUNT(CASE WHEN r.finished_at >= ? THEN 1 END),
		COALESCE(SUM(CASE WHEN r.finished_at >= ? THEN d.total_tokens END), 0)
		FROM codex_relay_requests r` + codexRequestDetailsJoin + `
		WHERE r.status = 'success' AND r.finished_at >= ? AND r.finished_at <= ?`
	args := []any{start, recent, recent, start, now}
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	// The rollup gives the rolling one-minute cards from the same rows as the chart.
	rows, err := tx.QueryContext(ctx, query+" GROUP BY bucket WITH ROLLUP", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var bucket sql.NullInt64
		var rpm, recentRPM int64
		var tpm, recentTPM json.Number
		if err := rows.Scan(&bucket, &rpm, &tpm, &recentRPM, &recentTPM); err != nil {
			return err
		}
		if bucket.Valid {
			result.Trend[bucket.Int64].RPM, result.Trend[bucket.Int64].TPM = rpm, tpm
		} else {
			result.RPM, result.TPM = recentRPM, recentTPM
		}
	}
	return rows.Err()
}

type codexMinuteRequestPage struct {
	Requests []codexRelayRequestView `json:"requests"`
	Total    int64                   `json:"total"`
	Page     int                     `json:"page"`
	PageSize int                     `json:"page_size"`
}

func (s *store) codexMinuteRequestsPage(ctx context.Context, node string, minute, asOf time.Time, sortByTokens bool, page, pageSize, offset int) (codexMinuteRequestPage, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexMinuteRequestPage{}, err
	}
	defer tx.Rollback()
	query := " WHERE r.status = 'success' AND r.finished_at >= ? AND r.finished_at < ?"
	args := []any{minute, minute.Add(time.Minute)}
	if !asOf.IsZero() {
		query += " AND r.finished_at <= ?"
		args = append(args, asOf.UTC().Truncate(time.Microsecond))
	}
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	result := codexMinuteRequestPage{Requests: []codexRelayRequestView{}, Page: page, PageSize: pageSize}
	countQuery := "SELECT COUNT(*) FROM codex_relay_requests r" + codexRequestDetailsJoin + query
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&result.Total); err != nil {
		return result, err
	}
	query += " ORDER BY "
	if sortByTokens {
		query += "d.total_tokens DESC, "
	}
	items, err := queryCodexRequests(ctx, tx, query+"r.finished_at DESC, r.id DESC LIMIT ? OFFSET ?", append(args, pageSize, offset)...)
	result.Requests = items
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func (s *store) codexMinuteRequests(ctx context.Context, node string, minute, asOf time.Time, sortByTokens bool) ([]codexRelayRequestView, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	query := " WHERE r.status = 'success' AND r.finished_at >= ? AND r.finished_at < ?"
	args := []any{minute, minute.Add(time.Minute)}
	if !asOf.IsZero() {
		query += " AND r.finished_at <= ?"
		args = append(args, asOf.UTC().Truncate(time.Microsecond))
	}
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	query += " ORDER BY "
	if sortByTokens {
		query += "d.total_tokens DESC, "
	}
	return queryCodexRequests(ctx, s.db, query+"r.finished_at DESC, r.id DESC", args...)
}
