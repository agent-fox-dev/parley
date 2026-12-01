package hubtest

import (
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/clock/clocktest"
)

// JobClock is a clock of a hub that the test controls, given to the job
// queue with (*hub.Composition).AdjustJobs and to the other components
// that take a clock: its time is that of base, the clock the test gives
// the hub, plus what Advance has added, and its timers fire only when
// Advance reaches them, so that the queue passes on its interval or ends a
// stop's grace only when the test makes it. A hub that should see the time
// Advance adds is given Now as its clock. It serves too as the settable
// clock of a test that has no job timers: one from NewClock stands still
// until Advance or Set moves it.
type JobClock = clocktest.Clock

// NewJobClock returns a job clock on base (time.Now when nil).
func NewJobClock(base func() time.Time) *JobClock { return clocktest.New(base) }

// NewClock returns a job clock that stands at at until Advance or Set
// moves it.
func NewClock(at time.Time) *JobClock { return clocktest.At(at) }

// WaitClosed waits up to 10 s for ch to be closed, and fails the test then.
func WaitClosed(t testing.TB, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("waited 10 s for %s", what)
	}
}
