// Package branchhealth says whether a branch is good after changes landed
// on it. Runners report named checks on the commits of a branch, and the
// rules for after landing of the workspace's policy say which of them
// decide. The package says since when a branch is red and which landed
// changes came in between; the policy reads that from it, and holds changes
// back where a rule asks for it.
package branchhealth

import (
	"context"
	"database/sql"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/store"
)

// Workspace is what the component knows of a workspace: whether it is a
// task fork, its default branch, "" for none, and the refusals of a route
// that writes, Ready, and of one that only reads its repository, Readable,
// nil when it can serve.
type Workspace struct {
	Fork          bool
	DefaultBranch string
	Ready         error
	Readable      error
}

// WorkspaceReader reads the record of the workspace slug through q; found
// is false for a slug no workspace has.
type WorkspaceReader interface {
	Workspace(ctx context.Context, q policy.Querier, slug string) (w Workspace, found bool, err error)
}

// ChangeReader reads the landed changes: LandedBy maps commits to the
// numbers of the changes that landed them, and ReadChange reads a change.
type ChangeReader interface {
	LandedBy(ctx context.Context, q change.Querier, workspace string, shas []string) (map[string]int64, error)
	ReadChange(ctx context.Context, q change.Querier, workspace string, number int64) (change.Change, error)
}

// EventWriter takes the component's events in the caller's transaction,
// which an error from it rolls back.
type EventWriter interface {
	Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error)
}

// Deps are what the component works with.
type Deps struct {
	// Store is the hub's store, which holds the results and the states.
	Store *store.Store
	// Workspaces reads the workspace records.
	Workspaces WorkspaceReader
	// Repos opens the repository of a workspace.
	Repos func(ctx context.Context, slug string) (*gitrepo.Repo, error)
	// Changes reads the landed changes.
	Changes ChangeReader
	// Changed is told, in the report's transaction, that a report found a
	// branch red under a rule that holds changes back, or no longer red, or
	// broken by something else. Its error fails the report. nil is nobody.
	Changed func(ctx context.Context, tx *sql.Tx, slug, branch string) error
	// Events takes the events.
	Events EventWriter
	// Now is the hub's clock; nil is time.Now.
	Now func() time.Time
}

// Component keeps the results and serves the routes. Its zero value is
// composed into the hub, and Bind gives it its dependencies before the hub
// serves.
type Component struct{ deps Deps }

// Bind gives the component its dependencies. It is called once, before the
// hub serves.
func (c *Component) Bind(d Deps) {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Changed == nil {
		d.Changed = func(context.Context, *sql.Tx, string, string) error { return nil }
	}
	c.deps = d
}
