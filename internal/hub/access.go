package hub

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
)

// composeAccess adds the workspace records the access rule reads, with the
// creating token of a fork, and the assignments of agents to workspaces to
// the transactional store, adds the rule's workspace access check to the access
// checks, after identity's admin check, and binds the rule in a start hook,
// before the hub serves its first request, to the records, to the
// memberships of users in active orgs, which the identity service keeps,
// and to the assignments.
// It also refuses, at the start, a route that is public and declares a
// workspace need, since no access check would run on it.
// The removal of a user's assignments is registered on the identity service
// as a user remover (ADR 03), so that an agent's assignments go with the
// agent, however it is deleted. No other remover is registered there: a
// workspace outlives its owner's and its org's deletion, and a deleted org
// grants nothing because its memberships go with it.
// The service is kept on the composition, so that the event component
// decides with the same rule and the same memberships.
//
// The service's binding guard is installed in the binding-guard position of
// the pipeline, so that it runs for every REST route, and the start hook
// gives the event component the covered set of a workspace-bound token, from
// which the event routes confine such a token's events to what its binding
// covers. The guard's refusals go to a refusal limiter, which reports them
// as rate-limited events through the event component; the limiter is built
// in the start hook, so each start of the hub begins with none counted.
//
// The bound-token routes are registered here, with the subset rule as an
// access check before the workspace access check, so that a PAT asking for
// more than it holds is refused before the workspace is looked up; the
// service mints in the hub's store and records each binding through the
// event component in the minting transaction.
//
// The assignment routes are registered here too: the service stores and
// removes an assignment in the hub's store and records each change through
// the event component in the same transaction, in which it also tells the
// assignment observers, which the parts composed later add to it
// (composePolicyEvaluation).
//
// Each maintenance pass runs the service's token binding sweep, which
// revokes the live tokens bound to a workspace that no longer exists and
// logs their number to the hub's log.
func composeAccess(c *Composition) {
	svc := &access.Service{}
	c.access = svc
	c.AddSchemaStep(access.SchemaStep)
	c.AddSchemaStep(access.CreatingTokenStep)
	c.AddSchemaStep(access.AssignmentsStep)
	c.SetBindingGuard(svc.Guard)
	c.AddAccessCheck(svc.SubsetCheck)
	c.AddAccessCheck(svc.Check)
	for _, r := range slices.Concat(svc.TokenRoutes(), svc.AssignmentRoutes()) {
		c.AddRoute(r)
	}
	// The method is read at composition and the service bound at the start:
	// it reaches its store and emitter when a delete calls it.
	c.identity.RegisterUserRemover(svc.RemoveUserAssignments)
	c.addRouteRule(refusePublicNeed)
	c.AddMaintenanceTask("token_binding_sweep", func(ctx context.Context, _ *Runtime) error {
		_, err := svc.SweepBindings(ctx)
		return err
	})
	c.AddStartHook("access", func(_ context.Context, rt *Runtime) error {
		db := rt.Store.Main()
		events := accessEvents{c}
		svc.Bind(access.Deps{
			Records: access.StoreRecords(db), Memberships: activeOrgs(db),
			Assignments: access.StoreAssignments(db),
			Refusals:    access.NewRefusalLimiter(events, rt.Now, rt.Logger), Events: events,
			Store: rt.Store, Now: rt.Now, Logger: rt.Logger,
		})
		c.Events().SetCoverage(coverage(svc))
		return nil
	})
}

// coverage is the covered set of svc's workspace-bound tokens as the event
// component asks it: whether the binding of the caller, whose credential id
// is the PAT's token id, covers a workspace.
func coverage(svc *access.Service) event.Coverage {
	return event.CoverageFunc(func(ctx context.Context, ec event.Caller, slug string) (bool, error) {
		covered, err := svc.CoveredSet(ctx, access.Caller{
			Admin: ec.Admin, UserID: ec.UserID, TokenID: ec.CredentialID, Workspace: ec.Workspace,
		})
		return slices.Contains(covered, slug), err
	})
}

// accessEvents is the hub's event component as the access service emits
// through it (access.EventEmitter). The access package cannot import the
// event component, which imports it, so this converts its events. It reads
// the component from the composition at each emit, since the events part is
// composed after the access part.
type accessEvents struct{ c *Composition }

func (e accessEvents) Emit(ctx context.Context, tx *sql.Tx, ev access.Event) error {
	_, err := e.c.Events().Emit(ctx, tx, eventInput(ev))
	return err
}

func (e accessEvents) EmitNow(ctx context.Context, ev access.Event) error {
	_, err := e.c.Events().EmitNow(ctx, eventInput(ev))
	return err
}

// eventInput is ev as the event component takes it: an empty workspace or
// actor is none.
func eventInput(ev access.Event) event.Input {
	in := event.Input{Type: ev.Type, ActorType: ev.ActorType, ResourceType: ev.ResourceType, ResourceID: ev.ResourceID, Metadata: ev.Metadata}
	if ev.Workspace != "" {
		in.Workspace = &ev.Workspace
	}
	if ev.ActorID != "" {
		in.ActorID = &ev.ActorID
	}
	return in
}

// activeOrgs is the membership question of the hub: the active orgs of a
// user, which the identity service keeps in db.
func activeOrgs(db *sql.DB) access.Memberships {
	return access.MembershipsFunc(func(ctx context.Context, userID string) ([]string, error) {
		return identity.ActiveOrgIDs(ctx, db, userID)
	})
}

// errPublicNeed is a route that is public and declares a workspace need.
// The pipeline runs no access check on a public route, so its handler would
// serve every caller, the anonymous one included, without an access
// decision.
var errPublicNeed = errors.New("a public route cannot declare the workspace need " + access.MarkNeed + ": the pipeline runs no access check on it")

// refusePublicNeed is the route rule that refuses errPublicNeed.
func refusePublicNeed(r server.Route) error {
	if _, marked := r.Marks[access.MarkNeed]; marked && r.Public {
		return errPublicNeed
	}
	return nil
}
