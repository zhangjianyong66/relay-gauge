package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

func (h *benchmarkHandler) priceAction(w http.ResponseWriter, path string, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, 503, "价目表不可用")
		return
	}
	action := strings.TrimPrefix(path, "/api/official-prices/")
	if action == "sync" || action == "proxy" {
		var binding *string
		sync := action == "sync"
		if action == "proxy" {
			if len(data) != 2 || json.Unmarshal(data["proxy_node_id"], &binding) != nil || binding == nil || string(data["sync"]) == "null" || json.Unmarshal(data["sync"], &sync) != nil {
				writeError(w, 400, "请指定代理节点和是否立即核查")
				return
			}
		}
		err := h.workspace.configurePrices(binding, sync)
		writeStoreResult(w, 200, map[string]bool{"ok": true}, err)
		return
	}
	var model, id string
	if len(data) != 2 || json.Unmarshal(data["model"], &model) != nil || json.Unmarshal(data["candidate_id"], &id) != nil {
		writeError(w, 400, "需要模型和候选价格版本")
		return
	}
	err := h.workspace.changePrice(action, model, id)
	writeStoreResult(w, 200, map[string]bool{"ok": true}, err)
}
func (h *benchmarkHandler) getPrices(w http.ResponseWriter, r *http.Request) {
	if h.workspace == nil {
		writeError(w, 503, "价目表不可用")
		return
	}
	var result map[string]any
	err := h.workspace.withCodexChannelRead(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
		result = map[string]any{"source": priceSource}
		if strings.HasSuffix(r.URL.Path, "/history") {
			model := r.URL.Query().Get("model")
			rows, err := tx.QueryContext(ctx, `SELECT h.data,(SELECT COUNT(*) FROM official_price_backfills b WHERE b.model=h.model AND b.version=JSON_UNQUOTE(JSON_EXTRACT(h.data,'$.version'))) FROM official_model_price_history h WHERE h.model=? ORDER BY h.id DESC`, model)
			if err != nil {
				return err
			}
			defer rows.Close()
			changes := []priceChange{}
			for rows.Next() {
				var c priceChange
				var data []byte
				var count int
				if err = rows.Scan(&data, &count); err != nil {
					return err
				}
				if err = json.Unmarshal(data, &c); err != nil {
					return err
				}
				if c.Event != "pending" {
					c.Backfilled = count
				}
				changes = append(changes, c)
			}
			result["history"] = changes
			return rows.Err()
		}
		proxy, err := h.workspace.priceProxy(ctx, tx)
		if err != nil {
			return err
		}
		result["proxy"] = proxy
		var last, next sql.NullTime
		var running, fill bool
		var message sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT last_success,next_at,COALESCE(lease_until>UTC_TIMESTAMP(6),0),fill,message FROM official_price_sync_runs WHERE id=1`).Scan(&last, &next, &running, &fill, &message)
		if err != nil {
			return err
		}
		if last.Valid {
			result["last_success"] = priceTime(last.Time)
		}
		result["running"], result["next_at"], result["error"], result["backfilling"] = running, priceTime(next.Time), message.String, fill
		prices, err := readPrices(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT model,COUNT(*),0 FROM official_price_backfills GROUP BY model UNION ALL
 SELECT r.model,0,COUNT(*) FROM codex_relay_requests r LEFT JOIN codex_relay_request_costs fees ON fees.request_id=r.id WHERE r.finished_at IS NOT NULL AND r.model<>'' AND `+missingOfficialPriceSQL+` GROUP BY r.model`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var model string
			var n, m int
			if err = rows.Scan(&model, &n, &m); err != nil {
				return err
			}
			model = priceModel(model)
			if prices[model] == nil {
				prices[model] = &modelPrice{Model: model, Status: "missing"}
			}
			prices[model].Backfilled += n
			prices[model].Missing += m
		}
		list := make([]*modelPrice, 0, len(prices))
		for _, p := range prices {
			list = append(list, p)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Model < list[j].Model })
		result["prices"] = list
		return rows.Err()
	})
	writeStoreResult(w, 200, result, err)
}
