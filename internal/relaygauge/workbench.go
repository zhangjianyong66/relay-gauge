package relaygauge

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"relaygauge/internal/openai"
)

func (h *benchmarkHandler) getWorkbench(w http.ResponseWriter, r *http.Request) {
	s := h.workspace
	if s == nil {
		writeError(w, 503, "工作台暂不可用。")
		return
	}
	path, q := r.URL.Path, r.URL.Query()
	result, err := s.workbenchRead(r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		switch path {
		case "/api/workbench/history":
			return workHistory(ctx, tx, q)
		case "/api/workbench/review":
			return workReview(ctx, tx, q.Get("id"))
		case "/api/workbench/filter":
			failed, err := loadLatestFailedGroupJudgments(ctx, tx)
			if err != nil {
				return nil, err
			}
			ids := []int64{}
			for target, hide := range failed {
				if hide {
					ids = append(ids, target.GroupID)
				}
			}
			slices.Sort(ids)
			return workFilter(ctx, tx, ids)
		case "/api/workbench/summary":
			ids := strings.Split(q.Get("groups"), ",")
			if len(ids) > 200 {
				return nil, validationError("每页最多 200 个分组。")
			}
			groups := make([]int64, 0, len(ids))
			for _, raw := range ids {
				id, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || id <= 0 {
					return nil, validationError("分组编号无效。")
				}
				groups = append(groups, id)
			}
			return workSummary(ctx, tx, groups, q.Get("model"))
		case "/api/workbench/config":
			var version int64
			if err := tx.QueryRowContext(ctx, "SELECT config FROM workbench_versions WHERE id=1").Scan(&version); err != nil {
				return nil, err
			}
			state := benchmarkState{Stations: []stationView{}}
			if err := s.loadWorkbenchConfig(ctx, tx, &state); err != nil {
				return nil, err
			}
			return map[string]any{"stations": state.Stations, "prompt": fixedPrompt, "config": version}, nil
		}
		return nil, sql.ErrNoRows
	})
	if errors.Is(err, errWorkHistoryChanged) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err == sql.ErrNoRows && (path == "/api/workbench/history" || path == "/api/workbench/review") {
		writeError(w, 404, "作品不存在。")
		return
	}
	writeStoreResult(w, 200, result, err)
}

// runs.created_at is RFC3339 text. Compare UTC seconds, right-padded fractions
// and ID, including legacy records with a different offset or precision.
const workTimeSQL = `CONCAT(COALESCE(DATE_FORMAT(CONVERT_TZ(LEFT(r.created_at,19),RIGHT(REPLACE(r.created_at,'Z','+00:00'),6),'+00:00'),'%Y-%m-%d %H:%i:%s'),'0000-00-00 00:00:00'),'.',
 RPAD(IF(SUBSTRING(r.created_at,20,1)='.',SUBSTRING(r.created_at,21,CHAR_LENGTH(REPLACE(r.created_at,'Z','+00:00'))-26),''),9,'0'))`
const workScopeSQL = ` FROM runs r JOIN run_groups rg ON rg.run_id=r.id
 JOIN station_groups g ON g.id=rg.group_id AND g.station_id=r.station_id
 LEFT JOIN run_detection d ON d.run_id=r.id `
const visibleWorkSQL = `(g.active=1 OR EXISTS(SELECT 1 FROM relay_group_bindings b WHERE b.group_id=g.id))`

// Reduce to the last success and last manual judgment per model in MySQL.
// A group only needs a single thumbnail, even if many models have evidence.
func workSummary(ctx context.Context, tx *sql.Tx, groups []int64, model string) (any, error) {
	data, _ := json.Marshal(groups)
	rows, err := tx.QueryContext(ctx, `WITH ranked AS (
 SELECT r.id,r.station_id,rg.group_id,r.model,r.created_at,r.status,d.judgment,d.timed_out,
 ROW_NUMBER() OVER (PARTITION BY g.id,BINARY r.model,r.status ORDER BY `+workTimeSQL+` DESC,r.id DESC) AS latest,
 ROW_NUMBER() OVER (PARTITION BY g.id,BINARY r.model,r.status ORDER BY d.judgment IS NULL,`+workTimeSQL+` DESC,r.id DESC) AS judged
 `+workScopeSQL+`WHERE r.status IN ('success','error') AND `+visibleWorkSQL+` AND g.id IN (SELECT id FROM JSON_TABLE(?,'$[*]' COLUMNS(id BIGINT PATH '$')) ids))
 SELECT w.id,w.station_id,w.group_id,w.model,w.created_at,w.status,w.judgment,COALESCE(w.timed_out,0),r.station_name,rg.group_name,rg.multiplier
 FROM ranked w JOIN runs r ON r.id=w.id JOIN run_groups rg ON rg.run_id=w.id
 WHERE w.latest=1 OR (w.status='success' AND w.judgment IS NOT NULL AND w.judged=1)
 ORDER BY `+workTimeSQL+` DESC,r.id DESC`, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var evidence, combined []runView
	seen := map[int64]bool{}
	fallback := map[int64]runView{}
	works := []runView{}
	for rows.Next() {
		var w runView
		var timeout bool
		if err := rows.Scan(&w.ID, &w.StationID, &w.GroupID, &w.Model, &w.CreatedAt, &w.Status, &w.Judgment, &timeout, &w.StationName, &w.GroupName, &w.Multiplier); err != nil {
			return nil, err
		}
		id := *w.GroupID
		if w.Status == "success" {
			evidence = append(evidence, w)
			group := w
			group.Model = ""
			combined = append(combined, group)
		}
		if seen[id] || model != "" && model != w.Model {
			continue
		}
		if w.Status == "success" {
			works = append(works, w)
			seen[id] = true
		} else if _, ok := fallback[id]; !ok && w.Status == "error" {
			if timeout {
				w.Status = "timeout"
			}
			fallback[id] = w
		}
	}
	for _, id := range groups {
		if w, ok := fallback[id]; ok && !seen[id] {
			works = append(works, w)
			seen[id] = true
		}
	}
	return map[string]any{"runs": works, "detection_conclusions": detectionConclusions(evidence), "groups": detectionConclusions(combined)}, rows.Err()
}

var errWorkHistoryChanged = errors.New("作品历史已变化，请重新加载。")

type historyCursor struct {
	Config, Works, Reviews int64
	Group, ID, Ceiling     int64
	Created                string
}

const cardColumns = `r.id,r.station_id,rg.group_id,r.station_name,rg.group_name,rg.multiplier,r.model,r.created_at,
 CASE WHEN j.phase='queued' THEN 'queued' WHEN d.timed_out=1 AND r.status='error' THEN 'timeout' ELSE r.status END,
 LEFT(r.error,512),d.judgment,m.started_at_ms,m.last_output_at_ms,m.first_text_ms,m.duration_ms,COALESCE(m.character_count,0),m.output_tokens`
const cardJoins = ` LEFT JOIN generation_jobs j ON j.run_id=r.id LEFT JOIN run_generation_metrics m ON m.run_id=r.id `

func scanWorkCard(rows *sql.Rows, extra ...any) (runView, error) {
	var w runView
	var start sql.NullInt64
	var metrics openai.Metrics
	dest := []any{&w.ID, &w.StationID, &w.GroupID, &w.StationName, &w.GroupName, &w.Multiplier, &w.Model, &w.CreatedAt, &w.Status, &w.Error, &w.Judgment, &start, &metrics.LastOutputAtMS, &metrics.FirstTextMS, &metrics.DurationMS, &metrics.Characters, &metrics.OutputTokens}
	if err := rows.Scan(append(dest, extra...)...); err != nil {
		return w, err
	}
	if start.Valid {
		metrics.StartedAtMS = start.Int64
		w.Metrics = &metrics
	}
	if w.Status == "error" && w.Error != nil && openai.IsLegacyTimeoutMessage(*w.Error) {
		w.Status = "timeout"
	}
	return w, nil
}

func workHistory(ctx context.Context, tx *sql.Tx, q url.Values) (any, error) {
	group, err := strconv.ParseInt(q.Get("group_id"), 10, 64)
	if err != nil || group <= 0 {
		return nil, validationError("分组编号无效。")
	}
	c := historyCursor{Group: group}
	if err := tx.QueryRowContext(ctx, `SELECT config,works,reviews FROM workbench_versions WHERE id=1`).Scan(&c.Config, &c.Works, &c.Reviews); err != nil {
		return nil, err
	}
	bound := ""
	args := []any{group}
	if q.Has("cursor") {
		current := c
		c = historyCursor{}
		data, err := base64.RawURLEncoding.DecodeString(q.Get("cursor"))
		if err != nil || q.Has("anchor") || json.Unmarshal(data, &c) != nil || c.Group != group || c.ID <= 0 || c.Ceiling < c.ID || len(c.Created) != 29 {
			return nil, validationError("作品游标无效。")
		}
		if c.Config != current.Config || c.Works != current.Works || c.Reviews != current.Reviews {
			return nil, errWorkHistoryChanged
		}
		bound = ` AND (` + workTimeSQL + `,r.id)<(?,?)`
		args = append(args, c.Created, c.ID)
	} else {
		// The scheduler serializes ID allocation and commit; newer submissions
		// cannot move into a continuation even if a node clock lags behind.
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM runs`).Scan(&c.Ceiling); err != nil {
			return nil, err
		}
		if q.Has("anchor") {
			anchor, err := strconv.ParseInt(q.Get("anchor"), 10, 64)
			if err != nil || anchor <= 0 {
				return nil, validationError("作品编号无效。")
			}
			bound = ` AND (` + workTimeSQL + `,r.id)<=(SELECT ` + workTimeSQL + `,r.id` + workScopeSQL + `WHERE r.id=? AND g.id=?)`
			args = append(args, anchor, group)
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+cardColumns+`,`+workTimeSQL+workScopeSQL+cardJoins+`WHERE g.id=? AND `+visibleWorkSQL+bound+` AND r.id<=? ORDER BY `+workTimeSQL+` DESC,r.id DESC LIMIT 5`, append(args, c.Ceiling)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	works := []runView{}
	cursor := ""
	for rows.Next() {
		if len(works) == 4 {
			data, _ := json.Marshal(c)
			cursor = base64.RawURLEncoding.EncodeToString(data)
			break
		}
		w, err := scanWorkCard(rows, &c.Created)
		if err != nil {
			return nil, err
		}
		works = append(works, w)
		c.ID = w.ID
	}
	if q.Has("anchor") && len(works) == 0 && rows.Err() == nil {
		return nil, sql.ErrNoRows
	}
	return map[string]any{"runs": works, "cursor": cursor}, rows.Err()
}

func workReview(ctx context.Context, tx *sql.Tx, raw string) (any, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return nil, validationError("作品编号无效。")
	}
	rows, err := tx.QueryContext(ctx, `WITH ordered AS (
 SELECT r.id,d.judgment,ROW_NUMBER() OVER (ORDER BY `+workTimeSQL+` DESC,r.id DESC) AS pos
 `+workScopeSQL+` JOIN run_groups origin ON origin.group_id=g.id AND origin.run_id=?
 WHERE r.status='success' AND `+visibleWorkSQL+`),
 targets AS (SELECT o.id, CAST(o.pos AS SIGNED)-CAST(ref.pos AS SIGNED) AS delta FROM ordered o JOIN ordered ref ON ref.id=?
 WHERE o.pos BETWEEN ref.pos-1 AND ref.pos+1 OR o.pos=(SELECT MIN(pos) FROM ordered WHERE pos>ref.pos AND judgment IS NULL))
 SELECT r.id,r.station_id,rg.group_id,r.station_name,rg.group_name,rg.multiplier,r.model,r.created_at,r.status,d.judgment,t.delta
 `+workScopeSQL+` JOIN targets t ON t.id=r.id`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]runView{}
	for rows.Next() {
		var w runView
		var delta int64
		if err := rows.Scan(&w.ID, &w.StationID, &w.GroupID, &w.StationName, &w.GroupName, &w.Multiplier, &w.Model, &w.CreatedAt, &w.Status, &w.Judgment, &delta); err != nil {
			return nil, err
		}
		switch delta {
		case -1:
			result["previous"] = w
		case 0:
			result["current"] = w
		case 1:
			result["next"] = w
		}
		if delta > 0 && w.Judgment == nil {
			result["pending"] = w
		}
	}
	if len(result) == 0 && rows.Err() == nil {
		return nil, sql.ErrNoRows
	}
	return result, rows.Err()
}

// Membership and selector options must not depend on thumbnails from another page.
func workFilter(ctx context.Context, tx *sql.Tx, failed []int64) (any, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT r.model COLLATE utf8mb4_bin `+workScopeSQL+`WHERE `+visibleWorkSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	models := []string{}
	for rows.Next() {
		var model string
		if err := rows.Scan(&model); err != nil {
			return nil, err
		}
		models = append(models, model)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	archived, err := tx.QueryContext(ctx, `SELECT g.station_id,g.id,s.name,g.name FROM station_groups g JOIN stations s ON s.id=g.station_id
 JOIN relay_group_bindings b ON b.group_id=g.id WHERE g.active=0 AND EXISTS(SELECT 1 FROM run_groups rg WHERE rg.group_id=g.id)`)
	if err != nil {
		return nil, err
	}
	defer archived.Close()
	groups := []map[string]any{}
	for archived.Next() {
		var station, group int64
		var name, label string
		if err := archived.Scan(&station, &group, &name, &label); err != nil {
			return nil, err
		}
		groups = append(groups, map[string]any{"station_id": station, "group_id": group, "station_name": name, "group_name": label})
	}
	return map[string]any{"failed": failed, "models": models, "archived": groups}, archived.Err()
}
