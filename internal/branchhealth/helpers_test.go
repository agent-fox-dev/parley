package branchhealth_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/branchhealth"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// TestMain runs the package's tests at most hubtest.HubParallel at a time:
// they start many hubs, which contend for one lock past that (see
// hubtest.HubParallel).
func TestMain(m *testing.M) {
	hubtest.LimitParallel(hubtest.HubParallel)
	os.Exit(m.Run())
}

// world is a hub with dana's ready workspace api of the org o1, whose
// member mel reads it. Its main holds four commits, c[1] to c[4], and
// release/1 the first two. ci is a token of dana that holds checks:write
// and changes:read, as a runner's does.
type world struct {
	*hubtest.Hub
	events     *event.Component
	workspaces *workspace.Service
	changes    *change.Component
	// gate is the component's event writer.
	gate *gate
	// onGit, when set, is called with the arguments of every git process
	// the component starts, before it runs.
	onGit       atomic.Pointer[func(args []string)]
	org         string
	dana        string
	key, melKey string
	ci          string
	// api is the git directory of api's repository.
	api string
	c   [5]string
}

// newWorld starts the world.
func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{}
	w.Hub = hubtest.StartWith(t, hubtest.Config{TOML: "[changes]\nmergeable_debounce = \"0s\"\n", Compose: func(c *hub.Composition) {
		w.events, w.workspaces, w.changes = c.Events(), c.Workspaces(), c.Changes()
		c.AdjustBranchHealth(func(d *branchhealth.Deps) {
			w.gate = &gate{EventWriter: d.Events}
			d.Events = w.gate
			traced := gitrepo.Git{Trace: func(args []string) {
				if fn := w.onGit.Load(); fn != nil {
					(*fn)(args)
				}
			}}
			d.Repos = func(ctx context.Context, slug string) (*gitrepo.Repo, error) {
				return traced.Open(ctx, w.workspaces.RepoPath(slug))
			}
		})
	}})
	w.org = w.CreateOrg(t, "o1")
	w.dana = w.CreateUser(t, "dana")
	w.key = w.IssueKey(t, w.dana)
	w.AddMember(t, w.org, w.dana)
	mel := w.CreateUser(t, "mel")
	w.melKey = w.IssueKey(t, mel)
	w.AddMember(t, w.org, mel)
	w.ci = w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"checks:write", "changes:read"}})
	w.addAPI(t)
	return w
}

// addAPI stores the workspace api with its repository.
func (w *world) addAPI(t *testing.T) {
	t.Helper()
	now, dir := time.Now().UTC(), w.workspaces.RepoPath("api")
	gitrepotest.InitBare(t, dir, "main")
	for i := 1; i <= 4; i++ {
		file := string(rune('0' + i))
		w.c[i] = gitrepotest.CommitOn(t, dir, "main", w.c[i-1], file, map[string]string{file: file})
	}
	gitrepotest.SetRef(t, dir, "refs/heads/release/1", w.c[2])
	w.api = dir
	rec := workspace.Workspace{
		Slug: "api", Kind: access.KindRepository, Mode: workspace.ModeStandard, DefaultBranch: new("main"),
		GitURL: new("https://origin.test/api.git"), OwnerID: w.dana, OrgID: w.org, Status: workspace.StatusReady,
		DisplayName: "api", HeadSHA: new(w.c[4]),
		Settings:  map[string]json.RawMessage{"changes.auto_restack": json.RawMessage("false")},
		CreatedAt: now, UpdatedAt: now, InstanceID: workspace.NewInstanceID(),
	}
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error { return workspace.Insert(ctx, tx, rec) })
}

// addFork makes a task fork of api owned by dana, and returns a token of
// hers bound to it with the scopes a runner has.
func (w *world) addFork(t *testing.T, slug string) string {
	t.Helper()
	if err := (gitrepo.Git{}).CreateFork(context.Background(), w.api, w.workspaces.RepoPath(slug)); err != nil {
		t.Fatal(err)
	}
	w.AddWorkspace(t, access.Record{Slug: slug, Kind: access.KindFork, OwnerID: w.dana, OrgID: w.org, ParentSlug: "api", Status: access.StatusReady})
	return w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"checks:write", "changes:read"}, Workspace: slug})
}

// inTx runs fn in a store transaction and fails the test on its error.
func (w *world) inTx(t *testing.T, fn func(ctx context.Context, tx *sql.Tx) error) {
	t.Helper()
	ctx := context.Background()
	if err := w.Store.Tx(ctx, func(tx *sql.Tx) error { return fn(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
}

// send sends the request with credential and returns the status and the
// decoded answer; it may run outside the test's goroutine.
func (w *world) send(t *testing.T, method, path, credential string, body any) (int, map[string]any) {
	t.Helper()
	status, raw := w.Call(t, method, "/api/v1/workspaces/"+path, credential, body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Errorf("%s %s = %d %s: not a JSON object: %v", method, path, status, raw, err)
	}
	return status, out
}

// items is the list GET path answers to dana.
func (w *world) items(t *testing.T, path string) []map[string]any {
	t.Helper()
	status, answer := w.send(t, http.MethodGet, path, w.key, nil)
	list, ok := answer["items"].([]any)
	if status != http.StatusOK || !ok {
		t.Fatalf("GET %s = %d %v, want a list", path, status, answer)
	}
	out := []map[string]any{}
	for _, item := range list {
		out = append(out, item.(map[string]any))
	}
	return out
}

// report reports the check name on the commit sha of api with status, on
// branch unless it is "", as the runner, and returns the answer.
func (w *world) report(t *testing.T, sha, name, status, branch string) map[string]any {
	t.Helper()
	body := map[string]any{"status": status}
	if branch != "" {
		body["branch"] = branch
	}
	code, answer := w.send(t, http.MethodPut, "api/commits/"+sha+"/checks/"+name, w.ci, body)
	if code != http.StatusOK {
		t.Fatalf("report %s %s on %s = %d %v, want 200", name, status, sha, code, answer)
	}
	return answer
}

// errorOf is the error_type and the message of an error envelope.
func errorOf(answer map[string]any) (errorType, message string) {
	e, _ := answer["error"].(map[string]any)
	errorType, _ = e["error_type"].(string)
	message, _ = e["message"].(string)
	return errorType, message
}

// count is the number of rows of the store table table.
func (w *world) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := w.Store.Main().QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// written are the hub's events of the types, oldest first.
func (w *world) written(t *testing.T, types ...string) []event.Record {
	t.Helper()
	recs, _, err := w.events.ReadAfter(context.Background(), 0, 100000)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Record
	for _, r := range recs {
		for _, typ := range types {
			if r.Type == typ {
				out = append(out, r)
			}
		}
	}
	return out
}

// gate passes the component's events on, and refuses those of the type
// fail holds, as a log that cannot be written.
type gate struct {
	branchhealth.EventWriter
	fail atomic.Value
}

func (g *gate) Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error) {
	if in.Type == g.fail.Load() {
		return event.Record{}, errors.New("the event log is full")
	}
	return g.EventWriter.Emit(ctx, tx, in)
}

// extend adds n commits without a change to main, written by one git process
// rather than one each, and returns the commit they start from and then
// them, oldest first.
func (w *world) extend(t *testing.T, n int) []string {
	t.Helper()
	var stream strings.Builder
	for i := range n {
		stream.WriteString("commit refs/heads/main\n" + gitrepotest.Committer + gitrepotest.Data(fmt.Sprint("n", i)))
		if i == 0 {
			stream.WriteString("from " + w.c[4] + "\n")
		}
		stream.WriteString("\n")
	}
	if out, err := gitrepotest.Run(w.api, stream.String(), "fast-import", "--quiet"); err != nil {
		t.Fatalf("add %d commits: %v: %s", n, err, out)
	}
	list := strings.Fields(gitrepotest.Git(t, w.api, "rev-list", "--reverse", w.c[4]+"..main"))
	return append([]string{w.c[4]}, list...)
}

// rules replaces the policy of api with one whose rules for after landing
// are list, JSON objects with commas between them.
func (w *world) rules(t *testing.T, list string) {
	t.Helper()
	status, body := w.Call(t, http.MethodPut, "/api/v1/workspaces/api/policy", w.key, `{"after_landing": [`+list+`]}`)
	if status != http.StatusOK {
		t.Fatalf("put the rules %s = %d %s, want 200", list, status, body)
	}
}

// reported reports "c<commit> <status> [<check>]" on main, of build unless
// it names another check.
func (w *world) reported(t *testing.T, report string) {
	t.Helper()
	f := append(strings.Fields(report), "build")
	w.report(t, w.c[f[0][1]-'0'], f[2], f[1], "")
}

// health are the states GET branch-health answers with query.
func (w *world) health(t *testing.T, query string) []map[string]any {
	t.Helper()
	return w.items(t, "api/branch-health"+query)
}

// main is the one state of main.
func (w *world) main(t *testing.T) map[string]any {
	t.Helper()
	states := w.health(t, "?branch=main")
	if len(states) != 1 {
		t.Fatalf("the states of main are %v, want one", states)
	}
	return states[0]
}

// check is the check name of state.
func check(t *testing.T, state map[string]any, name string) map[string]any {
	t.Helper()
	for _, c := range state["checks"].([]any) {
		if c := c.(map[string]any); c["name"] == name {
			return c
		}
	}
	t.Fatalf("the state %v has no check %s", state, name)
	return nil
}

// suspectsOf is what c suspects: the numbers of the changes, the commits,
// and whether they are complete and truncated.
func suspectsOf(c map[string]any) string {
	s, ok := c["suspects"].(map[string]any)
	if !ok {
		return "none"
	}
	numbers := []any{}
	for _, ch := range s["changes"].([]any) {
		numbers = append(numbers, ch.(map[string]any)["number"])
	}
	return fmt.Sprint(numbers, " ", s["commits"], " ", s["complete"], " ", s["truncated"])
}

// landed stores that the change number, which must be the next one, landed
// as shas, the last of them the head its land made.
func (w *world) landed(t *testing.T, number int64, shas ...string) {
	t.Helper()
	branch := fmt.Sprint("work-", number)
	head := gitrepotest.CommitOn(t, w.api, branch, w.c[4], branch, map[string]string{branch: "w"})
	l := change.Landed{SHA: shas[len(shas)-1], At: time.Now(), LandID: "l", By: change.Actor{ActorType: change.ActorSystem}}
	for _, sha := range shas {
		l.Commits = append(l.Commits, change.LandedCommit{VersionSHA: head, LandedSHA: sha})
	}
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		ch, err := w.changes.Open(ctx, tx, change.OpenInput{
			Workspace: "api", SourceWorkspace: "api", SourceBranch: branch, Title: new(fmt.Sprint("change ", number)), Intent: new("why"), Kind: change.KindRef,
			Caller: change.Caller{UserID: w.dana, Username: "dana", Credential: change.Credential{Type: change.CredentialAPIKey}},
		})
		if err != nil {
			return err
		}
		if ch.Number != number {
			return fmt.Errorf("%s opened change %d, want %d", branch, ch.Number, number)
		}
		return w.changes.SetLanded(ctx, tx, "api", number, l)
	})
}
