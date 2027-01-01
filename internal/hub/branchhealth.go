package hub

import (
	"context"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/branchhealth"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// branchHealthHook is the name of the start hook that binds the component
// of the checks after landing.
const branchHealthHook = "branch-health"

// composeBranchHealth adds the checks reported on the commits of a branch
// after landing: their schema, their routes, whose scope, binding and
// access the shared checks decide, and the component, bound in a start hook
// to the store, to the workspace records, to the workspaces' repositories,
// to the change component, to the hub's event log and to its clock. The teardown of a workspace
// deletes its results and states in the delete's transaction
// (docs/adr/07-register-the-teardown-collaborators-on-the-workspace-service.md).
// The policy reads the states from it, to hold changes back while their
// target branch is broken, and evaluates those changes again when a report
// finds the branch broken or good again
// (docs/adr/08-register-the-push-collaborators-on-the-ref-writer.md).
//
// Tests change the component's dependencies with AdjustBranchHealth.
func composeBranchHealth(c *Composition) {
	comp := &branchhealth.Component{}
	c.branchHealth = comp
	c.AddSchemaStep(branchhealth.SchemaStep)
	c.AddSchemaStep(branchhealth.StatesStep)
	c.policy.RegisterBranchStates(comp)
	for _, r := range comp.Routes() {
		c.AddRoute(r)
	}
	c.workspaces.Teardown().RegisterRemover(comp.WorkspaceDeleted)
	c.AddStartHook(branchHealthHook, func(_ context.Context, rt *Runtime) error {
		git := gitFor(c.env)
		d := branchhealth.Deps{
			Store: rt.Store, Workspaces: branchHealthWorkspaces{}, Changes: c.changes, Events: c.events, Now: rt.Now,
			Changed: c.policy.ReevaluateBranch,
			Repos: func(ctx context.Context, slug string) (*gitrepo.Repo, error) {
				return git.Open(ctx, c.workspaces.RepoPath(slug))
			},
		}
		for _, adjust := range c.branchHealthAdjusters {
			adjust(&d)
		}
		comp.Bind(d)
		return nil
	})
}

// branchHealthWorkspaces reads the workspace records for the component.
type branchHealthWorkspaces struct{}

func (branchHealthWorkspaces) Workspace(ctx context.Context, q policy.Querier, slug string) (branchhealth.Workspace, bool, error) {
	w, found, err := workspace.BySlug(ctx, q, slug)
	if err != nil || !found {
		return branchhealth.Workspace{}, found, err
	}
	out := branchhealth.Workspace{Fork: w.Kind == access.KindFork, Ready: workspace.RequireReady(w), Readable: workspace.RequireReadable(w)}
	if w.DefaultBranch != nil {
		out.DefaultBranch = *w.DefaultBranch
	}
	return out, true, nil
}

// AdjustBranchHealth adds fn to the functions that change the component's
// dependencies after the start hook has built them and before it binds
// them, in the order they were added.
func (c *Composition) AdjustBranchHealth(fn func(*branchhealth.Deps)) {
	c.branchHealthAdjusters = append(c.branchHealthAdjusters, fn)
}
