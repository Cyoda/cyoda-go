package callout

import "time"

// The pause before the passes that follow a pass over an endpoint: it doubles
// from firstPause and stays at lastPause.
const (
	firstPause = 250 * time.Millisecond
	lastPause  = 2 * time.Second
)

// pauseBefore is the pause before the retry-th further pass, counted from 1, of
// a callout that is given to an endpoint.
func pauseBefore(retry int) time.Duration {
	pause := firstPause
	for ; retry > 1 && pause < lastPause; retry-- {
		pause *= 2
	}
	return pause
}

// MaxDuration is the longest a callout of the given number of tries may take:
// the owner's loop ends it then. endpoints says whether an endpoint matches the
// callout; only then can it wait for one to be ready, and pause between passes.
// Every pass makes at least one try, so there are at most tries - 1 pauses.
func MaxDuration(tries int, answerLimit, patience, handover, ready time.Duration, endpoints bool) time.Duration {
	d := time.Duration(tries)*answerLimit + patience + handover
	if !endpoints {
		return d
	}
	d += ready
	for retry := 1; retry < tries; retry++ {
		d += pauseBefore(retry)
	}
	return d
}
