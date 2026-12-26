package relaygauge

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/synctest"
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

func TestWorkbenchCancelSupersededRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &store{ctx: t.Context()}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		old := httptest.NewRequestWithContext(ctx, "GET", "/api/codex/requests?id=example", nil)
		stopped := make(chan struct{})
		go func() {
			_, _ = s.shareWorkbenchRead(old, func(ctx context.Context, _ uint64) (any, error) {
				<-ctx.Done()
				close(stopped)
				return nil, ctx.Err()
			})
		}()
		synctest.Wait()
		refresh := old.Clone(t.Context())
		refresh.Header.Set("Cache-Control", "no-cache")
		_, err := s.shareWorkbenchRead(refresh, func(context.Context, uint64) (any, error) {
			cancel()
			synctest.Wait()
			select {
			case <-stopped:
			default:
				t.Error("abandoned read still running after refresh replaced it")
			}
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}
