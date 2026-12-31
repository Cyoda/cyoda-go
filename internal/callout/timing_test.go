package callout

import (
	"testing"
	"time"
)

func TestPauseBefore(t *testing.T) {
	for i, want := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 2 * time.Second} {
		if got := pauseBefore(i + 1); got != want {
			t.Errorf("pauseBefore(%d) = %s, want %s", i+1, got, want)
		}
	}
}

func TestMaxDuration(t *testing.T) {
	const answerLimit, patience, handover, ready = 60 * time.Second, 5 * time.Second, 30 * time.Second, 20 * time.Second
	for name, tc := range map[string]struct {
		tries     int
		endpoints bool
		want      time.Duration
	}{
		"four tries":                  {4, false, 275 * time.Second},
		"four tries, with endpoints":  {4, true, 296*time.Second + 750*time.Millisecond},
		"a single try never pauses":   {1, true, 115 * time.Second},
		"later pauses are 2 s, too":   {6, true, 360*time.Second + 55*time.Second + 5*time.Second + 750*time.Millisecond},
		"one try without an endpoint": {1, false, 95 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			if got := MaxDuration(tc.tries, answerLimit, patience, handover, ready, tc.endpoints); got != tc.want {
				t.Errorf("MaxDuration = %s, want %s", got, tc.want)
			}
		})
	}
}
