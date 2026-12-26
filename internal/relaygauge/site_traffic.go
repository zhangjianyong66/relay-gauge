package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"relaygauge/internal/openai"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
	"relaygauge/internal/routeprobe"
)

type trafficKey struct {
	station, version int64
	model, protocol  string
	stream           bool
}
type trafficWindow struct {
	times           [8]time.Time
	durations       [8]time.Duration
	last, triggered time.Time
}

func (w *trafficWindow) add(now time.Time, d time.Duration) bool {
	w.last = now
	copy(w.times[:], w.times[1:])
	copy(w.durations[:], w.durations[1:])
	w.times[7] = now
	w.durations[7] = d
	if now.Sub(w.times[0]) > 10*time.Minute || now.Sub(w.triggered) < 10*time.Minute {
		return false
	}
	a, _ := routeprobe.GroupScore(w.durations[:5])
	b, _ := routeprobe.GroupScore(w.durations[5:])
	if b-a < 500*time.Millisecond || b*2 < a*3 {
		return false
	}
	w.triggered = now
	return true
}

// Redacting transports deliberately hide the underlying error. Once a tunnel
// exists, an error must be checked by a fresh comparison, not charged as a dial.
type routeTrip struct {
	rt        http.RoundTripper
	connected atomic.Bool
	err       error
	status    int
}

func (t *routeTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { t.connected.Store(true) }}
	res, err := t.rt.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
	if res != nil {
		t.status = res.StatusCode
	}
	t.err = err
	if err != nil && (t.connected.Load() || r.Context().Err() != nil) {
		t.err = context.DeadlineExceeded
	}
	return res, err
}
func (s *store) requestObserver(station int64, snap egressSnapshot, trip *routeTrip) func(responses.RequestRecord, bool) {
	return func(record responses.RequestRecord, stream bool) {
		key := trafficKey{station, snap.version, record.Model, record.Protocol, stream}
		s.observeTrip(key, snap, trip, record.Status == "success", record.FirstByteAt.Sub(record.StartedAt))
	}
}
func (s *store) observeTrip(key trafficKey, snap egressSnapshot, t *routeTrip, success bool, d time.Duration) {
	if s.ctx.Err() != nil {
		return
	}
	now := time.Now()
	early := false
	if success && d > 0 {
		p := &s.probes
		p.mu.Lock()
		w := p.traffic[key]
		if w == nil {
			w = &trafficWindow{}
			p.traffic[key] = w
		}
		early = w.add(now, d)
		p.mu.Unlock()
	}
	fault := false
	if !success {
		switch {
		case t.err != nil:
			if errors.Is(t.err, relaytransport.ErrAddress) || errors.Is(t.err, context.Canceled) {
				return
			}
			fault = sampleFailure(t.err).fault
			early = !fault
		case t.status >= 500 || t.status >= 200 && t.status < 300:
			early = true
		default:
			return
		}
	}
	id := snap.id
	if id == "" {
		id = routeprobe.Direct
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, key.station, true)
		if err != nil {
			return err
		}
		if e.Version != key.version || e.Mode != "auto" {
			return nil
		}
		r := e.Routes[id]
		if r == nil || r.Until != 0 {
			return nil
		}
		if !early && success && len(r.Failures) == 0 {
			return nil
		}
		if success || fault {
			e.Observe(id, success, now)
		}
		if early {
			e.Next = 0
		}
		return s.writeEgress(ctx, tx, e)
	})
	if err != nil {
		slog.Warn("egress.observe_failed", "station", key.station)
	}
	if early || fault {
		s.probes.invalidate(false)
	}
}

func (t *catalogTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.routeTrip.RoundTrip(req)
	if err != nil {
		t.finish(false)
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		t.finish(false)
		return res, nil
	}
	res.Body = &catalogBody{ReadCloser: res.Body, t: t}
	return res, nil
}

type catalogTrip struct {
	routeTrip
	station int64
	snap    egressSnapshot
	s       *store
}

func (t *catalogTrip) finish(ok bool) {
	t.s.observeTrip(trafficKey{station: t.station, version: t.snap.version}, t.snap, &t.routeTrip, ok, 0)
}

type catalogBody struct {
	io.ReadCloser
	t   *catalogTrip
	buf []byte
}

func (b *catalogBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if len(b.buf)+n <= openai.MaxResponseBytes {
		b.buf = append(b.buf, p[:n]...)
	}
	if err != nil {
		_, parseErr := openai.ParseModels(b.buf)
		b.t.finish(err == io.EOF && parseErr == nil)
	}
	return n, err
}
