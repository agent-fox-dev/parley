package hub

import (
	"context"
	"errors"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/land"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// policyHook is the name of the start hook that binds the policy
// component.
const policyHook = "policy"

// composePolicy adds the landing policy: the schema of the policy
// revisions, of the verdicts and check results it counts and of the review
// requests it wrote, the policy
// routes and the routes of the verdicts and check results, whose scope,
// binding and access the shared checks decide, and the component, bound in
// a start hook to the store, to the workspace records, to the users of the
// identity records and the assignments of agents, to the event component,
// to the change component, to the workspaces' repositories, to the setting
// that lets authors land their changes, to the access rule's readable sets,
// to the hub's clock and to its logger. Its evidence source is its own
// facts, the verdicts and check results it records, registered in place of
// the one that reads none; tests register their own on the instance after
// it.
//
// It comes before the change component's part, so that the component is
// bound before the change component's own start hooks record versions,
// which ask the landing evaluator composePolicyEvaluation registers once
// the change and land components exist.
//
// The teardown of a workspace deletes its policy revisions, verdicts, check
// results and records of review requests in the delete's transaction
// (docs/adr/07-register-the-teardown-collaborators-on-the-workspace-service.md).
//
// The component exists from the composition on (Policy); tests change its
// dependencies with AdjustPolicy.
func composePolicy(c *Composition) {
	comp := &policy.Component{}
	c.policy = comp
	c.AddSchemaStep(policy.SchemaStep)
	c.AddSchemaStep(policy.ReviewStep)
	c.AddSchemaStep(policy.ReviewRequestsStep)
	c.AddSchemaStep(policy.EscalationStep)
	c.AddSchemaStep(policy.ReviewerStep)
	c.AddSchemaStep(policy.VerdictKindStep)
	comp.RegisterEvidence(comp.Facts())
	for _, r := range comp.Routes() {
		c.AddRoute(r)
	}
	c.workspaces.Teardown().RegisterRemover(comp.WorkspaceDeleted)
	c.AddStartHook(policyHook, func(_ context.Context, rt *Runtime) error {
		git := gitFor(c.env)
		d := policy.Deps{
			Store: rt.Store, Workspaces: policyWorkspaces{}, Users: policyUsers{q: rt.Store.Main()},
			Events: c.events, Changes: c.changes,
			Repos: func(ctx context.Context, slug string) (*gitrepo.Repo, error) {
				return git.Open(ctx, c.workspaces.RepoPath(slug))
			},
			LandByAuthor: func(ctx context.Context, q policy.Querier, slug string) (bool, error) {
				w, _, err := landWorkspaces{c.workspaces.Settings()}.Workspace(ctx, q, slug)
				return w.ByAuthor, err
			},
			LandOf: func(ctx context.Context, q policy.Querier, slug, id string, number int64) (policy.LandedVersion, error) {
				a, covered, err := land.Covering(ctx, q, slug, id, number)
				if err != nil {
					return policy.LandedVersion{}, err
				}
				out := policy.LandedVersion{Version: covered.Version, By: policy.Writer(a.RequestedBy)}
				if a.Override != nil {
					out.Override = &a.Override.Reason
				}
				return out, nil
			},
			Readable: c.access.Readable, Now: rt.Now, Logger: rt.Logger,
		}
		for _, adjust := range c.policyAdjusters {
			adjust(&d)
		}
		comp.Bind(d)
		return nil
	})
}

// composePolicyEvaluation registers the policy's evaluation where the
// landing of a change is decided, in place of the defaults that let every
// change land: as the change component's landing evaluator, asked for
// every new version, retarget, move between draft and open and restore,
// and as the land component's policy gate. Tests register their own on
// the instances after it.
//
// It also adds, after the mergeability observer, the version observer of the
// obligations, whose confirmations end with the code they saw, and the one that
// carries a version's verdicts to a new version patch-equivalent to it; the
// change component tells it after the version's landing is stored, and it
// evaluates the landing again when it carried any. The obligations' second
// one comes after both and evaluates what the first changed. And it registers the
// expanders of the change read's include names approvals and checks: the
// verdicts on the current version and the results that apply to it.
//
// Last it adds the policy's pass over a workspace's draft and open changes
// to the access service's assignment observers
// (docs/adr/08-register-the-push-collaborators-on-the-ref-writer.md): a
// requirement's agents take their status from the agents assigned to the
// workspace, so the landings are evaluated again in the transaction that
// stores or removes an assignment, the delete of an agent included. It is
// added here and not with the policy's own part because the pass stores
// landings through the change component, which exists only from here on.
//
// It registers the policy as the change component's landing observer too,
// so that the agents a landing waits for are asked whoever stores it: the
// change component tells it of the landings it derives itself and of those
// the policy's own re-evaluations store. And it registers it as the next
// mover, which derives the member next of every change object answered.
func composePolicyEvaluation(c *Composition) {
	c.changes.RegisterLandingEvaluator(c.policy)
	c.changes.AddVersionObserver(c.obligations.VersionObserver())
	c.changes.AddVersionObserver(c.policy.VersionObserver())
	c.changes.AddVersionObserver(c.obligations.VersionEvaluator())
	c.changes.RegisterExpander("approvals", c.policy.ExpandApprovals)
	c.changes.RegisterExpander("checks", c.policy.ExpandChecks)
	c.land.RegisterGate(policyGate{c.policy})
	c.access.AddAssignmentObserver(c.policy.ReevaluateWorkspace)
	c.changes.RegisterLandingObserver(c.policy.LandingObserver())
	c.changes.RegisterNextMover(c.policy)
}

// policyGate is the policy gate of the lands: the version the attempt
// lands judged by JudgeVersion, which reads the change in the transaction
// it judges in. A land of the change's current version stores the landing
// and announces the change when it is landable; one of an older version,
// as a land whose change moved on since it was asked, evaluates that
// version's commits and stores nothing. A change that closed since is the
// gate's error.
type policyGate struct{ policy *policy.Component }

func (g policyGate) Evaluate(ctx context.Context, in land.GateInput) (land.GateAnswer, error) {
	res, rev, err := g.policy.JudgeVersion(ctx, in.Workspace, in.Change.Number, in.Version, in.Base, in.Head, in.Below...)
	if err != nil {
		return land.GateAnswer{}, err
	}
	l, err := res.Landing()
	if err != nil {
		return land.GateAnswer{}, err
	}
	return land.GateAnswer{Status: l.Status, Reason: l.Reason, Requirements: l.Requirements, Paused: l.Paused, Revision: rev}, nil
}

// policyWorkspaces reads the workspace records for the policy component.
type policyWorkspaces struct{}

func (policyWorkspaces) Workspace(ctx context.Context, q policy.Querier, slug string) (policy.Workspace, bool, error) {
	w, found, err := workspace.BySlug(ctx, q, slug)
	if err != nil || !found {
		return policy.Workspace{}, found, err
	}
	out := policy.Workspace{Kind: w.Kind, Status: string(w.Status)}
	if w.DefaultBranch != nil {
		out.DefaultBranch = *w.DefaultBranch
	}
	return out, true, nil
}

// policyUsers answers what a policy document's validation asks about the
// users it names, from the identity records and the assignments of agents
// to workspaces: the kind of the user with that username, which says it
// exists, whatever its status, since disabling or deleting a user later
// does not invalidate the document either, and whether it is an agent
// assigned to a workspace. Every lookup is by username alone, never by id
// or e-mail, so that a reader trying out a candidate document cannot probe
// the hub's e-mails and ids through it.
type policyUsers struct{ q access.Querier }

func (u policyUsers) UserKind(ctx context.Context, username string) (string, error) {
	user, err := identity.UserByUsername(ctx, u.q, username)
	if errors.Is(err, identity.ErrNotFound) {
		return "", nil
	}
	return user.Kind, err
}

func (u policyUsers) AssignedAgent(ctx context.Context, slug, username string) (bool, error) {
	_, assigned, err := access.AssignedAgent(ctx, u.q, slug, username)
	return assigned, err
}

// Policy returns the hub's policy component, which serves once its start
// hook has run.
func (c *Composition) Policy() *policy.Component { return c.policy }

// AdjustPolicy adds fn to the functions that change the policy component's
// dependencies after the start hook has built them and before it binds
// them, in the order they were added.
func (c *Composition) AdjustPolicy(fn func(*policy.Deps)) {
	c.policyAdjusters = append(c.policyAdjusters, fn)
}
