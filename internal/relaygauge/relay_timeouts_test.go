package relaygauge

import (
	"strings"
	"testing"
	"time"
)

func TestRelayTimeoutFromEnv(t *testing.T) {
	for _, name := range []string{"RELAYGAUGE_RELAY_IDLE_TIMEOUT", "RELAYGAUGE_RELAY_TOTAL_TIMEOUT"} {
		t.Run(name, func(t *testing.T) {
			for value, want := range map[string]time.Duration{
				"": 0, "  ": 0, " 2m ": 2 * time.Minute, "1m30s": 90 * time.Second, "0.25s": 250 * time.Millisecond,
			} {
				t.Setenv(name, value)
				if got, err := relayTimeoutFromEnv(name); err != nil || got != want {
					t.Errorf("%q: got %v, %v; want %v", value, got, err, want)
				}
			}
			for _, value := range []string{"0", "0s", "-1s", "30", "invalid", "9999999999h"} {
				t.Setenv(name, value)
				if _, err := relayTimeoutFromEnv(name); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "invalid") {
					t.Errorf("%q: expected an error naming only the setting, got %v", value, err)
				}
			}
		})
	}
}
