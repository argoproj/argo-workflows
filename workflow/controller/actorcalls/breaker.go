package actorcalls

import (
	"fmt"
	"sync"
	"time"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// Breaker stops every workflow's calls to an actor runtime for a while
// after one finds the runtime unavailable (actors.ErrUnavailable: it could
// not be reached, or did not answer in time), so that while Agent Substrate
// is down the actor pool does not wait on it. The pool calls through it, and
// it is replaced with the runtime.
//
// Closed, every call goes through. The first unavailable answer opens it for
// breakerWindows times callTimeout; while it is open no call is queued
// and a queued call is not made: either fails at once with an unavailable
// error, which is transient, so actor steps stay Pending and cleanup is tried again later. When
// the window ends, one call goes through as a probe: any answer that is not
// unavailable closes the breaker, and an unavailable one opens it again for
// twice as long, up to breakerMaxWindows times the first window. A
// probe that never reports back is given up after one window, and another
// call becomes the probe.
//
// Only runtime calls are stopped: pod steps, and everything else a
// workflow operation does, are not affected.
type Breaker struct {
	mu sync.Mutex
	// window is how long the first unavailable answer opens the breaker.
	window time.Duration
	// opened counts the windows opened since the breaker was last closed,
	// 0 when closed.
	opened int
	// until is when the current window ends.
	until time.Time
	// probeAt is when the probe in flight was let through, zero if none.
	probeAt time.Time
	// cause is the unavailable answer that opened the current window.
	cause error
}

const (
	// breakerWindows is the first window, in callTimeouts: long enough
	// that a workflow requeued with backoff does not call again at once.
	// Provisional.
	breakerWindows = 3
	// breakerMaxWindows bounds the window, in first windows, as it
	// doubles while probes find the runtime unavailable. Provisional.
	breakerMaxWindows = 10
)

func NewBreaker(callTimeout time.Duration) *Breaker {
	return &Breaker{window: breakerWindows * callTimeout}
}

// currentWindow is the length of the window opened n-th in a row.
func (b *Breaker) currentWindow(n int) time.Duration {
	w := b.window
	for i := 1; i < n && w < breakerMaxWindows*b.window; i++ {
		w *= 2
	}
	return min(w, breakerMaxWindows*b.window)
}

// allow reports whether a call may be made at now, and whether it is the
// probe, whose answer decides whether the breaker closes. It returns an
// unavailable error instead when the breaker is open.
func (b *Breaker) allow(now time.Time) (probe bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.refusalLocked(now); err != nil {
		return false, err
	}
	if b.opened == 0 {
		return false, nil
	}
	b.probeAt = now
	return true, nil
}

// refusal returns the error allow would return at now, without letting a
// call through.
func (b *Breaker) refusal(now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.refusalLocked(now)
}

func (b *Breaker) refusalLocked(now time.Time) error {
	if b.opened == 0 {
		return nil
	}
	if now.Before(b.until) || !b.probeAt.IsZero() && now.Before(b.probeAt.Add(b.currentWindow(b.opened))) {
		return actors.Unavailable(fmt.Errorf("not calling the actor runtime for now: a recent call found it unavailable (%s); calls resume once it answers again", b.cause.Error()))
	}
	return nil
}

// Record notes the outcome, at now, of a call allow let through.
func (b *Breaker) Record(probe bool, err error, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case actors.IsUnavailable(err):
		// A call let through while closed that answers after another has
		// opened the breaker does not extend the window.
		if probe || b.opened == 0 {
			b.opened++
			b.until = now.Add(b.currentWindow(b.opened))
			b.probeAt = time.Time{}
			b.cause = err
		}
	case probe:
		// The runtime answered, even if with an error of another kind.
		b.opened = 0
		b.probeAt = time.Time{}
		b.cause = nil
	}
}
