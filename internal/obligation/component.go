// Package obligation keeps what a change must account for before it lands.
// Whoever notices that two changes do not fit together writes an
// instruction on the change it concerns. Its author answers it, and the
// reporter or the workspace's owner decides whether that is enough. The
// landing policy says whether an outstanding obligation holds the change
// back.
package obligation

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/store"
)

// Changes reads the changes the obligations are on and come from.
type Changes interface {
	ReadChange(ctx context.Context, q change.Querier, workspace string, number int64) (change.Change, error)
	ReadVersions(ctx context.Context, q change.Querier, workspace string, number int64) ([]change.Version, error)
	// RequestedChange is the change a request names, confined to what its
	// token may see.
	RequestedChange(r *http.Request) (change.Change, error)
}

// Events takes the component's events in the caller's transaction, which an
// error from it rolls back.
type Events interface {
	Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error)
}

// Deps are what the component works with.
type Deps struct {
	// Store is the hub's store, which holds the obligations.
	Store *store.Store
	// Changes reads the changes.
	Changes Changes
	// Events takes the events.
	Events Events
	// Reevaluate evaluates the landing of a draft or open change again in
	// tx: the policy's function for its other triggers.
	Reevaluate func(ctx context.Context, tx *sql.Tx, slug string, number int64) error
	// Now is the hub's clock; nil is time.Now.
	Now func() time.Time
}

// Component keeps the obligations and serves their routes. Its zero value
// is composed into the hub, and Bind gives it its dependencies before the
// hub serves.
type Component struct{ deps Deps }

// Bind gives the component its dependencies. It is called once, before the
// hub serves.
func (c *Component) Bind(d Deps) {
	if d.Now == nil {
		d.Now = time.Now
	}
	c.deps = d
}

// WorkspaceDeleted deletes every obligation of the workspace slug in tx,
// the teardown's transaction, so that a change numbered again under the
// same slug starts with none
// (docs/adr/07-register-the-teardown-collaborators-on-the-workspace-service.md).
func (c *Component) WorkspaceDeleted(ctx context.Context, tx *sql.Tx, slug string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM change_obligations WHERE workspace_slug = ?`, slug)
	return err
}
