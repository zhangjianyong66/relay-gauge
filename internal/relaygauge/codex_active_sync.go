package relaygauge

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

const activeSyncInterval = 500 * time.Millisecond

// Use pooled connections for monitoring. A timeout must never release the
// worker connection's per-request locks or delay reading an upstream stream.
type remoteActiveRequests struct {
	store    *store
	hub      *codexActiveRequestHub
	mu       sync.Mutex
	lastRead time.Time
}

func (r *remoteActiveRequests) poll() {
	defer r.store.group.Done()
	ticker := time.NewTicker(activeSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.store.ctx.Done():
			return
		case <-ticker.C:
			r.hub.mu.Lock()
			watching := false
			for _, sub := range r.hub.subscribers {
				if sub.all {
					watching = true
					break
				}
			}
			r.hub.mu.Unlock()
			if watching {
				r.refresh()
			}
		}
	}
}

// Coalesce initial snapshots, HTTP fallback reads and the SSE polling loop.
func (r *remoteActiveRequests) refresh() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.lastRead) < activeSyncInterval/2 {
		return
	}
	r.lastRead = time.Now()
	ctx, cancel := context.WithTimeout(r.store.ctx, 2*time.Second)
	defer cancel()
	items, err := r.store.remoteActiveSnapshot(ctx)
	if err != nil {
		items = nil
	}
	h := r.hub
	// Only refresh replaces this immutable map. Compare outside the local
	// observer lock so forwarding does not wait for a large remote diff.
	h.mu.Lock()
	previous, partial := h.remote, h.partial
	h.mu.Unlock()
	if err != nil && !partial && r.store.ctx.Err() == nil {
		slog.Warn("codex.active_snapshot_failed", "event", "codex.active_snapshot_failed", "error", err.Error())
	}
	var events []activeRequestEvent
	if partial != (err != nil) {
		events = append(events, activeRequestEvent{Name: "sync", Partial: err != nil})
	}
	for id := range previous {
		if _, ok := items[id]; !ok {
			events = append(events, activeRequestEvent{Name: "remove", ID: id})
		}
	}
	for id, item := range items {
		if old, ok := previous[id]; !ok || !reflect.DeepEqual(old, item) {
			events = append(events, activeRequestEvent{Name: "upsert", Request: &item})
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.partial = err != nil
	for _, event := range events {
		h.broadcastLocked(true, event)
	}
	h.remote = items
}

// Match lock owners instead of hostnames. Two processes may have the same
// hostname, and the local hub has fresher progress than the database.
func (s *store) remoteActiveSnapshot(ctx context.Context) (map[string]codexRelayRequestView, error) {
	ctx = dbtraffic.Progress.Context(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT r.id, d.protocol, d.node, r.model,
		reasoning.reasoning_effort,reasoning.request_id IS NOT NULL,
		`+codexRequestStationID+`,`+codexRequestStationName+`,`+codexRequestGroupID+`,r.group_name,
		COALESCE(e.mode,''),e.proxy_node_id,e.proxy_name,
		DATE_FORMAT(r.started_at,'%Y-%m-%dT%H:%i:%s.%fZ'),
		DATE_FORMAT(p.first_byte_at,'%Y-%m-%dT%H:%i:%s.%fZ'),
		TIMESTAMPDIFF(MICROSECOND,r.started_at,p.first_byte_at)/1000e0,
		COALESCE(p.received_bytes,0),DATE_FORMAT(p.last_output_at,'%Y-%m-%dT%H:%i:%s.%fZ'),
		p.request_id IS NULL, COALESCE(u.upstream_id,''),COALESCE(u.id_source,''),COALESCE(u.id_status,''),COALESCE(u.forwarding,''),COALESCE(u.http_status,0)
		FROM codex_relay_requests r`+codexRequestDetailsJoin+`
		LEFT JOIN codex_relay_request_stations s ON s.request_id=r.id
		LEFT JOIN codex_relay_request_reasoning reasoning ON reasoning.request_id=r.id
		LEFT JOIN codex_relay_request_egress e ON e.request_id=r.id
		LEFT JOIN codex_relay_request_upstreams u ON u.request_id=r.id
		LEFT JOIN codex_relay_active_progress p ON p.request_id=r.id AND p.updated_at>=UTC_TIMESTAMP(6)-INTERVAL 15 SECOND
		WHERE `+codexRunningOwnerSQL+` <> IS_USED_LOCK(?)`,
		codexRequestLockPrefix, instanceLockPrefix+s.instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make(map[string]codexRelayRequestView)
	for rows.Next() {
		item := codexRelayRequestView{Status: "running"}
		var u responses.UpstreamRequest
		if err := rows.Scan(&item.ID, &item.Protocol, &item.Node, &item.Model, &item.ReasoningEffort, &item.ReasoningEffortRecorded,
			&item.StationID, &item.StationName, &item.GroupID, &item.GroupName, &item.EgressMode, &item.ProxyNodeID, &item.ProxyName,
			&item.StartedAt, &item.FirstByteAt, &item.FirstByteMS, &item.ReceivedBytes, &item.LastOutputAt, &item.ProgressUnavailable,
			&u.ID, &u.Source, &u.IDStatus, &u.Forwarding, &u.HTTPStatus); err != nil {
			return nil, err
		}
		if u.Forwarding != "" {
			item.UpstreamRequest = &u
		}
		items[item.ID] = item
	}
	return items, rows.Err()
}

type activeProgress struct {
	first, last *string
	bytes       int64
}

func (s *store) publishActiveProgress(h *codexActiveRequestHub) {
	defer s.group.Done()
	ticker := time.NewTicker(activeSyncInterval)
	defer ticker.Stop()
	var previous map[string]activeProgress
	var heartbeat, sweep time.Time
	var failed bool
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			h.mu.Lock()
			current := make(map[string]activeProgress, len(h.requests))
			for id, v := range h.requests {
				current[id] = activeProgress{v.FirstByteAt, v.LastOutputAt, v.ReceivedBytes}
			}
			h.mu.Unlock()
			// Refresh even a stalled request so a failed publisher can be distinguished
			// from a healthy node still waiting for the first byte.
			renew := now.Sub(heartbeat) >= 5*time.Second
			ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
			err := s.flushActiveProgress(ctx, previous, current, renew)
			if err == nil {
				previous = current
				if renew {
					heartbeat = now
				}
				if now.Sub(sweep) >= time.Minute {
					sweep = now
					_, err = s.db.ExecContext(ctx, `DELETE FROM codex_relay_active_progress WHERE updated_at<UTC_TIMESTAMP(6)-INTERVAL 15 SECOND
						AND IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii), LEFT(SHA2(request_id, 256), 40)))=1 LIMIT 500`, codexRequestLockPrefix)
				}
			}
			cancel()
			if err != nil && !failed && s.ctx.Err() == nil {
				slog.Warn("codex.active_progress_sync_failed", "event", "codex.active_progress_sync_failed", "error", err.Error())
			}
			failed = err != nil
		}
	}
}

func progressTime(stamp *string) any {
	if stamp == nil {
		return nil
	}
	return strings.TrimSuffix(*stamp, "Z")
}

func (s *store) flushActiveProgress(ctx context.Context, previous, current map[string]activeProgress, renew bool) error {
	var values, removed []string
	var args, ids []any
	for id, p := range current {
		if old, ok := previous[id]; ok && !renew && reflect.DeepEqual(old, p) {
			continue
		}
		values = append(values, "(?,?,?,?,UTC_TIMESTAMP(6))")
		args = append(args, id, progressTime(p.first), p.bytes, progressTime(p.last))
	}
	for id := range previous {
		if _, ok := current[id]; !ok {
			removed = append(removed, "?")
			ids = append(ids, id)
		}
	}
	if len(removed) > 0 {
		if _, err := s.db.ExecContext(ctx, "DELETE FROM codex_relay_active_progress WHERE request_id IN ("+strings.Join(removed, ",")+")", ids...); err != nil {
			return err
		}
	}
	if len(values) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO codex_relay_active_progress (request_id,first_byte_at,received_bytes,last_output_at,updated_at) VALUES `+strings.Join(values, ",")+`
		ON DUPLICATE KEY UPDATE first_byte_at=VALUES(first_byte_at), received_bytes=VALUES(received_bytes),
			last_output_at=VALUES(last_output_at), updated_at=VALUES(updated_at)`, args...)
	return err
}
