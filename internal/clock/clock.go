// Package clock is the hub's time as the components that stamp records and
// wait on timers see it, so that a test controls both.
package clock

import "time"

// Clock is a source of time and of the timers that run on it.
type Clock interface {
	// Now is the current time.
	Now() time.Time
	// NewTimer returns a timer that fires once, d from now.
	NewTimer(d time.Duration) Timer
}

// Timer is a timer of a Clock.
type Timer interface {
	// C is the channel the timer sends the time on when it fires.
	C() <-chan time.Time
	// Stop prevents the timer from firing; it reports whether the timer was
	// still pending.
	Stop() bool
}

// System is the Clock of a running hub: now for the time (time.Now when
// nil) and the runtime's timers.
func System(now func() time.Time) Clock {
	if now == nil {
		now = time.Now
	}
	return system{now: now}
}

type system struct{ now func() time.Time }

func (c system) Now() time.Time { return c.now() }

func (c system) NewTimer(d time.Duration) Timer { return systemTimer{time.NewTimer(d)} }

type systemTimer struct{ t *time.Timer }

func (t systemTimer) C() <-chan time.Time { return t.t.C }

func (t systemTimer) Stop() bool { return t.t.Stop() }
