package relaygauge

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"relaygauge/internal/responses"
)

const activeRequestEventBuffer = 64

type codexActiveRequestList struct {
	Partial  bool                    `json:"partial,omitempty"`
	AsOf     time.Time               `json:"as_of"`
	Requests []codexRelayRequestView `json:"requests"`
}

type activeRequestEvent struct {
	Name    string                 `json:"-"`
	Request *codexRelayRequestView `json:"request,omitempty"`
	ID      string                 `json:"id,omitempty"`
	Partial bool                   `json:"partial,omitempty"`
}

type activeRequestSubscription struct {
	Events <-chan activeRequestEvent
	Cancel func()
}

type activeSubscriber struct {
	events chan activeRequestEvent
	all    bool
}

type codexActiveRequestHub struct {
	node        string
	mu          sync.Mutex
	requests    map[string]codexRelayRequestView
	remote      map[string]codexRelayRequestView
	partial     bool
	subscribers map[uint64]activeSubscriber
	nextID      uint64
}

func newCodexActiveRequestHub(node string) *codexActiveRequestHub {
	return &codexActiveRequestHub{
		node: node, requests: make(map[string]codexRelayRequestView),
		subscribers: make(map[uint64]activeSubscriber),
	}
}

func (h *codexActiveRequestHub) update(record responses.RequestRecord) {
	if h == nil || record.ID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if record.Status != "running" || !record.FinishedAt.IsZero() {
		delete(h.requests, record.ID)
		h.broadcastLocked(false, activeRequestEvent{Name: "remove", ID: record.ID})
		return
	}
	view := codexActiveRequestView(record, h.node)
	h.requests[record.ID] = view
	h.broadcastLocked(false, activeRequestEvent{Name: "upsert", Request: &view})
}

func (h *codexActiveRequestHub) snapshot(now time.Time, all bool) codexActiveRequestList {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshotLocked(now, all)
}

func (h *codexActiveRequestHub) snapshotLocked(now time.Time, all bool) codexActiveRequestList {
	requests := make([]codexRelayRequestView, 0, len(h.requests))
	for _, request := range h.requests {
		requests = append(requests, request)
	}
	if all {
		for id, item := range h.remote {
			if _, local := h.requests[id]; !local {
				requests = append(requests, item)
			}
		}
	}
	sort.Slice(requests, func(i, j int) bool {
		if requests[i].StartedAt == requests[j].StartedAt {
			return requests[i].ID < requests[j].ID
		}
		return requests[i].StartedAt < requests[j].StartedAt
	})
	return codexActiveRequestList{Partial: all && h.partial, AsOf: now.UTC().Truncate(time.Microsecond), Requests: requests}
}

func (h *codexActiveRequestHub) subscribe(all bool) (codexActiveRequestList, activeRequestSubscription) {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	ch := make(chan activeRequestEvent, activeRequestEventBuffer)
	h.subscribers[id] = activeSubscriber{ch, all}
	snapshot := h.snapshotLocked(time.Now(), all)
	h.mu.Unlock()
	return snapshot, activeRequestSubscription{Events: ch, Cancel: func() { h.unsubscribe(id) }}
}

func (h *codexActiveRequestHub) unsubscribe(id uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub, ok := h.subscribers[id]; ok {
		delete(h.subscribers, id)
		close(sub.events)
	}
}

func (h *codexActiveRequestHub) broadcastLocked(remote bool, event activeRequestEvent) {
	for id, sub := range h.subscribers {
		if remote && !sub.all {
			continue
		}
		select {
		case sub.events <- event:
		default:
			// Reconnects start with a fresh snapshot, so a slow subscriber can
			// safely be closed instead of accumulating an unbounded queue.
			delete(h.subscribers, id)
			close(sub.events)
		}
	}
}

func codexActiveRequestView(record responses.RequestRecord, node string) codexRelayRequestView {
	startedAt := record.StartedAt.UTC().Format("2006-01-02T15:04:05.000000Z")
	view := codexRelayRequestView{
		ID: record.ID, Protocol: stringPointer(record.Protocol), Node: stringPointer(node), Model: record.Model,
		ReasoningEffort: cloneString(record.ReasoningEffort), ReasoningEffortRecorded: record.ReasoningCaptured,
		GroupID: record.GroupID, GroupName: record.GroupName, RoutePosition: intPointer(record.RoutePosition),
		RouteSwitched: boolPointer(record.RouteSwitched), RouteReason: stringPointerIfNonEmpty(record.RouteReason),
		EgressMode: record.EgressMode, StartedAt: startedAt,
		ReceivedBytes: record.ReceivedBytes, Status: "running",
	}
	if record.ProxyNodeID != "" {
		view.ProxyNodeID = stringPointer(record.ProxyNodeID)
	}
	if record.ProxyName != "" {
		view.ProxyName = stringPointer(record.ProxyName)
	}
	if record.StationID != 0 {
		view.StationID = int64Pointer(record.StationID)
	}
	if record.StationName != "" {
		view.StationName = stringPointer(record.StationName)
	}
	if !record.FirstByteAt.IsZero() {
		firstByteAt := record.FirstByteAt.UTC().Format("2006-01-02T15:04:05.000000Z")
		view.FirstByteAt = &firstByteAt
		firstByteMS := float64(record.FirstByteAt.Sub(record.StartedAt)) / float64(time.Millisecond)
		view.FirstByteMS = &firstByteMS
	}
	if !record.LastOutputAt.IsZero() {
		lastOutputAt := record.LastOutputAt.UTC().Format("2006-01-02T15:04:05.000000Z")
		view.LastOutputAt = &lastOutputAt
	}
	if record.UpstreamRequest.Forwarding != "" {
		upstream := record.UpstreamRequest
		view.UpstreamRequest = &upstream
	}
	return view
}

func stringPointer(value string) *string { return &value }

func int64Pointer(value int64) *int64 { return &value }

func intPointer(value int) *int {
	if value <= 0 {
		return nil
	}
	return &value
}

func boolPointer(value bool) *bool {
	return &value
}

func stringPointerIfNonEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func (h *benchmarkHandler) activeScope(w http.ResponseWriter, r *http.Request) (bool, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["scope"]) > 1 ||
		(query.Has("scope") && query.Get("scope") != "all" && query.Get("scope") != "current") {
		writeError(w, http.StatusBadRequest, "请求范围必须是 all 或 current。")
		return false, false
	}
	all := query.Get("scope") != "current"
	if all && h.remoteRequests != nil {
		h.remoteRequests.refresh()
	}
	return all, true
}

func (h *benchmarkHandler) getCodexActiveRequests(w http.ResponseWriter, r *http.Request) {
	all, ok := h.activeScope(w, r)
	if !ok {
		return
	}
	if h.activeRequests == nil {
		writeJSON(w, http.StatusOK, codexActiveRequestList{AsOf: time.Now().UTC(), Requests: []codexRelayRequestView{}})
		return
	}
	writeJSON(w, http.StatusOK, h.activeRequests.snapshot(time.Now(), all))
}

func (h *benchmarkHandler) streamCodexActiveRequests(w http.ResponseWriter, r *http.Request) {
	if h.activeRequests == nil {
		writeError(w, http.StatusServiceUnavailable, "正在请求列表暂不可用。")
		return
	}
	all, ok := h.activeScope(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "当前连接不支持事件推送。")
		return
	}
	snapshot, subscription := h.activeRequests.subscribe(all)
	defer subscription.Cancel()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	if err := writeActiveRequestEvent(w, flusher, "snapshot", snapshot); err != nil {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, open := <-subscription.Events:
			if !open {
				return
			}
			var data any
			if event.Name == "sync" {
				data = event
			} else if event.Name == "upsert" {
				data = event.Request
			} else {
				data = map[string]string{"id": event.ID}
			}
			if err := writeActiveRequestEvent(w, flusher, event.Name, data); err != nil {
				return
			}
		case <-heartbeat.C:
			if err := setActiveRequestWriteDeadline(w); err != nil {
				return
			}
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeActiveRequestEvent(w http.ResponseWriter, flusher http.Flusher, name string, data any) error {
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if err := setActiveRequestWriteDeadline(w); err != nil {
		return err
	}
	if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, encoded); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func setActiveRequestWriteDeadline(w http.ResponseWriter) error {
	err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(40 * time.Second))
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}
