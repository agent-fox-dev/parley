package hub

import (
	"context"
	"database/sql"

	"github.com/agent-fox-dev/parley/internal/obligation"
)

// obligationsHook is the name of the start hook that binds the component of
// the obligations.
const obligationsHook = "obligations"

// composeObligations adds what a change must account for before it lands:
// the schema, the routes, whose scope, binding and access the shared checks
// decide, and the component, bound in a start hook to the store, to the
// change component, to the event log and to the hub's clock. The teardown of a workspace
// deletes its obligations in the delete's transaction
// (docs/adr/07-register-the-teardown-collaborators-on-the-workspace-service.md).
// The policy reads from it what is outstanding
// (docs/adr/08-register-the-push-collaborators-on-the-ref-writer.md), and
// every write of an obligation evaluates the landing of its change again.
//
// Tests change the component's dependencies with AdjustObligations.
func composeObligations(c *Composition) {
	comp := &obligation.Component{}
	c.obligations = comp
	c.policy.RegisterObligations(comp)
	c.AddSchemaStep(obligation.SchemaStep)
	for _, r := range comp.Routes() {
		c.AddRoute(r)
	}
	c.workspaces.Teardown().RegisterRemover(comp.WorkspaceDeleted)
	c.AddStartHook(obligationsHook, func(_ context.Context, rt *Runtime) error {
		d := obligation.Deps{Store: rt.Store, Changes: c.changes, Events: c.events, Now: rt.Now,
			Reevaluate: func(ctx context.Context, tx *sql.Tx, slug string, number int64) error {
				_, _, err := c.policy.ReevaluateIn(ctx, tx, slug, number)
				return err
			}}
		for _, adjust := range c.obligationAdjusters {
			adjust(&d)
		}
		comp.Bind(d)
		return nil
	})
}

// AdjustObligations adds fn to the functions that change the component's
// dependencies after the start hook has built them and before it binds
// them, in the order they were added.
func (c *Composition) AdjustObligations(fn func(*obligation.Deps)) {
	c.obligationAdjusters = append(c.obligationAdjusters, fn)
}
