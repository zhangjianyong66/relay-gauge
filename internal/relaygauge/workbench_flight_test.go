package relaygauge

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWorkbenchRefreshDoesNotJoinOldRead(t *testing.T) {
	s := &store{ctx: t.Context()}
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	old := httptest.NewRequestWithContext(t.Context(), "GET", "/api/group-rankings?page=1", nil)
	go func() {
		_, _ = s.shareWorkbenchRead(old, func(ctx context.Context, _ uint64) (any, error) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return "old", nil
		})
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	refresh := old.Clone(ctx)
	refresh.Header.Set("Cache-Control", "no-cache")
	got, err := s.shareWorkbenchRead(refresh, func(context.Context, uint64) (any, error) { return "fresh", nil })
	if err != nil || got != "fresh" {
		t.Fatalf("refresh: %v, %v", got, err)
	}
}

func TestWorkbenchPanicReturnsToHandler(t *testing.T) {
	s := &store{ctx: t.Context()}
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/api/workbench/config", nil)
	defer func() {
		if recover() != "test panic" {
			t.Fatal("panic not forwarded")
		}
	}()
	_, _ = s.shareWorkbenchRead(r, func(context.Context, uint64) (any, error) { panic("test panic") })
}
