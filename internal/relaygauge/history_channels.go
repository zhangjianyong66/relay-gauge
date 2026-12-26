package relaygauge

import (
	"context"
	"database/sql"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

func (f *codexChannelFilter) setHistoryPage(q url.Values, page, size int, drill bool) error {
	token := q.Get("snapshot")
	boundary, err := historyBoundary(token)
	if err != nil {
		return err
	}
	if drill {
		if f.groupID == nil || f.stationID == nil || page != 1 || token == "" || q.Has("minutes") {
			return validationError("下钻需要渠道和历史快照。")
		}
		if !q.Has("page_size") {
			size = codexChannelPageSize
		}
	}
	if f.to.IsZero() {
		f.to = boundary
	}
	if token != "" && !boundary.Equal(f.to) {
		return errHistoryChanged
	}
	if !drill && (q.Has("minutes") || f.from.IsZero()) {
		minutes := 30
		if q.Has("minutes") {
			minutes, err = strconv.Atoi(q.Get("minutes"))
		}
		if err != nil || minutes != 15 && minutes != 30 && minutes != 60 || !f.from.IsZero() {
			return validationError("请选择有效的渠道时段。")
		}
		f.from = f.to.Add(-time.Duration(minutes) * time.Minute)
	}
	if !f.from.Before(f.to) {
		return validationError("开始时间必须早于结束时间。")
	}
	f.page = &HistoryPage{Page: page, PageSize: size, Snapshot: token, AsOf: boundary.Format(time.RFC3339Nano)}
	return nil
}

type channelOption struct {
	StationID   int64  `json:"station_id"`
	StationName string `json:"station_name"`
	GroupID     int64  `json:"group_id"`
	GroupName   string `json:"group_name"`
}

// The same aggregate is checked before every cursor read, without the cursor
// predicate. A late terminal, recovery or price correction invalidates even
// the first drill-down. Never send the matching request IDs to the client.
// Hash the original estimate and raw backfill together: extracting just the
// final amount is expensive and misses a new basis with an unchanged amount.
// Only disconnected rows need to consult the interruption table.
const channelRowSQL = `UNHEX(SHA2(CONCAT(HEX(r.id),':',HEX(r.model),':',r.started_at,':',r.status,':',
 IF(r.status='disconnected',EXISTS(SELECT 1 FROM codex_relay_interruptions i WHERE i.request_id=r.id),0),':',
 IFNULL(HEX(fees.currency),'-'),':',IFNULL(HEX(fees.estimate_amount),'-'),':',IFNULL(HEX(fees.estimate_reason),'-'),':',
 IFNULL(HEX(fees.price_version),'-'),':',IFNULL(ce.calculated_at,'-'),':',IFNULL(ce.basis,'')),256))`
const channelStampSQL = `IF(COUNT(*)=0,'',HEX(BIT_XOR(` + channelRowSQL + `)))`

func (f codexChannelFilter) stamp(node string, station, group int64, digest string) string {
	if !f.currentNode {
		node = ""
	}
	return historySnapshot(f.to, "channel", node, f.currentNode, f.inferStationFromGroup, f.passedOnly, f.excludeFailed, f.model, f.protocol, f.from, station, group, digest)
}

func (s *store) channelDirectory(ctx context.Context, tx *sql.Tx, f codexChannelFilter, result *codexChannelStatsResult) error {
	options := f
	options.stationID = nil
	options.groupID = nil
	where, args := options.conditions(s.nodeID)
	rows, err := tx.QueryContext(ctx, `WITH directory AS (
 SELECT `+codexChannelStationID+` AS station,`+codexRequestGroupID+` AS grp,`+codexRequestStationName+` AS name,r.group_name,
 ROW_NUMBER() OVER(PARTITION BY `+codexChannelStationID+`,`+codexRequestGroupID+` ORDER BY r.started_at DESC,r.id DESC) AS newest,
 `+channelRowSQL+` AS stamp
 `+historyJoins+historyCostsSQL+where+`)
 SELECT station,grp,COALESCE(MAX(IF(newest=1,name,NULL)),''),MAX(IF(newest=1,group_name,NULL)),HEX(BIT_XOR(stamp))
 FROM directory GROUP BY station,grp ORDER BY station=0,station,grp=0,grp`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var stamps []string
	var matched []channelOption
	for rows.Next() {
		var opt channelOption
		var digest string
		if err := rows.Scan(&opt.StationID, &opt.GroupID, &opt.StationName, &opt.GroupName, &digest); err != nil {
			return err
		}
		result.Options = append(result.Options, opt)
		if f.stationID != nil && *f.stationID != opt.StationID || f.groupID != nil && *f.groupID != opt.GroupID {
			continue
		}
		matched = append(matched, opt)
		stamps = append(stamps, f.stamp(s.nodeID, opt.StationID, opt.GroupID, digest))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	result.From = f.from.Format(time.RFC3339Nano)
	result.To = f.to.Format(time.RFC3339Nano)
	page := *f.page // keep the caller’s snapshot unchanged across retries
	result.HistoryPage = &page
	result.Total = int64(len(stamps))
	token := historySnapshot(f.to, "channels", f.stationID, f.groupID, f.currentNode, f.from, f.model, f.protocol, stamps)
	if f.page.Snapshot != "" && f.page.Snapshot != token {
		return errHistoryChanged
	}
	result.Snapshot = token
	start := min(len(stamps), (result.Page-1)*result.PageSize)
	end := min(len(stamps), start+result.PageSize)
	for i := start; i < end; i++ {
		opt := matched[i]
		result.Channels = append(result.Channels, codexChannelView{
			StationID: opt.StationID, StationName: opt.StationName,
			GroupID: opt.GroupID, GroupName: opt.GroupName, Snapshot: stamps[i],
		})
	}
	return nil
}

func (result *codexChannelStatsResult) pageScope(where string, args []any) (string, []any) {
	for _, item := range result.Channels {
		args = append(args, item.StationID, item.GroupID)
	}
	pairs := strings.TrimSuffix(strings.Repeat("(?,?),", len(result.Channels)), ",")
	return where + " AND (" + codexChannelStationID + "," + codexRequestGroupID + ") IN (" + pairs + ")", args
}

// Prices use at most 30 fractional digits. Sum those in DECIMAL, including
// genuine zeroes. Keep exceptional wider historical values as text instead
// of allowing MySQL to round or saturate them silently.
func (s *store) channelAmounts(ctx context.Context, tx *sql.Tx, f codexChannelFilter, result *codexChannelStatsResult) error {
	where, args := f.conditions(s.nodeID)
	where, args = result.pageScope(where, args)
	byID := map[[2]int64]*codexChannelView{}
	for i := range result.Channels {
		item := &result.Channels[i]
		item.Unestimated = item.Requests
		byID[[2]int64{item.StationID, item.GroupID}] = item
	}
	rows, err := tx.QueryContext(ctx, `WITH costs AS (SELECT `+codexChannelStationID+` AS station,`+codexRequestGroupID+` AS grp,BINARY fees.currency AS unit,`+historyAmountSQL+` AS amount `+historyJoins+historyCostsSQL+where+`
 AND fees.currency<>''),
 checked AS (SELECT *,REGEXP_LIKE(amount,'^[0-9]{1,16}([.][0-9]{1,30})?$') AS normal FROM costs WHERE amount IS NOT NULL)
 SELECT station,grp,unit,COUNT(*),SUM(IF(normal,CAST(amount AS DECIMAL(65,30)),0)),IF(normal,NULL,amount) AS special
 FROM checked GROUP BY station,grp,unit,special ORDER BY station,grp,unit`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id [2]int64
		var unit, total string
		var n int64
		var special *string
		if err := rows.Scan(&id[0], &id[1], &unit, &n, &total, &special); err != nil {
			return err
		}
		amount, ok := new(big.Rat).SetString(total)
		if special != nil {
			amount, ok = new(big.Rat).SetString(*special)
			if ok {
				amount.Mul(amount, big.NewRat(n, 1))
			}
		}
		if !ok || amount.Sign() < 0 {
			continue
		}
		item := byID[id]
		i := len(item.Estimates) - 1
		if i < 0 || item.Estimates[i].Currency != unit {
			item.Estimates = append(item.Estimates, codexPeriodEstimate{Currency: unit})
			i++
		} else {
			previous, _ := new(big.Rat).SetString(item.Estimates[i].Amount)
			amount.Add(amount, previous)
		}
		item.Estimates[i].Amount = formatRequestCost(amount)
		item.Estimates[i].Requests += n
		item.Unestimated -= n
	}
	return rows.Err()
}

type channelSummaryPage struct {
	Requests []requestSummary `json:"requests"`
	HasMore  bool             `json:"has_more"`
	Snapshot string           `json:"snapshot"`
}

func (s *store) channelSummaries(parent context.Context, f codexChannelFilter) (channelSummaryPage, error) {
	result := channelSummaryPage{}
	err := s.withCodexChannelRead(dbtraffic.Channels.Context(parent), func(ctx context.Context, tx *sql.Tx) error {
		f := f
		result = channelSummaryPage{}
		cursor := f.before
		f.before = codexChannelCursor{}
		where, args := f.conditions(s.nodeID)
		where, args, err := f.judged(ctx, tx, where, args)
		if err != nil {
			return err
		}
		var digest string
		if err := tx.QueryRowContext(ctx, "SELECT "+channelStampSQL+historyJoins+historyCostsSQL+where, args...).Scan(&digest); err != nil {
			return err
		}
		result.Snapshot = f.stamp(s.nodeID, *f.stationID, *f.groupID, digest)
		if result.Snapshot != f.page.Snapshot {
			return errHistoryChanged
		}
		if cursor.id != "" {
			where += " AND (r.started_at < ? OR (r.started_at = ? AND r.id < ?))"
			args = append(args, cursor.startedAt, cursor.startedAt, cursor.id)
		}
		size := f.page.PageSize
		result.Requests, err = queryRequestSummaries(ctx, tx, "SELECT r.id"+historyJoins+where+codexRequestOrder+" LIMIT ?", append(args, size+1)...)
		if len(result.Requests) > size {
			result.HasMore = true
			result.Requests = result.Requests[:size]
		}
		return err
	})
	return result, err
}
