package relaygauge

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestAdvanceBrowserQuotaSensitiveOperations(t *testing.T) {
	const origin = "https://www.yyapi.cloud"
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC).UnixMilli()
	state := browserQuotaState{}
	var deadline int64
	var err error

	state, deadline, err = advanceBrowserQuota(state, origin, "create", 0, now)
	if err != nil || deadline != 0 || state.NextSensitiveAt != now+yyapiSensitiveInterval || len(state.SensitiveTimes) != 1 {
		t.Fatalf("create reservation = %+v, %d, %v", state, deadline, err)
	}
	state, deadline, err = advanceBrowserQuota(state, origin, "reveal", 0, now+1000)
	if err != nil || deadline != now+yyapiSensitiveInterval {
		t.Fatalf("independent reveal deadline = %d, want %d, %v", deadline, now+yyapiSensitiveInterval, err)
	}
	state, deadline, err = advanceBrowserQuota(state, origin, "create", 0, now+1001)
	if err != nil || deadline != now+yyapiSensitiveInterval {
		t.Fatalf("early next-create deadline = %d, want %d, %v", deadline, now+yyapiSensitiveInterval, err)
	}
	state, deadline, err = advanceBrowserQuota(state, origin, "create", 0, now+yyapiSensitiveInterval)
	if err != nil || deadline != 0 || len(state.SensitiveTimes) != 2 {
		t.Fatalf("next create reservation = %+v, %d, %v", state, deadline, err)
	}
}

func TestAdvanceBrowserQuotaWindowCooldownAndAdaptiveDelay(t *testing.T) {
	const origin = "https://www.yyapi.cloud"
	start := int64(1_000_000)
	state := browserQuotaState{}
	for i := range yyapiSensitiveLimit {
		state.NextSensitiveAt = 0
		state.SensitiveTimes = append(state.SensitiveTimes, start+int64(i)*1000)
	}
	state.NextSensitiveAt = 0
	state, deadline, err := advanceBrowserQuota(state, origin, "reveal", 0, start+yyapiSensitiveLimit*1000)
	if err != nil || deadline != start+yyapiSensitiveWindow {
		t.Fatalf("window deadline = %d, want %d, %v", deadline, start+yyapiSensitiveWindow, err)
	}

	state = browserQuotaState{}
	state, deadline, err = advanceBrowserQuota(state, origin, "limited_reveal", start+900_000, start)
	if err != nil || deadline != start+900_000 || state.DelayLevel != 1 {
		t.Fatalf("Retry-After cooldown = %+v, %d, %v", state, deadline, err)
	}
	state, deadline, err = advanceBrowserQuota(state, origin, "check", 0, start+899_999)
	if err != nil || deadline != start+900_000 {
		t.Fatalf("active cooldown = %d, %v", deadline, err)
	}
	state, deadline, err = advanceBrowserQuota(state, origin, "limited_other", 0, start+900_000)
	if err != nil || deadline != start+1_140_000 || state.DelayLevel != 2 {
		t.Fatalf("adaptive fallback cooldown = %+v, %d, %v", state, deadline, err)
	}
	for i := int64(1); i <= 3; i++ {
		state, _, err = advanceBrowserQuota(state, origin, "success", 0, start+900_000+int64(24*time.Hour/time.Millisecond)+i)
		if err != nil {
			t.Fatal(err)
		}
	}
	if state.DelayLevel != 1 || state.CleanRounds != 0 {
		t.Fatalf("three clean rounds did not lower delay level: %+v", state)
	}
}

func TestAdvanceBrowserQuotaOtherOrigin(t *testing.T) {
	const origin = "https://api.example.com"
	now := int64(20_000)
	state, deadline, err := advanceBrowserQuota(browserQuotaState{}, origin, "create", 0, now)
	if err != nil || deadline != 0 || state.NextSensitiveAt != now+otherSensitiveInterval || len(state.SensitiveTimes) != 0 {
		t.Fatalf("other-origin defaults = %+v, %d, %v", state, deadline, err)
	}
	if _, _, err := advanceBrowserQuota(state, origin, "unknown", 0, now); err == nil {
		t.Fatal("invalid action was accepted")
	}
}

func TestBrowserQuotaOriginHash(t *testing.T) {
	first, err := browserQuotaOriginHash("https://www.yyapi.cloud")
	if err != nil {
		t.Fatal(err)
	}
	second, err := browserQuotaOriginHash("https://www.yyapi.cloud/")
	if err != nil || first != second {
		t.Fatalf("origin normalization mismatch: %v", err)
	}
	for _, origin := range []string{"http://www.yyapi.cloud", "https://user@www.yyapi.cloud", "https://www.yyapi.cloud/path"} {
		if _, err := browserQuotaOriginHash(origin); err == nil {
			t.Errorf("accepted invalid origin %q", origin)
		}
	}
}

func TestBrowserQuotaMySQLSerializesSensitiveReservations(t *testing.T) {
	store, _ := openRelayTestStore(t)
	ctx := context.Background()
	const origin = "https://quota-race.example"
	const workers = 8
	start := make(chan struct{})
	deadlines := make(chan int64, workers)
	errors := make(chan error, workers)
	var group sync.WaitGroup
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			deadline, err := store.browserQuota(ctx, origin, "create", 0)
			if err != nil {
				errors <- err
				return
			}
			deadlines <- deadline
		}()
	}
	close(start)
	group.Wait()
	close(deadlines)
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}
	allowed := 0
	for deadline := range deadlines {
		if deadline == 0 {
			allowed++
		}
	}
	if allowed != 1 {
		t.Fatalf("concurrent create reservations allowed %d operations, want exactly one", allowed)
	}
}
