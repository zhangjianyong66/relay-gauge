package relaygauge

import (
	"testing"
	"time"
)

func TestOfficialPriceDecisions(t *testing.T) {
	p := modelPrice{Model: "gpt-6.3-astra"}
	old := priceRate{Input: "8", Output: "40"}
	fresh := priceRate{Input: "10", Output: "40"}
	if got := p.observe(&old, "first"); len(got) != 1 || p.Status != "active" || *p.Active != old {
		t.Fatal(p)
	}
	version := p.Version
	p.observe(&fresh, "next")
	id := p.CandidateID
	if len(p.observe(&fresh, "again")) != 0 || p.CandidateID != id || p.Version != version || *p.Active != old {
		t.Fatal(p)
	}
	if _, e := p.decide(id, false, "reject"); e != nil {
		t.Fatal(e)
	}
	if len(p.observe(&fresh, "again")) != 0 || p.Status != "rejected" {
		t.Fatal(p)
	}
	other := priceRate{Input: "12", Output: "40"}
	p.observe(&other, "new")
	id = p.CandidateID
	p.observe(nil, "absent")
	if _, e := p.decide(id, true, "late"); e == nil || *p.Active != old {
		t.Fatal(p)
	}
	p.observe(&other, "returned")
	if _, e := p.decide(p.CandidateID, true, "confirmed"); e != nil || *p.Active != other || p.ObservedAt != "returned" || p.EnabledAt != "confirmed" {
		t.Fatal(p, e)
	}
	if seedPrices()["gpt-5.6-luna"].LongOutput != "1.8" {
		t.Fatal("inexact seed")
	}
}
func TestOfficialPriceScheduling(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)
	for attempt, delay := range []time.Duration{12 * time.Hour, 10 * time.Minute, time.Hour, 6 * time.Hour, 12 * time.Hour} {
		if got := nextPriceCheck(now, attempt); got.Sub(now) != delay {
			t.Fatal(attempt, got)
		}
	}
}
