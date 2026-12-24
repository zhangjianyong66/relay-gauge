package relaygauge

import (
	"math"
	"testing"
)

func TestOfficialStandardCost(t *testing.T) {
	tests := []struct {
		model         string
		input, output int64
		want          float64
	}{
		{"gpt-6.2-astra", 272000, 10000, 2.576},
		{"openai/gpt-6.2-astra", 272001, 10000, 4.952016},
		{"gpt-5.4-2026-03-05", 100000, 10000, 0.40},
		{"gpt-5.3-codex", 0, 100000, 1.40},
		{"gpt-5-mini", 100000, 0, 0.025},
		{"gpt-4o-2024-05-13", 100, 100, 0}, // No verified price for this older snapshot.
		{"custom/gpt-5.4", 100, 100, 0},
		{"gpt-5", 0, 0, 0},
		{"gpt-5", -1, 1, 0},
	}
	for _, test := range tests {
		got, ok := officialStandardCost(test.model, test.input, test.output)
		if ok != (test.want > 0) || math.Abs(got-test.want) > 1e-10 {
			t.Errorf("%s (%d in, %d out): got %g, %v; want %g", test.model, test.input, test.output, got, ok, test.want)
		}
	}
}
