package branchhealth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
)

// eventCheck is the type of the event a report writes.
const eventCheck = "parley.branch.check"

// Routes are the component's routes. Reporting needs the scope a runner's
// token holds for the checks of a change, and write access. No pattern is
// in the contributor table of internal/access: a token bound to a task
// fork says nothing of the parent's branches and learns nothing of them.
func (c *Component) Routes() []server.Route {
	read := map[string]string{access.MarkNeed: string(access.NeedRead)}
	return []server.Route{{
		Method: http.MethodPut, Pattern: "/workspaces/:slug/commits/:sha/checks/:name", Scope: "checks:write",
		Marks: map[string]string{access.MarkNeed: string(access.NeedWrite)}, Handler: c.putCheck,
	}, {
		Method: http.MethodGet, Pattern: "/workspaces/:slug/commits/:sha/checks", Scope: "changes:read",
		Marks: read, Handler: c.getChecks,
	}, {
		Method: http.MethodGet, Pattern: "/workspaces/:slug/branch-health", Scope: "changes:read",
		Marks: read, Handler: c.getHealth,
	}}
}

// checkResult is a result as the routes answer it: details is the object
// the runner reported, null when it reported none.
type checkResult struct {
	Branch     string          `json:"branch"`
	SHA        string          `json:"sha"`
	Name       string          `json:"name"`
	Status     string          `json:"status"`
	Summary    string          `json:"summary"`
	URL        *string         `json:"url"`
	Details    json.RawMessage `json:"details"`
	ReportedBy policy.Writer   `json:"reported_by"`
	UpdatedAt  timefmt.Time    `json:"updated_at"`
}

// resultOf is s as the routes answer it.
func resultOf(s stored) checkResult {
	return checkResult{
		Branch: s.Branch, SHA: s.SHA, Name: s.Name, Status: s.Status, Summary: s.Summary, URL: s.URL, Details: s.Details,
		ReportedBy: s.By, UpdatedAt: timefmt.Time(s.UpdatedAt),
	}
}

// commitID is the commit id the request names, which must be a full one:
// a runner that reports an abbreviated id may name another commit later.
func commitID(r *http.Request) (string, error) {
	sha := server.Param(r, "sha")
	if !gitrepo.IsCommitID(sha) {
		return "", server.InvalidRequest(fmt.Sprintf("%q is no full commit id of 40 lower-case hexadecimal digits", sha))
	}
	return sha, nil
}

// putCheck stores the result of the check :name on the commit :sha of a
// branch and answers it, 200 for a first report as for one that replaces
// the last. The refusals come in this order: a task fork, which has no
// policy and so no rule its results could tell about; an id, a name or a
// body that is not valid; a workspace that is archived or not ready; a
// branch, a commit or a commit on the branch that is not there. What the
// branch holds is read from git before the store's transaction is open,
// since git must not hold the write lock; the result and its events are
// written in one transaction.
func (c *Component) putCheck(w http.ResponseWriter, r *http.Request) error {
	ctx, slug, name := r.Context(), server.Param(r, "slug"), server.Param(r, "name")
	if d, _ := access.DecisionOf(r); d.Record.Kind == access.KindFork {
		return server.NotSupportedOnFork(fmt.Sprintf("workspace %q is a task fork, which has no rules for after landing; report on its parent", slug))
	}
	sha, err := commitID(r)
	if err != nil {
		return err
	}
	if err := policy.ValidCheckName(name); err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err := server.DecodeJSON(r, &body); err != nil {
		return err
	}
	report, err := policy.ReadCheckReport(body, "branch")
	if err != nil {
		return err
	}
	var branch string
	if raw, given := body["branch"]; given && (json.Unmarshal(raw, &branch) != nil || branch == "") {
		return server.InvalidRequest("branch must be the name of a branch")
	}
	p, ok := identity.PrincipalOf(ctx)
	if !ok {
		return errors.New("a check report was reached without a caller")
	}
	ws, err := c.ready(ctx, c.deps.Store.Main(), slug)
	if err != nil {
		return err
	}
	if branch == "" {
		branch = ws.DefaultBranch
	}
	if err := c.onBranch(ctx, slug, branch, sha); err != nil {
		return err
	}
	s := stored{Workspace: slug, Branch: branch, Name: name, SHA: sha, CheckReport: report, By: policy.WriterOf(p), UpdatedAt: c.deps.Now()}
	if err := c.report(ctx, s); err != nil {
		return err
	}
	server.WriteJSON(w, http.StatusOK, resultOf(s))
	return nil
}

// ready is the workspace slug, read through q, or the refusal of a route
// that needs its repository.
func (c *Component) ready(ctx context.Context, q policy.Querier, slug string) (Workspace, error) {
	ws, found, err := c.deps.Workspaces.Workspace(ctx, q, slug)
	switch {
	case err != nil:
		return Workspace{}, err
	case !found:
		return Workspace{}, server.NotFound("workspace not found")
	}
	return ws, ws.Ready
}

// onBranch refuses with 404 ref_not_found a branch that does not exist, a
// commit the repository does not have and one that is neither the branch's
// head nor one of its ancestors.
func (c *Component) onBranch(ctx context.Context, slug, branch, sha string) error {
	absent := func(format string, args ...any) error {
		return server.NewError("ref_not_found", http.StatusNotFound, fmt.Sprintf(format, args...))
	}
	repo, err := c.deps.Repos(ctx, slug)
	if err != nil {
		return err
	}
	head, found, err := repo.ResolveBranch(ctx, branch)
	if err != nil {
		return err
	}
	if !found {
		return absent("%s has no branch %q", slug, branch)
	}
	switch object, err := repo.ObjectInfo(ctx, sha); {
	case errors.Is(err, gitrepo.ErrNotFound), err == nil && object.Type != gitrepo.ObjectCommit:
		return absent("%s has no commit %s", slug, sha)
	case err != nil:
		return err
	}
	on, err := repo.IsAncestor(ctx, sha, head)
	if err != nil {
		return err
	}
	if !on {
		return absent("the commit %s is not on the branch %q", sha, branch)
	}
	return nil
}

// report stores s with its event in one transaction.
func (c *Component) report(ctx context.Context, s stored) error {
	return c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		// The workspace may have been archived or deleted since git was
		// asked.
		if _, err := c.ready(ctx, tx, s.Workspace); err != nil {
			return err
		}
		if err := put(ctx, tx, s); err != nil {
			return err
		}
		if err := prune(ctx, tx, s.Workspace, s.Branch, s.Name, nil); err != nil {
			return err
		}
		_, err := c.deps.Events.Emit(ctx, tx, event.Input{
			Type: eventCheck, Workspace: &s.Workspace, ActorType: s.By.ActorType, ActorID: s.By.ActorID,
			ResourceType: "branch", ResourceID: s.Branch,
			Metadata: map[string]any{"branch": s.Branch, "sha": s.SHA, "name": s.Name, "status": s.Status},
		})
		return err
	})
}

// checkPosition is a result's place in the list of a commit.
type checkPosition struct{ Branch, Name string }

// getChecks answers the results on the commit :sha by branch and name,
// those of one branch with the parameter branch. A commit without results,
// also one the repository does not have, has an empty list: a result
// outlives the commit when the branch is moved.
func (c *Component) getChecks(w http.ResponseWriter, r *http.Request) error {
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	sha, err := commitID(r)
	if err != nil {
		return err
	}
	var after checkPosition
	more, err := page.After(&after)
	if err != nil {
		return err
	}
	results, err := onCommit(r.Context(), c.deps.Store.Main(), server.Param(r, "slug"), sha, r.URL.Query().Get("branch"))
	if err != nil {
		return err
	}
	if more {
		results = results[sort.Search(len(results), func(i int) bool {
			s := results[i]
			return s.Branch > after.Branch || s.Branch == after.Branch && s.Name > after.Name
		}):]
	}
	items := make([]checkResult, 0, len(results))
	for _, s := range results {
		items = append(items, resultOf(s))
	}
	return server.WritePage(w, page, items, func(r checkResult) any { return checkPosition{r.Branch, r.Name} })
}

// getHealth answers the states of the branches of a workspace, one per
// branch and rule for after landing that is about it, by branch and the
// rule's place in the policy, those of one branch with the parameter
// branch. Only the states of the page are computed.
func (c *Component) getHealth(w http.ResponseWriter, r *http.Request) error {
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	var after place
	more, err := page.After(&after)
	if err != nil {
		return err
	}
	ctx, slug, q := r.Context(), server.Param(r, "slug"), c.deps.Store.Main()
	s, err := c.survey(ctx, q, slug, r.URL.Query().Get("branch"))
	if err != nil {
		return err
	}
	places := s.places
	if more {
		places = places[sort.Search(len(places), func(i int) bool {
			return places[i].Branch > after.Branch || places[i].Branch == after.Branch && places[i].Index > after.Index
		}):]
	}
	places = places[:min(len(places), page.Limit+1)]
	states, err := c.states(ctx, q, slug, s, places)
	if err != nil {
		return err
	}
	items := make([]placed, 0, len(states))
	for i, st := range states {
		items = append(items, placed{st, places[i]})
	}
	return server.WritePage(w, page, items, func(p placed) any { return p.at })
}

// placed is a state with its place in the list, which the cursor after it
// names and the answer does not show.
type placed struct {
	State
	at place
}
