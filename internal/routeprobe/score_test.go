package routeprobe_test

import (
	"testing"
	"time"

	"relaygauge/internal/routeprobe"
)

func TestGroupScoreUsesSpecSampleRules(t *testing.T) {
	for _, test := range []struct {
		name    string
		samples []time.Duration
		want    time.Duration
	}{
		{"three uses median", []time.Duration{900 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond}, 300 * time.Millisecond},
		{"two uses mean", []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}, 200 * time.Millisecond},
		{"one uses value", []time.Duration{125 * time.Millisecond}, 125 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := routeprobe.GroupScore(test.samples)
			if !ok || got != test.want {
				t.Fatalf("GroupScore(%v) = %v, %v; want %v, true", test.samples, got, ok, test.want)
			}
		})
	}
	if _, ok := routeprobe.GroupScore(nil); ok {
		t.Fatal("empty sample set has a score")
	}
}

func TestStationScoresUseCommonGroupsAndEqualWeight(t *testing.T) {
	got, ok := routeprobe.StationScores(map[string]map[int64][]time.Duration{
		"fast": {1: {100 * time.Millisecond}, 2: {500 * time.Millisecond}, 3: {1 * time.Second}},
		"slow": {1: {300 * time.Millisecond}, 2: {700 * time.Millisecond}},
	})
	if !ok {
		t.Fatal("common groups should produce comparable scores")
	}
	if got["fast"] != 300*time.Millisecond || got["slow"] != 500*time.Millisecond {
		t.Fatalf("station scores = %#v, want fast=300ms slow=500ms", got)
	}
}

func TestStationScoresWithoutCommonValidGroupAreInvalid(t *testing.T) {
	if _, ok := routeprobe.StationScores(map[string]map[int64][]time.Duration{
		"fast": {1: {100 * time.Millisecond}},
		"slow": {2: {200 * time.Millisecond}},
	}); ok {
		t.Fatal("non-overlapping valid groups must not produce a comparison")
	}
}

func TestSelectCandidatesKeepsAllFastAndFillsToSix(t *testing.T) {
	latencies := map[string]time.Duration{
		"a": 100 * time.Millisecond, "b": 200 * time.Millisecond,
		"c": 300 * time.Millisecond, "d": 400 * time.Millisecond,
		"e": 500 * time.Millisecond, "f": 600 * time.Millisecond,
		"g": 700 * time.Millisecond, "h": 800 * time.Millisecond,
	}
	got := routeprobe.SelectCandidates(latencies, "h")
	if len(got) != 7 {
		t.Fatalf("candidate count = %d, want 7 (all under 500ms, fill to six, current route)", len(got))
	}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "h"} {
		if !got[id] {
			t.Errorf("candidate %q missing", id)
		}
	}
	if got["g"] {
		t.Error("route g should not be selected after six-route fill")
	}
}

func TestShouldSwitchWhenCandidateIsFaster(t *testing.T) {
	if !routeprobe.ShouldSwitch(100*time.Millisecond, 99*time.Millisecond) {
		t.Fatal("any faster candidate should switch")
	}
	if routeprobe.ShouldSwitch(100*time.Millisecond, 100*time.Millisecond) {
		t.Fatal("equal score should keep the current route")
	}
}

func TestRouteHealthAndRecovery(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := routeprobe.State{Current: "p", Chosen: true, Routes: map[string]*routeprobe.Route{"p": {}, "direct": {Score: 100, Tested: now.UnixMilli()}}}
	for _, sec := range []int{0, 100, 130} {
		s.Observe("p", false, now.Add(time.Duration(sec)*time.Second))
	}
	if s.Current != "p" {
		t.Fatal("failures outside two minutes counted")
	}
	s.Observe("p", false, now.Add(140*time.Second))
	if s.Current != "direct" || s.Routes["p"].Until != now.Add(200*time.Second).UnixMilli() {
		t.Fatalf("did not fail over: %+v", s)
	}
	s.Recover("p", 1, now.Add(200*time.Second))
	if s.Routes["p"].Until == 0 {
		t.Fatal("premature recovery")
	}
	s.Recover("p", 2, now.Add(260*time.Second))
	if s.Routes["p"].Until != 0 || s.Current != "direct" {
		t.Fatal("recovery changed ranking")
	}
}

func TestFastCandidatesAreUncappedAndFasterCheckIsStrict(t *testing.T) {
	times := map[string]time.Duration{"at": 500 * time.Millisecond}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		times[id] = 499 * time.Millisecond
	}
	if got := routeprobe.SelectCandidates(times, ""); len(got) != 7 || got["at"] {
		t.Fatalf("fast candidates: %v", got)
	}
	if routeprobe.ShouldSwitch(100*time.Millisecond, 100*time.Millisecond) {
		t.Fatal("equal score should not switch")
	}
}

func TestStationRoundAndEventRetention(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := routeprobe.State{Current: "p", Routes: map[string]*routeprobe.Route{"p": {}, "direct": {}}}
	apply := func(proxy, direct time.Duration, complete bool) {
		s.Apply(now, map[string]*routeprobe.Route{"p": {Score: proxy, Tested: now.UnixMilli()}, "direct": {Score: direct, Tested: now.UnixMilli()}}, nil, complete)
	}
	apply(101, 100, true)
	if s.Current != "direct" {
		t.Fatal("first valid round did not choose fastest")
	}
	if !s.Comparison.Comparable || s.Comparison.Best != "direct" || s.Comparison.BestScore != 100 || s.Comparison.Current != "p" || s.Comparison.CurrentScore != 101 || !s.Comparison.Switched {
		t.Fatalf("comparison after first round = %+v", s.Comparison)
	}
	apply(81, 100, true)
	if s.Current != "p" {
		t.Fatal("a 19% faster route should switch")
	}
	apply(70, 100, false)
	apply(0, 0, true)
	if s.Routes["direct"].Score != 100 {
		t.Fatal("incomparable round replaced last valid score")
	}
	if s.Current != "p" {
		t.Fatal("incomplete or invalid round changed selection")
	}
	if s.Comparison.Comparable || s.Comparison.Decision != "没有共同有效分组，等待下一轮" {
		t.Fatalf("comparison after incomparable round = %+v", s.Comparison)
	}
	apply(80, 100, true)
	if s.Current != "p" {
		t.Fatal("faster route should remain selected")
	}
	now = now.Add(5 * time.Minute)
	for range 3 {
		s.Observe("p", false, now)
	}
	if !s.Blocked {
		t.Fatal("expired backup used")
	}
	for range 105 {
		s.Log(now, "fixture")
	}
	if len(s.History) != 100 {
		t.Fatal("history not bounded")
	}
	s.Prune(now.Add(30 * 24 * time.Hour))
	if len(s.History) != 0 {
		t.Fatal("expired history retained")
	}
}
