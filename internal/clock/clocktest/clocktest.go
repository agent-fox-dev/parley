// Package clocktest is a clock.Clock that a test moves by hand, for test
// code only.
package clocktest

import (
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/clock"
)

// waitLimit is how long WaitTimers and WaitTimerAt wait before they fail the
// test.
const waitLimit = 5 * time.Second

// Clock is a clock.Clock that the test controls: its time is that of base
// plus what Advance and Set have moved it by, and its timers fire only when
// Advance or Set reaches them, so that no test waits for real time to pass.
// A timer of d <= 0 fires at once, as a timer of the runtime does.
type Clock struct {
	base   func() time.Time
	mu     sync.Mutex
	offset time.Duration
	// timers are the pending timers, in the order they were armed.
	timers []*timer
	// changed is closed and replaced whenever a timer is armed, so that the
	// waits wake up without polling.
	changed chan struct{}
	// armed holds, for each duration, a channel closed once a timer of it
	// has been asked for.
	armed map[time.Duration]chan struct{}
}

// New returns a clock on base (time.Now when nil). A clock on a base that
// moves moves with it, but its timers still fire only when Advance or Set
// reaches them.
func New(base func() time.Time) *Clock {
	if base == nil {
		base = time.Now
	}
	return &Clock{base: base, changed: make(chan struct{}), armed: map[time.Duration]chan struct{}{}}
}

// At returns a clock that stands at at until Advance or Set moves it.
func At(at time.Time) *Clock {
	return New(func() time.Time { return at })
}

// Now is the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nowLocked()
}

func (c *Clock) nowLocked() time.Time { return c.base().Add(c.offset) }

// NewTimer returns a timer that fires once the clock has reached d from now;
// a timer of d <= 0 fires at once.
func (c *Clock) NewTimer(d time.Duration) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowLocked()
	t := &timer{clock: c, at: now.Add(d), c: make(chan time.Time, 1)}
	if armed := c.armedLocked(d); !closed(armed) {
		close(armed)
	}
	if d <= 0 {
		t.c <- now
		return t
	}
	c.timers = append(c.timers, t)
	close(c.changed)
	c.changed = make(chan struct{})
	return t
}

// Advance moves the clock on by d and fires the timers that are then due.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
	c.fireLocked()
}

// Set puts the clock at at, forward or back, and fires the timers that are
// then due. A clock on a base that moves goes on from at as the base moves.
func (c *Clock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset = at.Sub(c.base())
	c.fireLocked()
}

// fireLocked fires the timers that are due at the clock's time.
func (c *Clock) fireLocked() {
	now := c.nowLocked()
	pending := c.timers[:0]
	for _, t := range c.timers {
		if t.at.After(now) {
			pending = append(pending, t)
			continue
		}
		t.c <- now
	}
	clear(c.timers[len(pending):])
	c.timers = pending
}

// Armed is a channel closed once a timer of d has been asked for.
func (c *Clock) Armed(d time.Duration) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.armedLocked(d)
}

func (c *Clock) armedLocked(d time.Duration) chan struct{} {
	ch, ok := c.armed[d]
	if !ok {
		ch = make(chan struct{})
		c.armed[d] = ch
	}
	return ch
}

// ArmedAt reports whether a pending timer waits for the clock to reach at.
func (c *Clock) ArmedAt(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.armedAtLocked(at)
}

func (c *Clock) armedAtLocked(at time.Time) bool {
	for _, t := range c.timers {
		if t.at.Equal(at) {
			return true
		}
	}
	return false
}

// WaitTimers waits until at least n timers are pending on the clock, so that
// a test advances it only once the code under test waits on it. It fails the
// test after 5 s.
func (c *Clock) WaitTimers(t testing.TB, n int) {
	t.Helper()
	if !c.wait(func() bool { return len(c.timers) >= n }) {
		t.Fatalf("%d timers pending after %s, want at least %d", c.pending(), waitLimit, n)
	}
}

// WaitTimerAt waits until a timer that fires at at is pending on the clock,
// so that a test knows the code under test waits for that moment. It fails
// the test after 5 s.
func (c *Clock) WaitTimerAt(t testing.TB, at time.Time) {
	t.Helper()
	if !c.wait(func() bool { return c.armedAtLocked(at) }) {
		t.Fatalf("no timer for %v pending after %s", at, waitLimit)
	}
}

// wait waits until done, called with the clock locked, holds; it reports
// false when it does not within waitLimit.
func (c *Clock) wait(done func() bool) bool {
	deadline := time.After(waitLimit)
	for {
		c.mu.Lock()
		ok, changed := done(), c.changed
		c.mu.Unlock()
		if ok {
			return true
		}
		select {
		case <-changed:
		case <-deadline:
			return false
		}
	}
}

func (c *Clock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

type timer struct {
	clock *Clock
	at    time.Time
	c     chan time.Time
}

func (t *timer) C() <-chan time.Time { return t.c }

func (t *timer) Stop() bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, p := range c.timers {
		if p == t {
			c.timers = append(c.timers[:i], c.timers[i+1:]...)
			return true
		}
	}
	return false
}
