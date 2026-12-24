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
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	result := codexLatencyResult{Kind: kind, Minutes: minutes, Requests: []codexLatencySample{}}
	cutoff := now.UTC().Add(-time.Duration(minutes) * time.Minute)
	condition := "d.first_byte_at >= r.started_at AND d.first_byte_at >= ? AND d.first_byte_at <= ?"
	value := codexRequestFirstByte
	if kind == "duration" {
		condition = "r.status = 'success' AND r.finished_at >= ? AND r.finished_at <= ? AND r.finished_at >= r.started_at"
		value = codexRequestDuration
	} else if kind == "output_tps" {
		condition = "d.output_tokens >= 0 AND " + codexRequestDuration + " > 0 AND r.finished_at >= ? AND r.finished_at <= ? AND r.finished_at >= r.started_at"
		value = "d.output_tokens * 1000000e0 / " + codexRequestDuration
	}
	averageValue := "AVG((" + value + ")/1000e0)"
	if kind == "output_tps" {
		averageValue = "SUM(d.output_tokens) * 1000000e0 / NULLIF(SUM(" + codexRequestDuration + "), 0)"
	}
	query := `SELECT ` + averageValue + `, COUNT(*) FROM codex_relay_requests r` + codexRequestDetailsJoin + ` WHERE ` + condition
	args := []any{cutoff, now.UTC()}
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	var average sql.NullFloat64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&average, &result.Samples); err != nil {
		return codexLatencyResult{}, err
	}
	if average.Valid {
		if kind == "output_tps" {
			result.AverageTPS = &average.Float64
		} else {
			result.Average = &average.Float64
		}
	}

	query = `SELECT r.id, r.model, DATE_FORMAT(r.started_at, '%Y-%m-%dT%H:%i:%s.%fZ'),
		COALESCE(` + codexRequestStationName + `, ''), r.group_name, ` + sampleValue(kind, value) + codexRequestJoins + ` WHERE ` + condition
	if node != "" {
		query += " AND " + codexNodeScopeSQL
	}
	query += " ORDER BY " + value + " DESC, r.id ASC LIMIT 200"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return codexLatencyResult{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var sample codexLatencySample
		var sampleValue float64
		if err := rows.Scan(&sample.ID, &sample.Model, &sample.StartedAt, &sample.Station, &sample.Group, &sampleValue); err != nil {
			return codexLatencyResult{}, err
		}
		if kind == "output_tps" {
			sample.OutputTPS = &sampleValue
		} else {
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
