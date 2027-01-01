package obligation_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/obligation"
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
// member mel reads it and to which the agents rev and sec are assigned,
// and with dana's task fork api--f1 of it. Changes 1 and 2 of api are open,
// by dana from api, and change 3 from the fork.
type world struct {
	*hubtest.Hub
	events     *event.Component
	workspaces *workspace.Service
	changes    *change.Component
	// gate is the component's event writer.
	gate               *gate
	org, dana          string
	danaKey, melKey    string
	revID              string
	rev, sec           string
	api, apiFork, base string
}

// newWorld starts the world.
func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{gate: &gate{}}
	w.Hub = hubtest.StartWith(t, hubtest.Config{TOML: "[changes]\nmergeable_debounce = \"0s\"\n", Compose: func(c *hub.Composition) {
		w.events, w.workspaces, w.changes = c.Events(), c.Workspaces(), c.Changes()
		c.AdjustObligations(func(d *obligation.Deps) { w.gate.Events, d.Events = d.Events, w.gate })
	}})
	w.org = w.CreateOrg(t, "o1")
	w.dana = w.CreateUser(t, "dana")
	w.danaKey = w.IssueKey(t, w.dana)
	w.AddMember(t, w.org, w.dana)
	mel := w.CreateUser(t, "mel")
	w.melKey = w.IssueKey(t, mel)
	w.AddMember(t, w.org, mel)
	w.addAPI(t)
	w.revID, w.rev = w.agent(t, "rev")
	_, w.sec = w.agent(t, "sec")
	w.open(t, "api", "one")
	w.open(t, "api", "two")
	w.open(t, "api--f1", "three")
	return w
}

// addAPI stores the workspace api and its task fork with their
// repositories.
func (w *world) addAPI(t *testing.T) {
	t.Helper()
	now := time.Now().UTC()
	w.api, w.apiFork = w.workspaces.RepoPath("api"), w.workspaces.RepoPath("api--f1")
	gitrepotest.InitBare(t, w.api, "main")
	w.base = gitrepotest.CommitOn(t, w.api, "main", "", "base", map[string]string{"a": "a"})
	rec := workspace.Workspace{
		Slug: "api", Kind: access.KindRepository, Mode: workspace.ModeStandard, DefaultBranch: new("main"),
		GitURL: new("https://origin.test/api.git"), OwnerID: w.dana, OrgID: w.org, Status: workspace.StatusReady,
		DisplayName: "api", HeadSHA: new(w.base),
		Settings:  map[string]json.RawMessage{"changes.auto_restack": json.RawMessage("false")},
		CreatedAt: now, UpdatedAt: now, InstanceID: workspace.NewInstanceID(),
	}
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error { return workspace.Insert(ctx, tx, rec) })
	if err := (gitrepo.Git{}).CreateFork(context.Background(), w.api, w.apiFork); err != nil {
		t.Fatal(err)
	}
	w.AddWorkspace(t, access.Record{Slug: "api--f1", Kind: access.KindFork, OwnerID: w.dana, OrgID: w.org, ParentSlug: "api", Status: access.StatusReady})
}

// agent creates the agent username, assigns it to api, and returns its id
// and a token of it with the scopes a review agent has.
func (w *world) agent(t *testing.T, username string) (id, token string) {
	t.Helper()
	id = w.CreateAgent(t, w.dana, username)
	w.AssignAgent(t, "api", id, w.dana)
	return id, w.IssuePAT(t, identity.PATSpec{UserID: id, Permissions: []string{"changes:read", "changes:approve"}})
}

// open opens the next change of api, by dana with an API key, from a new
// branch of the workspace source.
func (w *world) open(t *testing.T, source, branch string) {
	t.Helper()
	gitrepotest.CommitOn(t, w.workspaces.RepoPath(source), branch, w.base, branch, map[string]string{branch: branch})
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		_, err := w.changes.Open(ctx, tx, change.OpenInput{
			Workspace: "api", SourceWorkspace: source, SourceBranch: branch, TargetBranch: new("main"), Intent: new("why"), Kind: change.KindRef,
			Caller: w.caller(change.Credential{Type: change.CredentialAPIKey, ID: "opened-with"}),
		})
		return err
	})
}

// caller is dana with the credential.
func (w *world) caller(cred change.Credential) change.Caller {
	return change.Caller{UserID: w.dana, Username: "dana", Credential: cred}
}

// landed stores that the change number landed, without a land.
func (w *world) landed(t *testing.T, number int64) {
	t.Helper()
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		return w.changes.SetLanded(ctx, tx, "api", number, change.Landed{SHA: w.base, At: time.Now(), LandID: "l", By: change.Actor{ActorType: change.ActorSystem}})
	})
}

// abandoned abandons the change number.
func (w *world) abandoned(t *testing.T, number int64) {
	t.Helper()
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		return w.changes.Abandon(ctx, tx, "api", number, "", w.caller(change.Credential{Type: change.CredentialAPIKey}))
	})
}

// inTx runs fn in a store transaction and fails the test on its error.
func (w *world) inTx(t *testing.T, fn func(ctx context.Context, tx *sql.Tx) error) {
	t.Helper()
	ctx := context.Background()
	if err := w.Store.Tx(ctx, func(tx *sql.Tx) error { return fn(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
}

// send sends the request about the obligations of the change number of api,
// path after them, and returns the status and the decoded answer.
func (w *world) send(t *testing.T, method string, number int64, path, credential string, body any) (int, map[string]any) {
	t.Helper()
	status, raw := w.Call(t, method, fmt.Sprint("/api/v1/workspaces/api/changes/", number, "/obligations", path), credential, body)
	return status, hubtest.Decode(t, raw)
}

// report puts the obligation key on the change number with credential and
// fails the test unless it is stored.
func (w *world) report(t *testing.T, number int64, key, credential string, body map[string]any) map[string]any {
	t.Helper()
	if body["instruction"] == nil {
		body["instruction"] = "use retries.max"
	}
	status, answer := w.send(t, http.MethodPut, number, "/"+key, credential, body)
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("report %s on %d = %d %v, want it stored", key, number, status, answer)
	}
	return answer
}

// obligation is the obligation key on the change number as the list shows
// it to dana.
func (w *world) obligation(t *testing.T, number int64, key string) map[string]any {
	t.Helper()
	for _, o := range w.list(t, number, "") {
		if o["key"] == key {
			return o
		}
	}
	t.Fatalf("change %d has no obligation %s", number, key)
	return nil
}

// list are the obligations on the change number that the list with query
// shows to dana.
func (w *world) list(t *testing.T, number int64, query string) []map[string]any {
	t.Helper()
	status, answer := w.send(t, http.MethodGet, number, query, w.danaKey, nil)
	items, ok := answer["items"].([]any)
	if status != http.StatusOK || !ok {
		t.Fatalf("list the obligations of %d%s = %d %v, want a list", number, query, status, answer)
	}
	out := []map[string]any{}
	for _, item := range items {
		out = append(out, item.(map[string]any))
	}
	return out
}

// inState puts the obligation key of change 1 into state, with the answer
// and the decision that one in it has, as of 1970: an answer shows whole
// seconds, and what is written next has another time.
func (w *world) inState(t *testing.T, key, state string) {
	t.Helper()
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE change_obligations SET state = ?1, created_at = 1, updated_at = 1,
	answer = IIF(?1 = 'open', NULL, 'done'), answer_version = IIF(?1 = 'open', NULL, 1), answered_at = IIF(?1 = 'open', NULL, 1),
	answered_by = IIF(?1 = 'open', NULL, reported_by), reason = IIF(?1 = 'dismissed', 'no', NULL),
	decided_by = IIF(?1 IN ('confirmed', 'dismissed'), reported_by, NULL), decided_at = IIF(?1 IN ('confirmed', 'dismissed'), 1, NULL)
WHERE key = ?2 AND number = 1`, state, key)
		return err
	})
}

// lastEvent is the sequence number of the last event of the log.
func (w *world) lastEvent(t *testing.T) int64 {
	t.Helper()
	b, err := w.events.Bounds(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b.LastSeq
}

// wantRefusal reports an error unless status and answer are the refusal
// want, a status and an error_type such as "409 change_closed".
func wantRefusal(t *testing.T, what string, status int, answer map[string]any, want string) {
	t.Helper()
	e, _ := answer["error"].(map[string]any)
	if got := fmt.Sprint(status, " ", e["error_type"]); got != want {
		t.Errorf("%s = %s (%v), want %s", what, got, e["message"], want)
	}
}

// gate passes the component's events on, and refuses them while fail is
// set, as a log that cannot be written.
type gate struct {
	obligation.Events
	fail atomic.Bool
}

func (g *gate) Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error) {
	if g.fail.Load() {
		return event.Record{}, errors.New("the event log is full")
	}
	return g.Events.Emit(ctx, tx, in)
}

// written are the events of obligations, oldest first, each as
// "<number> <key> <state> <due> <from> by <actor type>".
func (w *world) written(t *testing.T) []string {
	t.Helper()
	recs, _, err := w.events.ReadAfter(context.Background(), 0, 100000)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, r := range recs {
		if r.Type != obligation.EventObligation {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(r.Metadata, &m); err != nil {
			t.Fatal(err)
		}
		if m["ref"] != change.Ref("api", int64(m["number"].(float64))) || m["version"] == nil || len(m) != 7 || r.ResourceID != fmt.Sprint(m["number"]) {
			t.Errorf("an obligation's event has %v of the change %s, want seven members and that change", m, r.ResourceID)
		}
		out = append(out, fmt.Sprint(m["number"], " ", m["key"], " ", m["state"], " ", m["due"], " ", m["from"], " by ", r.ActorType))
	}
	return out
}

// moved posts to path of the change number and fails the test unless it is
// done.
func (w *world) moved(t *testing.T, number int64, path, credential string, body any) {
	t.Helper()
	if status, answer := w.send(t, http.MethodPost, number, "/"+path, credential, body); status != http.StatusOK {
		t.Fatalf("POST %s of %d = %d %v, want 200", path, number, status, answer)
	}
}

// answered answers the obligation key of the change number, as dana.
func (w *world) answered(t *testing.T, number int64, key string) {
	t.Helper()
	w.moved(t, number, key+"/answer", w.danaKey, map[string]any{"comment": "done"})
}

// version is the current version of change 1.
func (w *world) version(t *testing.T) int64 {
	t.Helper()
	ch, err := w.changes.ReadChange(context.Background(), nil, "api", 1)
	if err != nil {
		t.Fatal(err)
	}
	return ch.Version
}

// pushed records a new commit on branch of api as the next version of its
// change, pushed by dana with the credential.
func (w *world) pushed(t *testing.T, branch string, cred change.Credential) {
	t.Helper()
	tip := gitrepotest.Refs(t, w.api, "refs/heads/")[branch]
	head := gitrepotest.CommitOn(t, w.api, branch, tip, "more", map[string]string{branch: tip})
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		_, err := w.changes.RecordVersion(ctx, tx, change.VersionInput{Workspace: "api", Branch: branch, Head: head, Kind: change.KindPush, Caller: w.caller(cred)})
		return err
	})
}
