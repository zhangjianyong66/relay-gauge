package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type codexLatencySample struct {
	ID        string   `json:"id"`
	Model     string   `json:"model"`
	StartedAt string   `json:"started_at"`
	Station   string   `json:"station_name"`
	Group     string   `json:"group_name"`
	Duration  float64  `json:"duration_ms"`
	OutputTPS *float64 `json:"output_tps,omitempty"`
}

type codexLatencyResult struct {
	AsOf       time.Time            `json:"as_of"`
	Kind       string               `json:"kind"`
	Minutes    int                  `json:"minutes"`
	Average    *float64             `json:"average_ms"`
	AverageTPS *float64             `json:"average_tps"`
	Samples    int64                `json:"samples"`
	Requests   []codexLatencySample `json:"requests"`
}

func (s *store) codexLatency(ctx context.Context, node, kind string, minutes int, now time.Time) (codexLatencyResult, error) {
	if (kind != "first_byte" && kind != "duration" && kind != "output_tps") ||
		(minutes != 5 && minutes != 15 && minutes != 30 && minutes != 60) {
		return codexLatencyResult{}, errors.New("无效的指标统计范围。")
	}
	return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (codexLatencyResult, error) {
		return queryCodexLatency(ctx, conn, node, kind, minutes, now)
	})
}

func queryCodexLatency(ctx context.Context, conn *sql.Conn, node, kind string, minutes int, now time.Time) (codexLatencyResult, error) {
	now = now.UTC().Truncate(time.Microsecond)
	result := codexLatencyResult{AsOf: now, Kind: kind, Minutes: minutes, Requests: []codexLatencySample{}}
	cutoff := now.Add(-time.Duration(minutes) * time.Minute)
	condition := "d.first_byte_at >= r.started_at AND d.first_byte_at >= ? AND d.first_byte_at <= ?"
	value := codexRequestFirstByte
	if kind == "duration" {
		condition = "r.status = 'success' AND r.finished_at >= ? AND r.finished_at <= ? AND r.finished_at >= r.started_at"
		value = codexRequestDuration
	} else if kind == "output_tps" {
		condition = codexTerminalSQL + " AND d.output_tokens >= 0 AND r.finished_at >= ? AND r.finished_at <= ? AND r.finished_at > r.started_at"
		value = "d.output_tokens * 1000000e0 / " + codexRequestDuration
	}
	averageValue := "AVG((" + value + ")/1000e0) OVER ()"
	if kind == "output_tps" {
		averageValue = "SUM(d.output_tokens) OVER () * 1000000e0 / NULLIF(SUM(" + codexRequestDuration + ") OVER (), 0)"
	}
	// Window functions cover the entire sample set before the display limit.
	query := `SELECT r.id, r.model, DATE_FORMAT(r.started_at, '%Y-%m-%dT%H:%i:%s.%fZ'),
		COALESCE(` + codexRequestStationName + `, ''), r.group_name, ` + sampleValue(kind, value) +
		`, COUNT(*) OVER (), ` + averageValue + codexMetricJoins + ` WHERE ` + condition
	args := []any{cutoff, now}
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	query += " ORDER BY " + value + " DESC, r.id ASC LIMIT 200"
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return codexLatencyResult{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var sample codexLatencySample
		var sampleValue, average float64
		if err := rows.Scan(&sample.ID, &sample.Model, &sample.StartedAt, &sample.Station, &sample.Group, &sampleValue, &result.Samples, &average); err != nil {
			return codexLatencyResult{}, err
		}
		if kind == "output_tps" {
			result.AverageTPS = &average
			sample.OutputTPS = &sampleValue
		} else {
			result.Average = &average
			sample.Duration = sampleValue
		}
		result.Requests = append(result.Requests, sample)
	}
	return result, rows.Err()
}

func sampleValue(kind, value string) string {
	if kind == "output_tps" {
		return value
	}
	return "(" + value + ")/1000e0"
}
