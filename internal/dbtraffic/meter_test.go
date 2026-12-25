package dbtraffic

import (
	"bytes"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

type pausedLog struct {
	bytes.Buffer
	resume chan struct{}
}

func (output *pausedLog) Write(data []byte) (int, error) {
	<-output.resume
	return output.Buffer.Write(data)
}

func TestShutdownDuringPeriodicReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previous := slog.Default()
		defer slog.SetDefault(previous)
		output := &pausedLog{resume: make(chan struct{})}
		slog.SetDefault(slog.New(slog.NewJSONHandler(output, nil)))
		meter := new(Meter)
		stop := meter.StartReporting()
		time.Sleep(5*time.Minute + time.Second)
		synctest.Wait()
		meter.record(Label{Kind: "close"}, Counts{Sent: 7, Quit: 1})
		go stop()
		synctest.Wait()
		close(output.resume)
		synctest.Wait()
		if !bytes.Contains(output.Bytes(), []byte(`"Quit":1`)) {
			t.Fatal("connection close was lost during shutdown")
		}
	})
}

func TestProgressCleanupIncludesLockCheck(t *testing.T) {
	label := classify(t.Context(), "DELETE FROM codex_relay_active_progress WHERE IS_FREE_LOCK(?)")
	if label.Business != "progress" || label.Kind != "write" {
		t.Fatalf("unexpected cleanup classification: %+v", label)
	}
}
