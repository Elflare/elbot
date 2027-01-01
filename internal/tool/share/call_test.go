package share

import (
	"testing"
	"time"
)

func TestTimeoutDuration(t *testing.T) {
	const fallback = 15 * time.Second
	for seconds, want := range map[float64]time.Duration{
		-1: fallback, 0: fallback, 0.5: 500 * time.Millisecond, 1e-9: time.Nanosecond,
	} {
		if got, err := TimeoutDuration(seconds, fallback); err != nil || got != want {
			t.Errorf("timeout_s=%g: got %v, %v; want %v", seconds, got, err, want)
		}
	}
	for _, seconds := range []float64{1e-10, 1e10} {
		if _, err := TimeoutDuration(seconds, fallback); err == nil {
			t.Errorf("accepted out-of-range timeout_s=%g", seconds)
		}
	}
}
