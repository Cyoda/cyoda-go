package common

import (
	"testing"
	"time"
)

// The two clocks cannot be made to differ here, so what is checked is that
// either reading gives the time, and that a time never set is long ago.
func TestElapsed(t *testing.T) {
	hourAgo := time.Now().Add(-time.Hour)
	for name, tc := range map[string]struct {
		since    time.Time
		min, max time.Duration
	}{
		"both readings":     {hourAgo, time.Hour, time.Hour + time.Minute},
		"wall reading only": {hourAgo.Round(0), time.Hour - time.Second, time.Hour + time.Minute},
		"just now":          {time.Now(), 0, time.Minute},
		"never":             {time.Time{}, 100 * 365 * 24 * time.Hour, 1<<63 - 1},
	} {
		if got := Elapsed(tc.since); got < tc.min || got > tc.max {
			t.Errorf("%s: Elapsed = %v, want %v to %v", name, got, tc.min, tc.max)
		}
	}
}
