package modelcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"time"
)

var errRankingPending = errors.New("ranking summary unavailable")

// A null station denotes legacy requests whose group determines ownership.
// Filtering active groups and pass judgments at read time keeps the facts independent of configuration.
type rankingKey struct {
	Group, Station int64
	HasStation     bool
	Model          string
}

type rankStats struct {
	Total, Success, Failed, Matched, Comparable                               int64
	Duration, Durations, First, Firsts, Output, Elapsed, Hits, Input, Samples int64
	Amount, Standard                                                          big.Rat
	Pricing                                                                   rankingPricing
}

type rankFact struct {
	Key   rankingKey
	Start time.Time
	Stats rankStats
}

type rankingHour map[string]*rankStats

func (h rankingHour) add(f *rankFact, sign int64) error {
	raw, err := json.Marshal(f.Key)
	if err != nil {
		return err
	}
	k := string(raw)
	if h[k] == nil {
		h[k] = new(rankStats)
	}
	a := h[k]
	a.merge(&f.Stats, sign)
	if a.Total < 0 {
		return errRankingPending
	}
	if a.Total == 0 {
		delete(h, k)
	}
	return nil
}

func (a *rankStats) merge(b *rankStats, sign int64) {
	a.Total += sign * b.Total
	a.Success += sign * b.Success
	a.Failed += sign * b.Failed
	a.Matched += sign * b.Matched
	a.Comparable += sign * b.Comparable
	a.Pricing.Count += sign * b.Pricing.Count
	a.Pricing.Input += sign * b.Pricing.Input
	a.Pricing.Hits += sign * b.Pricing.Hits
	a.Duration += sign * b.Duration
	a.Durations += sign * b.Durations
	a.First += sign * b.First
	a.Firsts += sign * b.Firsts
	a.Output += sign * b.Output
	a.Elapsed += sign * b.Elapsed
	a.Hits += sign * b.Hits
	a.Input += sign * b.Input
	a.Samples += sign * b.Samples
	add := (*big.Rat).Add
	if sign < 0 {
		add = (*big.Rat).Sub
	}
	add(&a.Amount, &a.Amount, &b.Amount)
	add(&a.Standard, &a.Standard, &b.Standard)
	add(&a.Pricing.FullInput, &a.Pricing.FullInput, &b.Pricing.FullInput)
	add(&a.Pricing.CachedInput, &a.Pricing.CachedInput, &b.Pricing.CachedInput)
	add(&a.Pricing.Output, &a.Pricing.Output, &b.Pricing.Output)
}

func (a *rankStats) apply(g *groupRanking) error {
	ratio := func(n, d int64, scale float64) *float64 {
		if d <= 0 {
			return nil
		}
		v := float64(n) * scale / float64(d)
		return &v
	}
	g.Total, g.Matched, g.Comparable = a.Total, a.Matched, a.Comparable
	g.SuccessRate = ratio(a.Success, a.Success+a.Failed, 1)
	g.AvgDurationMS = ratio(a.Duration, a.Durations, 0.001)
	g.AvgFirstByteMS = ratio(a.First, a.Firsts, 0.001)
	g.OutputTPS = ratio(a.Output, a.Elapsed, 1e6)
	g.CacheRate = ratio(a.Hits, a.Input, 1)
	g.CacheSamples = a.Samples
	g.ActualMultiplier = rankingRatio(&a.Amount, &a.Standard)
	if a.Pricing.Count < 0 || a.Pricing.Hits < 0 || a.Pricing.Input < a.Pricing.Hits {
		return errRankingPending
	}
	a.Pricing.apply(g)
	return nil
}

// Both the worker and read-side overlay derive contributions from the same snapshot.
const rankingChangesSQL = `SELECT /*+ NO_BNL(f,r,rs,d,u,bill,fees,cache) */ q.request_id, f.data, r.started_at, r.group_id, COALESCE(rs.station_id,d.station_id),COALESCE(r.model,''),
 COALESCE(r.status,''),` + codexRequestDuration + `,` + codexRequestFirstByte + `,
 d.input_tokens,d.output_tokens,d.cached_tokens,u.input_status,u.cached_status,
 bill.status,bill.reason,bill.amount,bill.currency,fees.standard_amount,fees.currency,
 COALESCE(fees.price_version,''), COALESCE(fees.input_price_per_million,''),COALESCE(fees.output_price_per_million,''),
 COALESCE(fees.long_context,0),COALESCE(fees.long_context_threshold,0),COALESCE(fees.long_context_input_multiplier,''),
 COALESCE(fees.long_context_output_multiplier,''),cache.basis
 FROM (`
const rankingChangesJoins = `) q
 LEFT JOIN group_ranking_facts f ON f.request_id=q.request_id
 LEFT JOIN codex_relay_requests r ON r.id=q.request_id
 LEFT JOIN codex_relay_request_stations rs ON rs.request_id=q.request_id
 LEFT JOIN codex_relay_request_details d ON d.request_id=q.request_id
 LEFT JOIN codex_relay_request_usage u ON u.request_id=q.request_id
 LEFT JOIN codex_relay_billing bill ON bill.request_id=q.request_id
 LEFT JOIN codex_relay_request_costs fees ON fees.request_id=q.request_id
 LEFT JOIN codex_cache_estimates cache ON cache.request_id=q.request_id`

type rankChange struct {
	id        string
	old, next *rankFact
}

type rankingSource struct {
	status, version                                                          string
	input, output, cached, duration, first                                   sql.NullInt64
	inputStatus, cacheStatus, bill, reason, amount, currency, standard, unit sql.NullString
	snap                                                                     codexRequestCostSnapshot
	basis                                                                    []byte
}

func (r *rankingSource) stats(a *rankStats, rate priceRate) {
	a.Total = 1
	if r.status == "success" {
		a.Success = 1
		if r.duration.Valid {
			a.Duration = r.duration.Int64
			a.Durations = 1
		}
		cacheValid := r.cacheStatus.String == "valid" || (!r.cacheStatus.Valid && r.cached.Valid && r.cached.Int64 >= 0)
		cacheMissing := r.cacheStatus.String == "missing" || (!r.cacheStatus.Valid && !r.cached.Valid)
		if r.input.Int64 > 0 && (!r.inputStatus.Valid || r.inputStatus.String == "valid") && (cacheValid || cacheMissing) {
			a.Input = r.input.Int64
			a.Samples = 1
			if cacheValid {
				a.Hits = r.cached.Int64
			}
		}
	} else if r.status == "error" {
		a.Failed = 1
	}
	if r.first.Valid {
		a.First = r.first.Int64
		a.Firsts = 1
	}
	if r.output.Valid && r.output.Int64 >= 0 && r.duration.Int64 > 0 {
		a.Output = r.output.Int64
		a.Elapsed = r.duration.Int64
	}

	if r.bill.String == "matched" && r.reason.String != "ownership_conflict" && r.reason.String != "amount_conflict" && r.reason.String != "settlement_anomaly" {
		a.Matched = 1
	}
	in, out := nullableInt64Pointer(r.input), nullableInt64Pointer(r.output)
	standard := &codexRequestMoney{Amount: nullableStringPointer(r.standard), Currency: nullableStringPointer(r.unit)}
	if ok, _ := codexRequestBillingComparison(r.bill.String, nullableStringPointer(r.amount), nullableStringPointer(r.currency), standard, in, out); ok {
		a.Comparable = 1
		amt, _ := requestBillingDecimal(&r.amount.String)
		base, _ := requestBillingDecimal(standard.Amount)
		a.Amount.Set(amt)
		a.Standard.Set(base)
	}
	if a.Success == 0 || r.unit.String != "USD" || r.inputStatus.Valid && r.inputStatus.String != "valid" || r.cacheStatus.Valid && r.cacheStatus.String != "valid" {
		return
	}
	r.snap.Currency, r.snap.CachedTokens = "USD", nullableInt64Pointer(r.cached)
	a.Pricing.record(r.snap, in, out, standard.Amount, r.basis, rate)
}

func rankingChanges(ctx context.Context, tx *sql.Tx, ids string, args ...any) ([]rankChange, error) {
	rows, err := tx.QueryContext(ctx, rankingChangesSQL+ids+rankingChangesJoins, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var changes []rankChange
	var sources []*rankingSource
	needPrices := false
	for rows.Next() {
		var c rankChange
		var raw []byte
		var start sql.NullTime
		var group, station sql.NullInt64
		f, r := new(rankFact), new(rankingSource)
		s := &r.snap
		if err := rows.Scan(&c.id, &raw, &start, &group, &station, &f.Key.Model, &r.status, &r.duration, &r.first,
			&r.input, &r.output, &r.cached, &r.inputStatus, &r.cacheStatus, &r.bill, &r.reason, &r.amount, &r.currency, &r.standard, &r.unit,
			&r.version, &s.InputPricePerMillion, &s.OutputPricePerMillion, &s.LongContext, &s.LongContextThreshold,
			&s.LongContextInputMultiplier, &s.LongContextOutputMultiplier, &r.basis); err != nil {
			return nil, err
		}
		if raw != nil {
			c.old = new(rankFact)
			if err := json.Unmarshal(raw, c.old); err != nil {
				return nil, err
			}
		}
		if start.Valid && group.Valid {
			f.Start, f.Key.Group = start.Time, group.Int64
			f.Key.Station, f.Key.HasStation = station.Int64, station.Valid
			c.next = f
			s.Model = f.Key.Model
			if r.input.Int64 > 0 && r.status == "success" {
				var b estimateBasis
				if json.Unmarshal(r.basis, &b) != nil || b.Version != 2 || b.CachedPrice == "" || (s.LongContext && b.LongCachedPrice == "") {
					needPrices = true
				}
			}
		}
		changes = append(changes, c)
		sources = append(sources, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var rates map[[2]string]priceRate
	if needPrices {
		rates, err = estimatePrices(ctx, tx)
		if err != nil {
			return nil, err
		}
	}
	for i, c := range changes {
		if c.next != nil {
			r := sources[i]
			r.stats(&c.next.Stats, rates[[2]string{priceModel(r.snap.Model), r.version}])
		}
	}
	return changes, nil
}
