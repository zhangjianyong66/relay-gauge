package relaygauge

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

const (
	codexChannelPageSize         = 100
	codexChannelStationID        = "COALESCE(" + codexRequestStationID + ", 0)"
	codexRequestMetricSamplesSQL = `
		output_tokens >= 0 AND duration_us > 0 AS speed_sample,
		status = 'success' AND input_status = 'valid' AND input_tokens > 0 AND cached_status IN ('valid', 'missing') AS cache_sample`
	codexRequestMetricsSQL = `
		SUM(status = 'success') * 1e0 / NULLIF(SUM(status IN ('success', 'error')), 0),
		AVG(CASE WHEN status = 'success' THEN duration_us / 1000e0 END),
		AVG(first_byte_us / 1000e0),
		SUM(CASE WHEN speed_sample THEN output_tokens END) * 1000000e0 /
			NULLIF(SUM(CASE WHEN speed_sample THEN duration_us END), 0),
		SUM(CASE WHEN cache_sample THEN IF(cached_status = 'valid', cached_tokens, 0) END) * 1e0 /
			NULLIF(SUM(CASE WHEN cache_sample THEN input_tokens END), 0),
		COUNT(CASE WHEN cache_sample THEN 1 END)`
)

type codexChannelView struct {
	Snapshot    string                `json:"snapshot,omitempty"`
	Estimates   []codexPeriodEstimate `json:"estimates,omitempty"`
	Unestimated int64                 `json:"unestimated_requests"`
	StationID   int64                 `json:"station_id"`
	StationName string                `json:"station_name"`
	GroupID     int64                 `json:"group_id"`
	GroupName   string                `json:"group_name"`
	Requests    int64                 `json:"requests"`
	Success     int64                 `json:"success"`
	Failed      int64                 `json:"failed"`
	Canceled    int64                 `json:"canceled"`
	Interrupted int64                 `json:"interrupted"`
	Running     int64                 `json:"running"`
	codexRequestMetrics
}

type codexRequestMetrics struct {
	SuccessRate    *float64 `json:"success_rate"`
	AvgDurationMS  *float64 `json:"avg_duration_ms"`
	AvgFirstByteMS *float64 `json:"avg_first_byte_ms"`
	OutputTPS      *float64 `json:"output_tps"`
	CacheRate      *float64 `json:"cache_rate"`
	CacheSamples   int64    `json:"cache_samples"`
}

type codexChannelStatsResult struct {
	*HistoryPage
	From     string             `json:"from,omitempty"`
	To       string             `json:"to,omitempty"`
	Options  []channelOption    `json:"options,omitempty"`
	Channels []codexChannelView `json:"channels"`
	Models   []string           `json:"models"`
}

type codexChannelRequestsResult struct {
	Requests []codexRelayRequestView `json:"requests"`
	HasMore  bool                    `json:"has_more"`
}

type codexChannelFilter struct {
	currentNode           bool
	model                 string
	protocol              string
	from                  time.Time
	to                    time.Time
	stationID             *int64
	groupID               *int64
	inferStationFromGroup bool
	passedOnly            bool
	excludeFailed         bool
	before                codexChannelCursor
	page                  *HistoryPage
}

type codexChannelCursor struct {
	startedAt time.Time
	id        string
}

func (f codexChannelFilter) conditions(node string) (string, []any) {
	var conditions []string
	if !f.inferStationFromGroup || f.page != nil {
		conditions = append(conditions, codexTerminalSQL)
	}
	var args []any
	add := func(condition string, arg any) {
		conditions = append(conditions, condition)
		args = append(args, arg)
	}
	if f.currentNode {
		add(codexNodeScopeSQL, node)
	}
	if f.model != "" {
		add("CAST(r.model AS BINARY) = CAST(? AS BINARY)", f.model)
	}
	if f.protocol != "" {
		add("COALESCE(NULLIF(d.protocol, ''), 'responses') = ?", f.protocol)
	}
	if !f.from.IsZero() {
		add("r.started_at >= ?", f.from)
	}
	if !f.to.IsZero() {
		add("r.started_at < ?", f.to)
	}
	if f.stationID != nil {
		stationID := codexChannelStationID
		if f.inferStationFromGroup {
			// Ranking includes legacy requests whose only route snapshot is the group ID.
			stationID = "COALESCE(" + codexRequestStationID + ", (SELECT station_id FROM station_groups WHERE id = r.group_id))"
		}
		add(stationID+" = ?", *f.stationID)
	}
	if f.groupID != nil {
		add(codexRequestGroupID+" = ?", *f.groupID)
	}
	if f.before.id != "" {
		conditions = append(conditions, "(r.started_at < ? OR (r.started_at = ? AND r.id < ?))")
		args = append(args, f.before.startedAt, f.before.startedAt, f.before.id)
	}
	if len(conditions) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func (s *store) withCodexChannelRead(parent context.Context, action func(context.Context, *sql.Tx) error) error {
	if s.ctx == nil || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(parent, storeTimeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()

	_, err := pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (struct{}, error) {
		return struct{}{}, s.channelSnapshot(ctx, conn, action)
	})
	return err
}

func (s *store) channelSnapshot(ctx context.Context, conn *sql.Conn, action func(context.Context, *sql.Tx) error) error {
	if err := s.target.checkConnection(ctx, conn); err != nil {
		return err
	}
	var owner sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?)", instanceLockPrefix+s.instanceID).Scan(&owner); err != nil {
		return err
	}
	if !owner.Valid || owner.Int64 != s.leaseConnectionID {
		signalBackground(s.leaseWake)
		return errStoreUnavailable
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return action(ctx, tx)
}

func (s *store) listCodexChannelRequests(parent context.Context, filter codexChannelFilter) (codexChannelRequestsResult, error) {
	where, args := filter.conditions(s.nodeID)
	var result codexChannelRequestsResult
	err := s.withCodexChannelRead(parent, func(ctx context.Context, tx *sql.Tx) error {
		where, args, err := filter.judged(ctx, tx, where, args)
		if err != nil {
			return err
		}
		items, err := queryCodexRequests(ctx, tx, where+codexRequestOrder+" LIMIT ?", append(args, codexChannelPageSize+1)...)
		result.Requests = items
		return err
	})
	result.HasMore = len(result.Requests) > codexChannelPageSize
	if result.HasMore {
		result.Requests = result.Requests[:codexChannelPageSize]
	}
	return result, err
}

func (s *store) listCodexChannelStats(parent context.Context, filter codexChannelFilter) (codexChannelStatsResult, error) {
	parent = dbtraffic.Channels.Context(parent)
	var result codexChannelStatsResult
	err := s.withCodexChannelRead(parent, func(ctx context.Context, tx *sql.Tx) error {
		result = codexChannelStatsResult{Channels: []codexChannelView{}, Models: []string{}}
		if filter.page != nil {
			if err := s.channelDirectory(ctx, tx, filter, &result); err != nil {
				return err
			}
		}
		if filter.page == nil || len(result.Channels) > 0 {
			if err := s.channelMetrics(ctx, tx, filter, &result); err != nil {
				return err
			}
		}
		if filter.page != nil && len(result.Channels) > 0 {
			if err := s.channelAmounts(ctx, tx, filter, &result); err != nil {
				return err
			}
		}
		modelFilter := codexChannelFilter{currentNode: filter.currentNode, from: filter.from, to: filter.to}
		modelWhere, modelArgs := modelFilter.conditions(s.nodeID)
		models, err := tx.QueryContext(ctx, `SELECT DISTINCT CAST(r.model AS BINARY) AS name
			FROM codex_relay_requests r`+modelWhere+` ORDER BY name`, modelArgs...)
		if err != nil {
			return err
		}
		defer models.Close()
		for models.Next() {
			var name string
			if err := models.Scan(&name); err != nil {
				return err
			}
			if name != "" {
				result.Models = append(result.Models, name)
			}
		}
		return models.Err()
	})
	return result, err
}

func (filter codexChannelFilter) judged(ctx context.Context, tx *sql.Tx, where string, args []any) (string, []any, error) {
	if filter.passedOnly || filter.excludeFailed {
		loadTargets := loadPassedDetectionTargets
		filterSQL := passedDetectionRequestSQL
		if filter.excludeFailed {
			loadTargets = loadFailedDetectionTargets
			filterSQL = failedDetectionRequestSQL
		}
		targets, err := loadTargets(ctx, tx, detectionTarget{
			StationID: *filter.stationID, GroupID: *filter.groupID, Model: filter.model,
		})
		if err != nil {
			return "", nil, err
		}
		if filter.passedOnly && len(targets) == 0 {
			return where + " AND FALSE", args, nil
		}
		data, err := encodeDetectionTargets(targets)
		if err != nil {
			return "", nil, err
		}
		where += " AND " + filterSQL
		args = append(args, data)
	}
	return where, args, nil
}

func (s *store) channelMetrics(ctx context.Context, tx *sql.Tx, filter codexChannelFilter, result *codexChannelStatsResult) error {
	where, args := filter.conditions(s.nodeID)
	newest := "ROW_NUMBER() OVER (PARTITION BY station_id, group_id ORDER BY started_at DESC, id DESC)"
	if filter.page != nil {
		// The directory has already resolved names. Only compute metrics for the selected pairs.
		newest = "0"
		where, args = result.pageScope(where, args)
	}
	// A channel keeps its IDs through renames. Take the names from its latest matching snapshot.
	rows, err := tx.QueryContext(ctx, `WITH matching_requests AS (
			SELECT r.id, r.started_at, `+codexRequestStatus+` AS status,
				`+codexChannelStationID+` AS station_id, `+codexRequestStationName+` AS station_name,
				`+codexRequestGroupID+` AS group_id, r.group_name,
				`+codexRequestDuration+` AS duration_us, `+codexRequestFirstByte+` AS first_byte_us,
				d.output_tokens, d.input_tokens, d.cached_tokens,
				COALESCE(u.input_status, CASE WHEN d.input_tokens IS NULL THEN 'missing' WHEN d.input_tokens < 0 THEN 'invalid' ELSE 'valid' END) AS input_status,
				COALESCE(u.cached_status, CASE WHEN d.cached_tokens IS NULL THEN 'missing' WHEN d.cached_tokens < 0 THEN 'invalid' ELSE 'valid' END) AS cached_status
			`+historyJoins+codexInterruptionJoin+` LEFT JOIN codex_relay_request_usage u ON u.request_id = r.id`+where+`
		), samples AS (
			SELECT matching_requests.*,
				`+newest+` AS newest,
				`+codexRequestMetricSamplesSQL+`
			FROM matching_requests
		)
		SELECT station_id, COALESCE(MAX(CASE WHEN newest = 1 THEN station_name END), ''),
			group_id, COALESCE(MAX(CASE WHEN newest = 1 THEN group_name END), ''),
			COUNT(*), SUM(status = 'success'), SUM(status = 'error'), SUM(status = 'disconnected'), SUM(status = 'interrupted'), SUM(status = 'running'),
			`+codexRequestMetricsSQL+`
		FROM samples
		GROUP BY station_id, group_id
		ORDER BY station_id = 0, station_id, group_id = 0, group_id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var item codexChannelView
		if err := rows.Scan(&item.StationID, &item.StationName, &item.GroupID, &item.GroupName,
			&item.Requests, &item.Success, &item.Failed, &item.Canceled, &item.Interrupted, &item.Running,
			&item.SuccessRate, &item.AvgDurationMS, &item.AvgFirstByteMS, &item.OutputTPS,
			&item.CacheRate, &item.CacheSamples); err != nil {
			return err
		}
		if filter.page == nil {
			result.Channels = append(result.Channels, item)
		} else {
			if i >= len(result.Channels) || item.GroupID != result.Channels[i].GroupID || item.StationID != result.Channels[i].StationID {
				return errHistoryChanged
			}
			selected := result.Channels[i]
			item.StationName, item.GroupName, item.Snapshot = selected.StationName, selected.GroupName, selected.Snapshot
			result.Channels[i] = item
			i++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if filter.page != nil && i != len(result.Channels) {
		return errHistoryChanged
	}
	return nil
}
