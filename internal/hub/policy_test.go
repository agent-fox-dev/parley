package hub_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/fork"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// policyWorld is a hub whose workspaces have repositories, so that changes
// are opened, evaluated against a landing policy and landed on it: the user
// owner, a member of the org acme, with the API key ownerKey, who owns
// every workspace the world adds. The mergeability checks of the changes
// are not spaced.
type policyWorld struct {
	*hubtest.Hub
	changes    *change.Component
	workspaces *workspace.Service
	policy     *policy.Component
	events     *event.Component

	org, owner, ownerKey string
	// base is, by the slug of each repository added, the commit its main
	// was at when it was added.
	base map[string]string
}

// newPolicyWorld starts the world, with no workspace yet.
func newPolicyWorld(t *testing.T) *policyWorld {
	t.Helper()
	w := &policyWorld{base: map[string]string{}}
	w.Hub = hubtest.StartWith(t, hubtest.Config{TOML: "[changes]\nmergeable_debounce = \"0s\"\n", Compose: func(c *hub.Composition) {
		w.changes, w.workspaces, w.policy, w.events = c.Changes(), c.Workspaces(), c.Policy(), c.Events()
	}})
	w.owner = w.CreateUser(t, "owner")
	w.ownerKey = w.IssueKey(t, w.owner)
	w.org = w.CreateOrg(t, "acme")
	w.AddMember(t, w.org, w.owner)
	return w
}

// commitFiles writes to the repository at dir a commit on top of from (a
// commit id or a branch), or a root commit for from "", that sets each
// file of files to its content, points branch at it and returns its id.
func commitFiles(t *testing.T, dir, branch, from string, files map[string]string) string {
	t.Helper()
	data := func(s string) string { return "data " + strconv.Itoa(len(s)) + "\n" + s + "\n" }
	var s strings.Builder
	s.WriteString("commit refs/heads/" + branch + "\ncommitter T <t@example.invalid> 1700000000 +0000\n" + data(branch))
	if from != "" {
		s.WriteString("from " + from + "\n")
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		s.WriteString("M 100644 inline " + path + "\n" + data(files[path]))
	}
	if _, err := gitrepotest.Run(dir, s.String()+"\n", "fast-import", "--quiet", "--force"); err != nil {
		t.Fatal(err)
	}
	return gitrepotest.Refs(t, dir, "refs/heads/")[branch]
}

// readyRepository is the record of the ready repository workspace slug of
// the owner and the org, whose main is at head, created now.
func readyRepository(slug, owner, org, head string) workspace.Workspace {
	now := time.Now().UTC()
	return workspace.Workspace{
		Slug: slug, Kind: access.KindRepository, Mode: workspace.ModeStandard,
		GitURL: new("https://origin.test/" + slug + ".git"), DefaultBranch: new("main"), OwnerID: owner, OrgID: org,
		Status: workspace.StatusReady, DisplayName: slug, HeadSHA: &head,
		CreatedAt: now, UpdatedAt: now, InstanceID: workspace.NewInstanceID(),
	}
}

// repository adds the owner's ready repository workspace slug of the org
// acme, whose main holds one commit with a.txt and whose changes are never
// restacked automatically, so that nothing but the test moves a change's
// branch.
func (w *policyWorld) repository(t *testing.T, slug string) {
	t.Helper()
	ctx, dir := context.Background(), w.workspaces.RepoPath(slug)
	gitrepotest.InitBare(t, dir, "main")
	head := commitFiles(t, dir, "main", "", map[string]string{"a.txt": "a\n"})
	rec := readyRepository(slug, w.owner, w.org, head)
	rec.Settings = map[string]json.RawMessage{"changes.auto_restack": json.RawMessage("false")}
	if err := w.Store.Tx(ctx, func(tx *sql.Tx) error { return workspace.Insert(ctx, tx, rec) }); err != nil {
		t.Fatal(err)
	}
	w.base[slug] = head
}

// fork adds the owner's ready task fork slug of the repository parent, made
// from the commit parent was added with.
func (w *policyWorld) fork(t *testing.T, slug, parent string) {
	t.Helper()
	ctx, now, dir := context.Background(), time.Now().UTC(), w.workspaces.RepoPath(slug)
	f := fork.Fork{Workspace: workspace.Workspace{
		Slug: slug, Kind: access.KindFork, Mode: workspace.ModeStandard, DefaultBranch: new("main"),
		OwnerID: w.owner, OrgID: w.org, Status: workspace.StatusReady, DisplayName: slug,
		ParentSlug: &parent, ForkPoint: &workspace.ForkPoint{Ref: "main", SHA: w.base[parent]},
		ExpiresAt: new(now.Add(7 * 24 * time.Hour)), AutoChange: new(false),
		CreatedAt: now, UpdatedAt: now, InstanceID: workspace.NewInstanceID(),
	}}
	if err := (gitrepo.Git{}).CreateFork(ctx, w.workspaces.RepoPath(parent), dir); err != nil {
		t.Fatal(err)
	}
	if err := w.Store.Tx(ctx, func(tx *sql.Tx) error { return fork.Insert(ctx, tx, f) }); err != nil {
		t.Fatal(err)
	}
	w.base[slug] = w.base[parent]
}

// open opens, through the change component, by the owner, a change of the
// workspace target from a new branch of the workspace source (the target
// itself or a task fork of it), made on the commit the target was added
// with, that sets each file of files; adjust is run on the input, so that
// a test may open a draft. It returns the change's number.
func (w *policyWorld) open(t *testing.T, target, source, branch string, files map[string]string, adjust ...func(*change.OpenInput)) int64 {
	t.Helper()
	commitFiles(t, w.workspaces.RepoPath(source), branch, w.base[target], files)
	in := change.OpenInput{Workspace: target, SourceWorkspace: source, SourceBranch: branch, Intent: new("why"), Kind: change.KindRef,
		Caller: change.Caller{UserID: w.owner, Username: "owner", Credential: change.Credential{Type: change.CredentialAPIKey, ID: "k1"}}}
	for _, fn := range adjust {
		fn(&in)
	}
	var ch change.Change
	ctx := context.Background()
	if err := w.Store.Tx(ctx, func(tx *sql.Tx) (err error) {
		ch, err = w.changes.Open(ctx, tx, in)
		return err
	}); err != nil {
		t.Fatalf("open %s of %s into %s: %v", branch, source, target, err)
	}
	return ch.Number
}

// asDraft opens a change as a draft.
func asDraft(in *change.OpenInput) { in.Draft = true }

// checked waits until the mergeability check of the change number of the
// workspace slug has computed its mergeable; until another
// trigger nothing but a request writes the change again.
func (w *policyWorld) checked(t *testing.T, slug string, number int64) {
	t.Helper()
	hubtest.Eventually(t, "the mergeable of "+change.Ref(slug, number)+" is computed", func() bool {
		ch, err := w.changes.ReadChange(context.Background(), nil, slug, number)
		if err != nil {
			t.Fatalf("read %s: %v", change.Ref(slug, number), err)
		}
		return ch.Mergeable != change.MergeableUnknown
	})
}

// agent creates the agent username, managed by the user manager, and
// returns its id and a token of it that reads changes and gives verdicts.
// It is assigned to no workspace.
func (w *policyWorld) agent(t *testing.T, manager, username string) (id, token string) {
	t.Helper()
	id = w.CreateAgent(t, manager, username)
	return id, w.IssuePAT(t, identity.PATSpec{UserID: id, Permissions: []string{"changes:read", "changes:approve"}})
}

// agentsPath is the route of the assignment of the agent username to the
// workspace slug.
func agentsPath(slug, username string) string {
	return "/api/v1/workspaces/" + slug + "/agents/" + username
}

// assign assigns the agent username to the workspace slug through the
// route, as the owner, and returns the answer's status and body: 201 for
// an assignment it stored, 200 for one that was there.
func (w *policyWorld) assign(t *testing.T, slug, username string) (int, []byte) {
	t.Helper()
	return w.Call(t, http.MethodPut, agentsPath(slug, username), w.ownerKey, nil)
}

// assigned is assign that fails the test unless the assignment was stored.
func (w *policyWorld) assigned(t *testing.T, slug, username string) {
	t.Helper()
	if status, body := w.assign(t, slug, username); status != http.StatusCreated {
		t.Fatalf("PUT %s = %d %s, want 201", agentsPath(slug, username), status, body)
	}
}

// setPolicy replaces the policy of the workspace slug with doc through the
// route, as the owner.
func (w *policyWorld) setPolicy(t *testing.T, slug, doc string) {
	t.Helper()
	if status, body := w.Call(t, http.MethodPut, "/api/v1/workspaces/"+slug+"/policy", w.ownerKey, doc); status != http.StatusOK {
		t.Fatalf("PUT the policy of %s = %d %s, want 200", slug, status, body)
	}
}

// changePath is the route of the change number of the workspace slug.
func changePath(slug string, number int64) string {
	return "/api/v1/workspaces/" + slug + "/changes/" + strconv.FormatInt(number, 10)
}

// verdict gives the verdict ("approve" or "reject") on the current version
// of the change number of the workspace slug with credential, and fails
// the test unless it is recorded.
func (w *policyWorld) verdict(t *testing.T, slug string, number int64, credential, verdict string) {
	t.Helper()
	status, body := w.Call(t, http.MethodPost, changePath(slug, number)+"/approvals", credential, map[string]any{"verdict": verdict})
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("%s of %s = %d %s, want 201 or 200", verdict, change.Ref(slug, number), status, body)
	}
}

// read is the change number of the workspace slug as GET answers it to the
// owner.
func (w *policyWorld) read(t *testing.T, slug string, number int64) map[string]any {
	t.Helper()
	status, body := w.Call(t, http.MethodGet, changePath(slug, number), w.ownerKey, nil)
	var ch map[string]any
	if status != http.StatusOK || json.Unmarshal(body, &ch) != nil {
		t.Fatalf("GET %s = %d %s, want the change", change.Ref(slug, number), status, body)
	}
	return ch
}

// landing is the landing of the change number of the workspace slug as GET
// answers it.
func (w *policyWorld) landing(t *testing.T, slug string, number int64) map[string]any {
	t.Helper()
	l, ok := w.read(t, slug, number)["landing"].(map[string]any)
	if !ok {
		t.Fatalf("%s is answered without a landing", change.Ref(slug, number))
	}
	return l
}

// agentsOf are the agents of the requirement of rule in the landing l, as
// the landing shows them, nil when it has no such requirement.
func agentsOf(l map[string]any, rule string) any {
	reqs, _ := l["requirements"].([]any)
	for _, r := range reqs {
		if req, _ := r.(map[string]any); req["rule"] == rule {
			return req["agents"]
		}
	}
	return nil
}

// agentEntries are agents with their status, in the requirement's order,
// as a landing shows them: pairs of a username and a status.
func agentEntries(pairs ...string) []any {
	out := []any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, map[string]any{"username": pairs[i], "status": pairs[i+1]})
	}
	return out
}

// wantLanding reports an error unless the landing of the change number of
// the workspace slug has status and shows, in the requirement of rule, the
// agents of pairs (see agentEntries).
func (w *policyWorld) wantLanding(t *testing.T, when, slug string, number int64, status, rule string, pairs ...string) {
	t.Helper()
	l := w.landing(t, slug, number)
	if got := agentsOf(l, rule); l["status"] != status || !reflect.DeepEqual(got, agentEntries(pairs...)) {
		t.Errorf("%s, %s: landing %v, want %s with the agents %v of %s", when, change.Ref(slug, number), l, status, pairs, rule)
	}
}

// land sends the land request of the change number of the workspace slug
// with credential and body (nil for none) and returns the status and the
// decoded answer.
func (w *policyWorld) land(t *testing.T, slug string, number int64, credential string, body any) (int, map[string]any) {
	t.Helper()
	status, raw := w.Call(t, http.MethodPost, changePath(slug, number)+"/land", credential, body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("POST land of %s answered %d %q: %v", change.Ref(slug, number), status, raw, err)
	}
	return status, out
}

// updatedAt is the stored instant of the last write to the change number
// of the workspace slug, in nanoseconds.
func (w *policyWorld) updatedAt(t *testing.T, slug string, number int64) int64 {
	t.Helper()
	var at int64
	if err := w.Store.Main().QueryRow(`SELECT updated_at FROM changes WHERE workspace_slug = ? AND number = ?`, slug, number).Scan(&at); err != nil {
		t.Fatalf("read updated_at of %s: %v", change.Ref(slug, number), err)
	}
	return at
}

// eventsOf are the hub events of the type typ, oldest first.
func (w *policyWorld) eventsOf(t *testing.T, typ string) []event.Record {
	t.Helper()
	recs, _, err := w.events.ReadAfter(context.Background(), 0, 100000)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Record
	for _, r := range recs {
		if r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

// readyEvents is the number of parley.change.ready events written for the
// change number of the workspace slug.
func (w *policyWorld) readyEvents(t *testing.T, slug string, number int64) int {
	t.Helper()
	n := 0
	for _, r := range w.eventsOf(t, change.EventReady) {
		if r.ResourceID == strconv.FormatInt(number, 10) && r.Workspace != nil && *r.Workspace == slug {
			n++
		}
	}
	return n
}

// watchedEvidence is the hub's own evidence source, which notes the number
// of each change it is asked about and fails for the change fail.
type watchedEvidence struct {
	inner policy.Evidence
	mu    sync.Mutex
	fail  int64
	asked []int64
}

func (e *watchedEvidence) Evidence(ctx context.Context, q policy.Querier, in policy.EvidenceQuery) (policy.EvidenceAnswer, error) {
	e.mu.Lock()
	e.asked = append(e.asked, in.Number)
	fail := e.fail
	e.mu.Unlock()
	if in.Number == fail {
		return policy.EvidenceAnswer{}, errors.New("the evidence cannot be read")
	}
	return e.inner.Evidence(ctx, q, in)
}

// watch installs, in place of the hub's evidence source, one that reads as
// it does, notes what it is asked and fails for the change fail, 0 for
// none.
func (w *policyWorld) watch(fail int64) *watchedEvidence {
	e := &watchedEvidence{inner: w.policy.Facts(), fail: fail}
	w.policy.RegisterEvidence(e)
	return e
}

// numbers are the changes the source was asked about, in order.
func (e *watchedEvidence) numbers() []int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.asked)
}

// deployNeedsSec is a policy whose rule deploy needs the agent sec.
const deployNeedsSec = `{"rules": [{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["sec"]}}]}`

func TestPolicy_RemovingAnAssignmentEvaluatesTheWorkspacesChangesAgainAndKeepsThePolicy(t *testing.T) {
	t.Parallel()
	w := newPolicyWorld(t)
	w.repository(t, "demo")
	w.fork(t, "demo--t1", "demo")
	_, sec := w.agent(t, w.owner, "sec")
	w.assigned(t, "demo", "sec")
	w.setPolicy(t, "demo", deployNeedsSec)

	// One change lands on the agent's approval before the others exist.
	landed := w.open(t, "demo", "demo", "done", map[string]string{"deploy/done": "done\n"})
	w.checked(t, "demo", landed)
	w.verdict(t, "demo", landed, sec, "approve")
	if status, a := w.land(t, "demo", landed, w.ownerKey, nil); status != http.StatusOK || a["status"] != "landed" {
		t.Fatalf("land of the approved change = %d %v, want 200 landed", status, a)
	}

	forked := w.open(t, "demo", "demo--t1", "forked", map[string]string{"deploy/forked": "forked\n"})
	own := w.open(t, "demo", "demo", "own", map[string]string{"deploy/own": "own\n"})
	draft := w.open(t, "demo", "demo", "draft", map[string]string{"deploy/draft": "draft\n"}, asDraft)
	for _, n := range []int64{forked, own, draft} {
		w.checked(t, "demo", n)
		w.verdict(t, "demo", n, sec, "approve")
	}
	w.wantLanding(t, "before", "demo", forked, change.LandingReady, "deploy", "sec", "approved")
	w.wantLanding(t, "before", "demo", own, change.LandingReady, "deploy", "sec", "approved")
	w.wantLanding(t, "before", "demo", draft, change.LandingBlocked, "deploy", "sec", "approved")
	closed := w.landing(t, "demo", landed)
	_, policyBefore := w.Call(t, http.MethodGet, "/api/v1/workspaces/demo/policy", w.ownerKey, nil)
	updates := len(w.eventsOf(t, "parley.policy.update"))
	seen := w.watch(0)

	if status, body := w.Call(t, http.MethodDelete, agentsPath("demo", "sec"), w.ownerKey, nil); status != http.StatusNoContent {
		t.Fatalf("DELETE the assignment of sec = %d %s, want 204", status, body)
	}

	w.wantLanding(t, "after", "demo", forked, change.LandingPending, "deploy", "sec", "pending")
	w.wantLanding(t, "after", "demo", own, change.LandingPending, "deploy", "sec", "pending")
	w.wantLanding(t, "after", "demo", draft, change.LandingBlocked, "deploy", "sec", "pending")
	if got := seen.numbers(); !slices.Equal(got, []int64{forked, own, draft}) {
		t.Errorf("the removal evaluated the changes %v, want %v in that order", got, []int64{forked, own, draft})
	}
	if got := w.landing(t, "demo", landed); !reflect.DeepEqual(got, closed) {
		t.Errorf("the landing of the landed change is %v, was %v", got, closed)
	}
	status, policyAfter := w.Call(t, http.MethodGet, "/api/v1/workspaces/demo/policy", w.ownerKey, nil)
	if status != http.StatusOK || !bytes.Equal(policyAfter, policyBefore) || !bytes.Contains(policyAfter, []byte(`"agents":["sec"]`)) {
		t.Errorf("GET the policy = %d %s, want it as before, naming sec: %s", status, policyAfter, policyBefore)
	}
	if got := len(w.eventsOf(t, "parley.policy.update")); got != updates {
		t.Errorf("%d parley.policy.update events, want the %d of before", got, updates)
	}
}

// An owner shuts a reviewer out of an archived workspace too, and the
// changes that were open when it was archived wait for the agent again.
func TestPolicy_RemovingAnAssignmentOnAnArchivedWorkspaceEvaluatesItsChangesAgain(t *testing.T) {
	t.Parallel()
	w := newPolicyWorld(t)
	w.repository(t, "demo")
	_, sec := w.agent(t, w.owner, "sec")
	w.assigned(t, "demo", "sec")
	w.setPolicy(t, "demo", deployNeedsSec)
	n := w.open(t, "demo", "demo", "work", map[string]string{"deploy/work": "work\n"})
	w.checked(t, "demo", n)
	w.verdict(t, "demo", n, sec, "approve")
	w.wantLanding(t, "before", "demo", n, change.LandingReady, "deploy", "sec", "approved")
	if status, body := w.Call(t, http.MethodPost, "/api/v1/workspaces/demo/archive", w.ownerKey, nil); status != http.StatusOK {
		t.Fatalf("POST the archive of demo = %d %s, want 200", status, body)
	}

	if status, body := w.Call(t, http.MethodDelete, agentsPath("demo", "sec"), w.ownerKey, nil); status != http.StatusNoContent {
		t.Fatalf("DELETE the assignment of sec to the archived demo = %d %s, want 204", status, body)
	}

	w.wantLanding(t, "after", "demo", n, change.LandingPending, "deploy", "sec", "pending")
}

func TestPolicy_DeletingAnAgentEvaluatesTheChangesOfEveryWorkspaceItWasAssignedTo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// request is the delete: its path and its credential.
		request func(w *policyWorld, bossKey string) (path, credential string)
	}{
		{"by its manager", func(_ *policyWorld, bossKey string) (string, string) { return "/api/v1/user/agents/sec", bossKey }},
		{"by an admin", func(w *policyWorld, _ string) (string, string) { return "/api/v1/users/sec", w.Token }},
		{"with its manager", func(w *policyWorld, _ string) (string, string) { return "/api/v1/users/boss", w.Token }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newPolicyWorld(t)
			boss := w.CreateUser(t, "boss")
			_, sec := w.agent(t, boss, "sec")
			changes := map[string]int64{}
			for _, slug := range []string{"demo", "beta", "other"} {
				w.repository(t, slug)
				if slug != "other" {
					w.assigned(t, slug, "sec")
					w.setPolicy(t, slug, `{"default": {"agents": ["sec"]}}`)
				}
				n := w.open(t, slug, slug, "work", map[string]string{"work.txt": "work\n"})
				w.checked(t, slug, n)
				changes[slug] = n
			}
			for _, slug := range []string{"demo", "beta"} {
				w.verdict(t, slug, changes[slug], sec, "approve")
				w.wantLanding(t, "before", slug, changes[slug], change.LandingReady, "default", "sec", "approved")
			}
			untouched := w.updatedAt(t, "other", changes["other"])
			policies := map[string][]byte{}
			for _, slug := range []string{"demo", "beta"} {
				_, policies[slug] = w.Call(t, http.MethodGet, "/api/v1/workspaces/"+slug+"/policy", w.ownerKey, nil)
			}
			updates := len(w.eventsOf(t, "parley.policy.update"))

			path, credential := tc.request(w, w.IssueKey(t, boss))
			if status, body := w.Call(t, http.MethodDelete, path, credential, nil); status != http.StatusNoContent {
				t.Fatalf("DELETE %s = %d %s, want 204", path, status, body)
			}

			for _, slug := range []string{"demo", "beta"} {
				w.wantLanding(t, "after", slug, changes[slug], change.LandingPending, "default", "sec", "pending")
				status, after := w.Call(t, http.MethodGet, "/api/v1/workspaces/"+slug+"/policy", w.ownerKey, nil)
				if status != http.StatusOK || !bytes.Equal(after, policies[slug]) || !bytes.Contains(after, []byte(`"agents":["sec"]`)) {
					t.Errorf("GET the policy of %s = %d %s, want it as before, naming sec: %s", slug, status, after, policies[slug])
				}
			}
			if got := len(w.eventsOf(t, "parley.policy.update")); got != updates {
				t.Errorf("%d parley.policy.update events, want the %d of before", got, updates)
			}
			if got := w.updatedAt(t, "other", changes["other"]); got != untouched {
				t.Errorf("the change of a workspace sec was not assigned to was written: updated_at %d, was %d", got, untouched)
			}
		})
	}
}

func TestPolicy_AssigningAnAgentEvaluatesTheWorkspacesChangesAgainAndAnnouncesWhatBecomesReady(t *testing.T) {
	t.Parallel()
	w := newPolicyWorld(t)
	w.repository(t, "demo")
	_, sec := w.agent(t, w.owner, "sec")
	w.assigned(t, "demo", "sec")
	w.setPolicy(t, "demo", deployNeedsSec)
	n := w.open(t, "demo", "demo", "work", map[string]string{"deploy/work": "work\n"})
	w.checked(t, "demo", n)
	w.verdict(t, "demo", n, sec, "approve")
	if status, body := w.Call(t, http.MethodDelete, agentsPath("demo", "sec"), w.ownerKey, nil); status != http.StatusNoContent {
		t.Fatalf("DELETE the assignment of sec = %d %s, want 204", status, body)
	}
	w.wantLanding(t, "while sec is not assigned", "demo", n, change.LandingPending, "deploy", "sec", "pending")
	announced := w.readyEvents(t, "demo", n)

	if status, body := w.assign(t, "demo", "sec"); status != http.StatusCreated {
		t.Fatalf("PUT the assignment of sec = %d %s, want 201", status, body)
	}
	w.wantLanding(t, "once sec is assigned again", "demo", n, change.LandingReady, "deploy", "sec", "approved")
	if got := w.readyEvents(t, "demo", n); got != announced+1 {
		t.Errorf("%d parley.change.ready events of the change, want one more than the %d of before", got, announced)
	}

	written := w.updatedAt(t, "demo", n)
	if status, body := w.assign(t, "demo", "sec"); status != http.StatusOK {
		t.Fatalf("PUT the assignment of sec again = %d %s, want 200", status, body)
	}
	if got := w.updatedAt(t, "demo", n); got != written {
		t.Errorf("a repeated assignment wrote the change: updated_at %d, was %d", got, written)
	}
	if got := w.readyEvents(t, "demo", n); got != announced+1 {
		t.Errorf("%d parley.change.ready events of the change after a repeated assignment, want %d", got, announced+1)
	}
}

func TestPolicy_AssigningAnAgentAsksItOnceForTheChangeThatWaitsForIt(t *testing.T) {
	t.Parallel()
	w := newPolicyWorld(t)
	w.repository(t, "demo")
	secID, _ := w.agent(t, w.owner, "sec")
	w.assigned(t, "demo", "sec")
	w.setPolicy(t, "demo", deployNeedsSec)
	// unassigned removes the assignment of sec through the route.
	unassigned := func(t *testing.T) {
		t.Helper()
		if status, body := w.Call(t, http.MethodDelete, agentsPath("demo", "sec"), w.ownerKey, nil); status != http.StatusNoContent {
			t.Fatalf("DELETE the assignment of sec = %d %s, want 204", status, body)
		}
	}
	// asked is how many review requests ask sec for version 1 of the
	// change n.
	asked := func(t *testing.T, n int64) int {
		t.Helper()
		got := 0
		for _, r := range w.eventsOf(t, "parley.change.review_requested") {
			var meta map[string]any
			if err := json.Unmarshal(r.Metadata, &meta); err != nil {
				t.Fatalf("decode the metadata %s: %v", r.Metadata, err)
			}
			if r.Workspace != nil && *r.Workspace == "demo" && meta["number"] == float64(n) && meta["version"] == 1.0 &&
				meta["agent"] == "sec" && meta["agent_id"] == secID {
				got++
			}
		}
		return got
	}

	// The policy names sec, which is assigned to no workspace when the
	// change is opened.
	unassigned(t)
	n := w.open(t, "demo", "demo", "work", map[string]string{"deploy/work": "work\n"})
	w.checked(t, "demo", n)
	w.wantLanding(t, "while sec is not assigned", "demo", n, change.LandingPending, "deploy", "sec", "pending")
	if got := asked(t, n); got != 0 {
		t.Fatalf("%d review requests for sec while it is not assigned, want none", got)
	}

	w.assigned(t, "demo", "sec")
	if got := asked(t, n); got != 1 {
		t.Errorf("%d review requests for sec once it is assigned, want exactly 1", got)
	}

	unassigned(t)
	w.assigned(t, "demo", "sec")
	w.wantLanding(t, "once sec is assigned a second time", "demo", n, change.LandingPending, "deploy", "sec", "pending")
	if got := asked(t, n); got != 1 {
		t.Errorf("%d review requests for sec after it was unassigned and assigned again, want the 1 of before", got)
	}
}

func TestPolicy_AnAssignmentChangeFailsAsAWholeWhenAChangeCannotBeEvaluatedAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, path string
	}{
		{"an assignment is removed", http.MethodDelete, agentsPath("demo", "sec")},
		{"an agent is assigned", http.MethodPut, agentsPath("demo", "rev")},
		{"an agent is deleted", http.MethodDelete, "/api/v1/user/agents/sec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newPolicyWorld(t)
			w.repository(t, "demo")
			secID, sec := w.agent(t, w.owner, "sec")
			w.agent(t, w.owner, "rev")
			w.assigned(t, "demo", "sec")
			w.setPolicy(t, "demo", deployNeedsSec)
			first := w.open(t, "demo", "demo", "first", map[string]string{"deploy/first": "first\n"})
			second := w.open(t, "demo", "demo", "second", map[string]string{"deploy/second": "second\n"})
			before := map[int64]map[string]any{}
			for _, n := range []int64{first, second} {
				w.checked(t, "demo", n)
				w.verdict(t, "demo", n, sec, "approve")
				before[n] = w.read(t, "demo", n)
			}
			// The first change is evaluated and stored before the second
			// fails the pass.
			w.watch(second)

			status, body := w.Call(t, tc.method, tc.path, w.ownerKey, nil)

			var refused struct {
				Error struct {
					ErrorType string `json:"error_type"`
				} `json:"error"`
			}
			if status != http.StatusInternalServerError || json.Unmarshal(body, &refused) != nil || refused.Error.ErrorType != "internal" {
				t.Fatalf("%s %s = %d %s, want 500 internal", tc.method, tc.path, status, body)
			}
			if got := assignedUsernames(t, w.Hub, w.ownerKey, "demo"); !slices.Equal(got, []string{"sec"}) {
				t.Errorf("the agents assigned to demo are %v, want sec alone", got)
			}
			if u, err := identity.UserByUsername(context.Background(), w.Store.Main(), "sec"); err != nil || u.ID != secID {
				t.Errorf("the user sec is %+v, %v, want the agent %s", u, err, secID)
			}
			for n, ch := range before {
				if got := w.read(t, "demo", n); !reflect.DeepEqual(got, ch) {
					t.Errorf("%s is %v, was %v", change.Ref("demo", n), got, ch)
				}
			}
			if events := unassignEvents(t, w.Hub, w.Token); len(events) != 0 {
				t.Errorf("%d events of a removed assignment were written: %v", len(events), events)
			}
		})
	}
}

func TestPolicy_AnOverrideLandsAChangeThatWaitsForAnAgentAndNeverABlockedOne(t *testing.T) {
	t.Parallel()
	w := newPolicyWorld(t)
	w.repository(t, "demo")
	_, sec := w.agent(t, w.owner, "sec")
	w.assigned(t, "demo", "sec")
	w.setPolicy(t, "demo", `{"rules": [
		{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["sec"]}},
		{"name": "vault", "paths": ["vault/**"], "require": {"agents": ["sec"], "block": true}}]}`)
	override := map[string]any{"override": map[string]any{"reason": "hotfix"}}
	// refused reports an error unless the answer of a land is the attempt
	// the policy blocked, with no override recorded, and the change is
	// still open.
	refused := func(t *testing.T, when string, n int64, status int, a map[string]any) {
		t.Helper()
		errObj, _ := a["error"].(map[string]any)
		details, _ := errObj["details"].(map[string]any)
		recorded, present := details["override"]
		if status != http.StatusConflict || errObj["error_type"] != "policy_blocked" || details["status"] != "blocked" || !present || recorded != nil {
			t.Errorf("land %s = %d %v, want 409 policy_blocked with a blocked attempt and no override", when, status, a)
		}
		if got := w.read(t, "demo", n)["state"]; got != change.StateOpen {
			t.Errorf("after the land %s, %s is %v, want open", when, change.Ref("demo", n), got)
		}
	}
	for _, tc := range []struct {
		name, path string
		// verdict is the verdict of sec on the change, "" for none; status
		// the landing's and entry that of sec in the requirement of rule.
		verdict, rule, status, entry string
		// lands says whether the override lands the change.
		lands bool
	}{
		{"an agent that gave no verdict", "deploy/quiet", "", "deploy", change.LandingPending, "pending", true},
		{"an agent that rejected", "deploy/refused", "reject", "deploy", change.LandingPending, "rejected", true},
		{"a block that names an agent", "vault/key", "", "vault", change.LandingBlocked, "pending", false},
		{"a block whose agent approved", "vault/seal", "approve", "vault", change.LandingBlocked, "approved", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := strings.ReplaceAll(tc.path, "/", "-")
			n := w.open(t, "demo", "demo", branch, map[string]string{tc.path: branch + "\n"})
			w.checked(t, "demo", n)
			if tc.verdict != "" {
				w.verdict(t, "demo", n, sec, tc.verdict)
			}
			w.wantLanding(t, "before the land", "demo", n, tc.status, tc.rule, "sec", tc.entry)

			status, a := w.land(t, "demo", n, w.ownerKey, nil)
			refused(t, "without an override", n, status, a)

			status, a = w.land(t, "demo", n, w.ownerKey, override)
			if !tc.lands {
				refused(t, "with an override", n, status, a)
				return
			}
			if status != http.StatusOK || a["status"] != "landed" || !reflect.DeepEqual(a["override"], override["override"]) {
				t.Fatalf("land with an override = %d %v, want 200 landed with the override %v", status, a, override["override"])
			}
			if got := w.read(t, "demo", n)["state"]; got != change.StateLanded {
				t.Errorf("%s is %v, want landed", change.Ref("demo", n), got)
			}
			// The attempt the change is listed with carries the override.
			_, raw := w.Call(t, http.MethodGet, changePath("demo", n)+"/lands", w.ownerKey, nil)
			var lands struct {
				Items []map[string]any `json:"items"`
			}
			if err := json.Unmarshal(raw, &lands); err != nil || len(lands.Items) == 0 {
				t.Fatalf("GET the lands of %s = %s, want its attempts", change.Ref("demo", n), raw)
			}
			var recorded []any
			for _, it := range lands.Items {
				if it["status"] == "landed" {
					recorded = append(recorded, it["override"])
				}
			}
			if !reflect.DeepEqual(recorded, []any{override["override"]}) {
				t.Errorf("the landed attempts of %s record the overrides %v, want %v alone: %s", change.Ref("demo", n), recorded, override["override"], raw)
			}
		})
	}
}
