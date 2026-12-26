package relaygauge

import (
	"context"
	"database/sql"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Old v2 summaries, groups with disconnected requests and the detail path
// need a live digest. Recheck only those groups, not the whole leaderboard.
func (result *groupRankings) fillRankingDigests(ctx context.Context, tx *sql.Tx, scope string, args []any) error {
	missing := make(map[int64]*groupRanking)
	for i := range result.Groups {
		g := &result.Groups[i]
		if !g.DirectoryOnly && g.Total > 0 && g.Snapshot == "" {
			missing[g.GroupID] = g
			args = append(args, g.GroupID)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	query := `SELECT r.group_id,COUNT(*),` + channelStampSQL + ` ` + groupRankingRequestBase + historyCostsSQL + scope +
		` AND r.group_id IN ` + rankingPlaceholders(len(missing)) + ` GROUP BY r.group_id`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, n int64
		var digest string
		if err := rows.Scan(&id, &n, &digest); err != nil {
			return err
		}
		g := missing[id]
		if g == nil || g.Total != n {
			return errRankingPending
		}
		g.Snapshot = digest
		delete(missing, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(missing) != 0 {
		return errRankingPending
	}
	return nil
}

func (result *groupRankings) paginate(ctx context.Context, tx *sql.Tx, filter rankingFilter, scope string, args []any) error {
	if err := result.fillRankingDigests(ctx, tx, scope, args); err != nil {
		return err
	}
	result.To = filter.to.Format(time.RFC3339Nano)
	for i := range result.Groups {
		g := &result.Groups[i]
		if !g.DirectoryOnly {
			g.To = result.To
			g.Snapshot = filter.stamp("", g.StationID, g.GroupID, g.Snapshot)
		}
	}
	page := *filter.page
	page.Total = int64(len(result.Groups))
	page.Snapshot = historySnapshot(filter.to, "rankings", filter.from, filter.model, filter.passedOnly, filter.excludeFailed, filter.selection, result.Groups)
	if filter.page.Snapshot != "" && filter.page.Snapshot != page.Snapshot {
		return errHistoryChanged
	}
	if filter.locate != 0 {
		for i, g := range result.Groups {
			if g.GroupID == filter.locate {
				page.Page = i/page.PageSize + 1
				break
			}
		}
	}
	result.HistoryPage = &page
	start := min((page.Page-1)*page.PageSize, len(result.Groups))
	result.Groups = result.Groups[start:min(len(result.Groups), start+page.PageSize)]
	return nil
}

// Targeted review and notification navigation must not depend on which page
// happens to be mounted in the browser. Group IDs are globally unique.
type rankingFilter struct {
	codexChannelFilter
	selection map[int64]bool
	locate    int64
}

func (filter *rankingFilter) selectGroups(q url.Values) error {
	if q.Has("group_ids") {
		filter.selection = map[int64]bool{}
		for raw := range strings.SplitSeq(q.Get("group_ids"), ",") {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id <= 0 {
				return validationError("请选择有效的分组。")
			}
			filter.selection[id] = true
		}
	}
	if q.Has("locate_group") {
		id, err := strconv.ParseInt(q.Get("locate_group"), 10, 64)
		if err != nil || id <= 0 {
			return validationError("请选择要定位的分组。")
		}
		filter.locate = id
	}
	return nil
}

// Non-relay groups and retained works were formerly appended by the client.
// They belong in the page count but must never become routing candidates.
func unrankedDirectory(ctx context.Context, tx *sql.Tx, model string) ([]groupRanking, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.id,s.name,g.id,g.name `+codexStationGroupSQL+`
 LEFT JOIN relay_connections c ON c.station_id=s.id LEFT JOIN relay_group_bindings b ON b.group_id=g.id
 WHERE COALESCE(b.unavailable,0)=0 AND ((g.active=1 AND c.id IS NULL) OR
 (g.active=0 AND b.group_id IS NOT NULL AND EXISTS (SELECT 1 FROM run_groups rg JOIN runs r ON r.id=rg.run_id
 WHERE rg.group_id=g.id AND r.station_id=s.id AND (?='' OR BINARY r.model=?))))`, model, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []groupRanking
	for rows.Next() {
		g := groupRanking{Source: "unknown", DirectoryOnly: true}
		if err := rows.Scan(&g.StationID, &g.StationName, &g.GroupID, &g.GroupName); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}
