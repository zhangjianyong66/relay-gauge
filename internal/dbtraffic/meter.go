package dbtraffic

import (
	"context"
	"crypto/rand"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

type Counts struct {
	SQL, Failed, Affected, BatchRows           int64
	Connect, Prepare, Close, Quit, Ping, Turns int64
	Sent, Received                             int64
}

type Label struct {
	Pool, Business, Kind string
}

type Row struct {
	Label
	Counts
}

type Sample struct {
	Total Counts
	Rows  []Row
}

type Meter struct {
	mu   sync.Mutex
	rows map[Label]Counts
}

func (counts *Counts) add(delta Counts) {
	counts.SQL += delta.SQL
	counts.Failed += delta.Failed
	counts.Affected += delta.Affected
	counts.BatchRows += delta.BatchRows
	counts.Connect += delta.Connect
	counts.Prepare += delta.Prepare
	counts.Close += delta.Close
	counts.Quit += delta.Quit
	counts.Ping += delta.Ping
	counts.Turns += delta.Turns
	counts.Sent += delta.Sent
	counts.Received += delta.Received
}

func (meter *Meter) record(label Label, delta Counts) {
	meter.mu.Lock()
	defer meter.mu.Unlock()
	if meter.rows == nil {
		meter.rows = make(map[Label]Counts)
	}
	counts := meter.rows[label]
	counts.add(delta)
	meter.rows[label] = counts
}

func (meter *Meter) Drain() Sample {
	meter.mu.Lock()
	rows := meter.rows
	meter.rows = nil
	meter.mu.Unlock()
	var sample Sample
	for label, counts := range rows {
		sample.Total.add(counts)
		sample.Rows = append(sample.Rows, Row{label, counts})
	}
	sort.Slice(sample.Rows, func(left, right int) bool {
		return sample.Rows[left].SQL > sample.Rows[right].SQL
	})
	return sample
}

func share(part, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total)
}

func (meter *Meter) StartReporting() func() {
	node := rand.Text()[:12]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for final := false; !final; {
			select {
			case <-ctx.Done():
				final = true
			case <-ticker.C:
			}
			sample := meter.Drain()
			end := time.Now()
			seconds := max(end.Sub(started), time.Nanosecond).Seconds()
			total := sample.Total
			slog.Info("database.traffic", "event", "database.traffic", "node", node, "seconds", seconds,
				"measured", total, "sql_per_second", float64(total.SQL)/seconds, "bytes", total.Sent+total.Received)
			for _, row := range sample.Rows {
				slog.Info("database.contribution", "event", "database.contribution", "node", node,
					"pool", row.Pool, "business", row.Business, "kind", row.Kind, "measured", row.Counts,
					"sql_per_second", float64(row.SQL)/seconds, "sql_share", share(row.SQL, total.SQL),
					"bytes", row.Sent+row.Received, "byte_share", share(row.Sent+row.Received, total.Sent+total.Received))
			}
			started = end
		}
	}()
	return func() { cancel(); <-done }
}

var categories = []struct{ match, name string }{
	{"codex_relay_active", "progress"}, {"_lock(", "lease"}, {"group_ranking_", "ranking"},
	{"codex_relay_billing", "billing"}, {"codex_relay_request_cost", "cost"},
	{"codex_relay_request", "requests"}, {"codex_", "routing"}, {"official_", "prices"},
	{"auto_pelican", "auto"}, {"model_fingerprint", "fingerprint"}, {"generation_", "generation"},
	{"runs", "generation"}, {"run_", "generation"}, {"proxy_", "proxy"}, {"workspace_", "workspace"},
	{"relay_", "stations"}, {"station", "stations"},
}

type businessKey struct{}

type business string

const (
	Ranking             business = "ranking"
	PoolFallback        business = "pool_fallback"
	SummaryFallback     business = "summary_fallback"
	PoolSummaryFallback business = "pool_summary_fallback"
	ReadRetry           business = "read_retry"
	Overview            business = "overview"
	Channels            business = "channels"
	History             business = "history"
	Progress            business = "progress"
)

func (name business) Context(ctx context.Context) context.Context {
	switch ctx.Value(businessKey{}) {
	case PoolFallback:
		if name == SummaryFallback {
			name = PoolSummaryFallback
		} else {
			return ctx
		}
	case SummaryFallback, PoolSummaryFallback:
		return ctx
	case ReadRetry:
		if name != SummaryFallback {
			return ctx
		}
	}
	return context.WithValue(ctx, businessKey{}, name)
}

func classify(ctx context.Context, query string) Label {
	query = strings.ToLower(strings.TrimSpace(query))
	verb, _, _ := strings.Cut(query, " ")
	if index := strings.IndexAny(verb, "\r\n\t"); index >= 0 {
		verb = verb[:index]
	}
	label := Label{Business: "unattributed", Kind: "other"}
	switch verb {
	case "set", "use":
		return Label{Business: "session", Kind: "control"}
	case "begin", "start", "commit", "rollback":
		return Label{Business: "transaction", Kind: "control"}
	case "select", "show", "with", "explain":
		label.Kind = "read"
	case "update", "delete", "insert", "replace", "alter", "create", "drop":
		label.Kind = "write"
	case "do":
		label.Kind = "control"
	}
	if name, ok := ctx.Value(businessKey{}).(business); ok {
		label.Business = string(name)
		return label
	}
	for _, category := range categories {
		if strings.Contains(query, category.match) {
			label.Business = category.name
			break
		}
	}
	return label
}
