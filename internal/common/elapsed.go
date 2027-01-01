package common

import "time"

// Elapsed returns the time since t by the monotonic or the wall clock, whichever
// says more. The monotonic clock can stand still while the host or container is
// suspended, and the wall clock can be set back. It is for limits after which
// something is no longer trusted, where too long is the safe side.
func Elapsed(t time.Time) time.Duration {
	now := time.Now() // realtime: age of what is trusted for a limited time
	return max(now.Sub(t), now.Round(0).Sub(t.Round(0)))
}
