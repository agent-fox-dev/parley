package change

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/agent-fox-dev/parley/internal/event"
)

// Querier is what a read goes through: the store's *sql.DB or the caller's
// open *sql.Tx, so that a read inside a transaction sees what it wrote.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Workspace is a workspace as the component reads it.
type Workspace struct {
	Slug string
	// Fork is set for a task fork, whose parent is Parent.
	Fork   bool
	Parent string
	// CarryPatch is set for a carry-patch workspace, whose integration
	// branch is IntegrationBranch.
	CarryPatch        bool
	IntegrationBranch string
	// DefaultBranch is the workspace's default branch; a fork's is its
	// base branch.
	DefaultBranch string
	// Purpose and SessionID are a fork's, nil when it has none.
	Purpose, SessionID *string
	// RequireIntent is the effective changes.require_intent setting.
	RequireIntent bool
	// AutoRestack is the effective changes.auto_restack setting: false
	// leaves a restack of the workspace's changes to their callers, and
	// only flags a change that needs one.
	AutoRestack bool
	// Unusable is nil for a workspace a change may be opened in or from,
	// and otherwise its refusal, such as 409 workspace_busy.
	Unusable error
}

// WorkspaceReader reads the workspace records, which the workspace feature
// keeps.
type WorkspaceReader interface {
	// Workspace reads the workspace slug through q; found is false, with
	// a nil error, when there is none.
	Workspace(ctx context.Context, q Querier, slug string) (w Workspace, found bool, err error)
}

// EventWriter takes the change events in the caller's transaction; the
// hub's event component is one.
type EventWriter interface {
	Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error)
}

type discardEvents struct{}

func (discardEvents) Emit(context.Context, *sql.Tx, event.Input) (event.Record, error) {
	return event.Record{}, nil
}

// ErrUnknownSession is the answer of a SessionLinker's check that refuses a
// session id.
var ErrUnknownSession = errors.New("unknown session")

// SessionLinker is the session-linking rule and the session record, which
// the session feature keeps. Without one no session exists: an explicit
// session_id is refused, a defaulted one is dropped and nothing is
// recorded.
type SessionLinker interface {
	// Check judges the session id named for a change of the workspace
	// slug. It returns the id in lower case when it accepts it, an error
	// matching ErrUnknownSession when it refuses it, and any other error
	// when it cannot tell.
	Check(ctx context.Context, caller Caller, sessionID, workspace string) (string, error)
	// Record links the session to the version of the change number of the
	// workspace in tx, the transaction that records the version; its error
	// undoes the version.
	Record(ctx context.Context, tx *sql.Tx, sessionID, workspace string, number, version int64) error
}

// StackLinker keeps the stacks of changes, which the stack feature
// computes. Without one no change depends on another.
type StackLinker interface {
	// LinkVersion is told of every new version v of the change ch, in tx,
	// with the depends_on the request named (nil for none), at open and
	// for every later version.
	LinkVersion(ctx context.Context, tx *sql.Tx, ch Change, v Version, dependsOn *int64) error
	// SetDependsOn sets the change's depends_on to a number or, nil, to
	// none, as an update of the change asks.
	SetDependsOn(ctx context.Context, tx *sql.Tx, ch Change, dependsOn *int64) error
}

// LandingEvaluator answers the landing of the change ch at its version v,
// which the landing policy computes, in tx. It is asked for every new
// version and every re-evaluation, a draft's and a structurally blocked
// change's included, with cause the reason the change cannot land
// whatever the policy requires ("draft", or a structural reason such as
// nothing_to_land), nil for none: it blocks the landing for cause and
// still lists the requirements. Without one a change is ready with no
// requirements, or blocked for its cause with none.
type LandingEvaluator interface {
	EvaluateLanding(ctx context.Context, tx *sql.Tx, ch Change, v Version, cause *string) (Landing, error)
}

// VersionObserver is told of every new version, in tx, after the change's
// landing is stored, with the credential that created it (none for a
// version the hub made). Its error undoes the version.
type VersionObserver interface {
	VersionRecorded(ctx context.Context, tx *sql.Tx, ch Change, v Version, cred Credential) error
}

// LandingObserver is told, in tx, of a landing the component stored, with
// the change as stored then: one it derived from the landing evaluator, for
// a new version once the version observers have run, since one of them may
// store the landing again, and for a re-evaluation of the component's own,
// as a move between draft and open, a retarget and a restore, and one a
// caller stored with SetLanding. An operation tells it once, of the change
// as the operation leaves it: an open or a restore that goes on to record
// the head its source branch moved to tells it of that version alone, and
// an open that finds the branch gone and abandons the change does not tell
// it. Its error is returned unchanged and undoes what stored the landing.
type LandingObserver interface {
	LandingStored(ctx context.Context, tx *sql.Tx, ch Change) error
}

// AutoLandGuard judges a value of auto_land before it is stored, in tx,
// with the caller and the change as it stands; its error refuses the
// request unchanged. Without one every value is stored as given.
type AutoLandGuard interface {
	CheckAutoLand(ctx context.Context, tx *sql.Tx, caller Caller, ch Change, value bool) error
}

// ForkActivity records activity on a task fork, which the fork feature
// uses for the fork's lifetime. It is called in tx; its error is logged
// and changes nothing. Without one nothing is recorded.
type ForkActivity interface {
	RecordActivity(ctx context.Context, tx *sql.Tx, slug string) error
}

// RegisterSessionLinker makes l the session linker, replacing the one
// before; nil removes it. Collaborators are registered on the instance while
// the hub is composed, never in a registry of the package, so that every
// hub has its own.
func (c *Component) RegisterSessionLinker(l SessionLinker) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.co.sessions = l
}

// RegisterStackLinker makes l the stack linker; nil removes it.
func (c *Component) RegisterStackLinker(l StackLinker) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.co.stack = l
}

// RegisterLandingEvaluator makes e the landing evaluator; nil removes it.
func (c *Component) RegisterLandingEvaluator(e LandingEvaluator) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.co.evaluator = e
}

// RegisterLandingObserver makes o the landing observer; nil removes it.
func (c *Component) RegisterLandingObserver(o LandingObserver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.co.landings = o
}

// AddVersionObserver adds o after the observers added before it; they are
// told in that order.
func (c *Component) AddVersionObserver(o VersionObserver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o != nil {
		c.co.observers = append(c.co.observers, o)
	}
}

// RegisterAutoLandGuard makes g the auto_land guard; nil removes it.
func (c *Component) RegisterAutoLandGuard(g AutoLandGuard) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.co.guard = g
}

// RegisterForkActivity makes a the fork activity recorder; nil removes it.
func (c *Component) RegisterForkActivity(a ForkActivity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.co.activity = a
}

// collaborators are the registered collaborators at one moment.
type collaborators struct {
	sessions  SessionLinker
	stack     StackLinker
	evaluator LandingEvaluator
	observers []VersionObserver
	guard     AutoLandGuard
	activity  ForkActivity
	restacker Restacker
	// versions judges the version of a manual restack.
	versions VersionGuard
	landings LandingObserver
	next     NextMover
}

func (c *Component) collaborators() collaborators {
	c.mu.RLock()
	defer c.mu.RUnlock()
	co := c.co
	co.observers = slices.Clone(co.observers)
	return co
}

// derivesLanding says whether a new version of the change ch has its
// landing derived and stored: without an evaluator a draft keeps the
// blocked landing it has.
func (co collaborators) derivesLanding(ch Change) bool {
	return ch.State != StateDraft || co.evaluator != nil
}

// landingStored tells the landing observer, if there is one, in tx, of the
// change number of the workspace as it is stored. The operation that stored
// the landing calls it once, when it stores no other landing of the change
// after, so that the observer is never told of a version the operation
// replaces.
func (co collaborators) landingStored(ctx context.Context, tx *sql.Tx, workspace string, number int64) error {
	if co.landings == nil {
		return nil
	}
	ch, err := readChange(ctx, tx, workspace, number)
	if err != nil {
		return err
	}
	return co.landings.LandingStored(ctx, tx, ch)
}
