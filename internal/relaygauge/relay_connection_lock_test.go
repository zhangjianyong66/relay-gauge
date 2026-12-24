package relaygauge

import (
	"sync"
	"testing"
	"time"
)

func TestRelayConnectionLockIsPerConnection(t *testing.T) {
	service := newRelayService(nil)
	unlock := service.lockConnection(1)
	otherFinished := make(chan struct{})
	go func() {
		release := service.lockConnection(65)
		release()
		close(otherFinished)
	}()
	select {
	case <-otherFinished:
	case <-time.After(2 * time.Second):
		unlock()
		t.Fatal("connection 65 waited for unrelated connection 1")
	}

	counter := 0
	var callers sync.WaitGroup
	for range 32 {
		callers.Go(func() {
			release := service.lockConnection(1)
			defer release()
			counter++
		})
	}
	// All increments must happen after the original caller releases this ID.
	counter = 1
	unlock()
	callers.Wait()
	if counter != 33 || len(service.locks) != 0 {
		t.Fatalf("counter = %d, remaining connection locks = %d", counter, len(service.locks))
	}
}
