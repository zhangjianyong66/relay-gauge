package modelcheck

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestShutdownHTTPServer(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		defer server.Close()
		start := time.Now()
		if err := new(relayDrain).shutdown(server.Config, func(error) {}, 3*time.Second); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("idle shutdown took %v", elapsed)
		}
	})
	t.Run("active stream", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		client := server.Client()
		client.Timeout = 8 * time.Second
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		start := time.Now()
		err = new(relayDrain).shutdown(server.Config, func(error) {}, 3*time.Second)
		if err != nil {
			t.Fatalf("shutdown error = %v", err)
		}
		if elapsed := time.Since(start); elapsed < 3*time.Second || elapsed > 5*time.Second {
			t.Fatalf("active shutdown took %v", elapsed)
		}
		if _, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("stream termination = %v", err)
		}
	})
}
