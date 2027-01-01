package branchhealth_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
)

func TestReport_StoresTheResultOfACommitOnItsBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	full := map[string]any{"status": "failed", "summary": "3 failed", "url": "https://ci.test/7", "details": map[string]any{"n": 3.0}}
	status, got := w.send(t, http.MethodPut, "api/commits/"+w.c[4]+"/checks/build", w.ci, full)
	by, _ := got["reported_by"].(map[string]any)
	at, _ := got["updated_at"].(string)
	want := maps.Clone(full)
	maps.Copy(want, map[string]any{"branch": "main", "sha": w.c[4], "name": "build", "reported_by": by, "updated_at": at})
	if status != http.StatusOK || !reflect.DeepEqual(got, want) || by["username"] != "dana" || by["actor_type"] != "pat" || at == "" {
		t.Errorf("the report = %d %v, want 200 %v by dana's token", status, got, want)
	}
	w.report(t, w.c[2], "build", "passed", "")
	w.report(t, w.c[2], "build", "failed", "release/1")
	again := w.report(t, w.c[4], "build", "passed", "")
	if again["summary"] != "" || again["url"] != nil || again["details"] != nil {
		t.Errorf("the second report is %v, want what it leaves out empty", again)
	}

	for _, tc := range []struct {
		sha  string
		want string
	}{{w.c[4], "main build passed"}, {w.c[2], "main build passed,release/1 build failed"}} {
		var got []string
		for _, r := range w.items(t, "api/commits/"+tc.sha+"/checks") {
			got = append(got, fmt.Sprint(r["branch"], " ", r["name"], " ", r["status"]))
		}
		if strings.Join(got, ",") != tc.want {
			t.Errorf("the results on %s are %v, want %s", tc.sha, got, tc.want)
		}
	}
}

func TestReport_RefusesWhatItCannotStoreForAnyBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addFork(t, "api--f1")
	boundToFork := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"checks:write"}, Workspace: "api--f1"})
	noScope := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:write"}})
	passed := map[string]any{"status": "passed"}
	with := func(member string, value any) map[string]any {
		return map[string]any{"status": "passed", member: value}
	}
	path := func(slug, sha, name string) string { return slug + "/commits/" + sha + "/checks/" + name }
	head := path("api", w.c[4], "build")
	nowhere := strings.Repeat("0", 40)
	for _, tc := range []struct {
		name, path, credential string
		body                   any
		status                 int
		// errorType and names are the refusal's type and a part of its
		// message.
		errorType, names string
	}{
		{"a branch that does not exist", head, w.ci, with("branch", "gone"), http.StatusNotFound, "ref_not_found", `no branch "gone"`},
		{"a commit that does not exist", path("api", nowhere, "build"), w.ci, passed, http.StatusNotFound, "ref_not_found", "no commit " + nowhere},
		{"a commit that is not on the branch", head, w.ci, with("branch", "release/1"), http.StatusNotFound, "ref_not_found", `not on the branch "release/1"`},

		{"an abbreviated id", path("api", w.c[4][:12], "build"), w.ci, passed, http.StatusBadRequest, "invalid_request", "full commit id"},
		{"an id in capitals", path("api", strings.Repeat("A", 40), "build"), w.ci, passed, http.StatusBadRequest, "invalid_request", "full commit id"},
		{"a name with a capital", path("api", w.c[4], "Build"), w.ci, passed, http.StatusBadRequest, "invalid_request", "check name"},
		{"a name of 64 characters", path("api", w.c[4], strings.Repeat("n", 64)), w.ci, passed, http.StatusBadRequest, "invalid_request", "check name"},
		{"no status", head, w.ci, map[string]any{}, http.StatusBadRequest, "invalid_request", "status"},
		{"an unknown status", head, w.ci, map[string]any{"status": "ok"}, http.StatusBadRequest, "invalid_request", "status"},
		{"a summary of 2001 characters", head, w.ci, with("summary", strings.Repeat("é", 2001)), http.StatusBadRequest, "invalid_request", "summary"},
		{"an ftp url", head, w.ci, with("url", "ftp://ci.test/1"), http.StatusBadRequest, "invalid_request", "url"},
		{"a url of 2049 characters", head, w.ci, with("url", "https://ci.test/"+strings.Repeat("a", 2049-16)), http.StatusBadRequest, "invalid_request", "url"},
		{"details that are no object", head, w.ci, with("details", []any{1}), http.StatusBadRequest, "invalid_request", "details"},
		{"details of 16385 bytes", head, w.ci, with("details", map[string]any{"a": strings.Repeat("x", 16385-8)}), http.StatusBadRequest, "invalid_request", "details"},
		{"an empty branch", head, w.ci, with("branch", ""), http.StatusBadRequest, "invalid_request", "branch"},
		{"a branch that is no string", head, w.ci, with("branch", 1), http.StatusBadRequest, "invalid_request", "branch"},
		{"a version, as of a change", head, w.ci, with("version", 1), http.StatusBadRequest, "invalid_request", "version"},

		{"a task fork", path("api--f1", w.c[4], "build"), boundToFork, passed, http.StatusBadRequest, "not_supported_on_fork", "fork"},
		{"a token bound to a fork, on its parent", head, boundToFork, passed, http.StatusForbidden, "token_bound", ""},
		{"a token without checks:write", head, noScope, passed, http.StatusForbidden, "insufficient_scope", ""},
		{"a member who only reads", head, w.melKey, passed, http.StatusForbidden, "forbidden", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, answer := w.send(t, http.MethodPut, tc.path, tc.credential, tc.body)
			if typ, message := errorOf(answer); status != tc.status || typ != tc.errorType || !strings.Contains(message, tc.names) {
				t.Errorf("= %d %v, want %d %s that names %q", status, answer, tc.status, tc.errorType, tc.names)
			}
		})
	}
	w.archive(t)
	status, answer := w.send(t, http.MethodPut, head, w.ci, passed)
	if typ, _ := errorOf(answer); status != http.StatusConflict || typ != "workspace_archived" {
		t.Errorf("on an archived workspace = %d %v, want 409 workspace_archived", status, answer)
	}
	if n := w.count(t, "branch_checks"); n != 0 || len(w.written(t, branchCheck)) != 0 {
		t.Errorf("%d results are stored and %d events written, want none", n, len(w.written(t, branchCheck)))
	}
}

func TestReport_WritesItsEventInItsTransaction(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.report(t, w.c[2], "build", "passed", "release/1")
	evs := w.written(t, branchCheck)
	if len(evs) != 1 {
		t.Fatalf("%d events are written, want one", len(evs))
	}
	e := evs[0]
	want := map[string]any{"branch": "release/1", "sha": w.c[2], "name": "build", "status": "passed"}
	if got := metadata(t, e); !reflect.DeepEqual(got, want) || e.ResourceType != "branch" || e.ResourceID != "release/1" ||
		e.ActorType != "pat" || e.ActorID == nil || *e.ActorID != w.dana || e.Workspace == nil || *e.Workspace != "api" {
		t.Errorf("the event is %+v with %v, want the branch release/1 of api with %v by dana", e, got, want)
	}

	w.gate.fail.Store(branchCheck)
	status, answer := w.send(t, http.MethodPut, "api/commits/"+w.c[4]+"/checks/build", w.ci, map[string]any{"status": "passed"})
	if typ, _ := errorOf(answer); status != http.StatusInternalServerError || typ != "internal" {
		t.Errorf("without a log the report = %d %v, want 500 internal", status, answer)
	}
	if n := w.count(t, "branch_checks"); n != 1 {
		t.Errorf("%d results are stored, want the first alone", n)
	}
}

func TestCommitChecks_ListsByBranchAndName(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for _, name := range []string{"lint", "build"} {
		w.report(t, w.c[2], name, "passed", "release/1")
		w.report(t, w.c[2], name, "passed", "")
	}
	path := "api/commits/" + w.c[2] + "/checks"
	page := func(query string) (string, string) {
		t.Helper()
		status, answer := w.send(t, http.MethodGet, path+query, w.key, nil)
		if status != http.StatusOK {
			t.Fatalf("GET %s = %d %v, want 200", path+query, status, answer)
		}
		var got []string
		for _, item := range answer["items"].([]any) {
			r := item.(map[string]any)
			got = append(got, fmt.Sprint(r["branch"], " ", r["name"]))
		}
		next, _ := answer["next_cursor"].(string)
		return strings.Join(got, ","), next
	}
	first, next := page("?limit=3")
	if first != "main build,main lint,release/1 build" || next == "" {
		t.Errorf("the first page is %q with the cursor %q, want three results and a cursor", first, next)
	}
	if rest, next := page("?limit=3&cursor=" + next); rest != "release/1 lint" || next != "" {
		t.Errorf("the second page is %q with the cursor %q, want the last result", rest, next)
	}
	if got, _ := page("?branch=main"); got != "main build,main lint" {
		t.Errorf("with branch=main the results are %q", got)
	}
	if got := w.items(t, "api/commits/"+w.c[1]+"/checks"); len(got) != 0 {
		t.Errorf("a commit without results has %v, want none", got)
	}
	status, answer := w.send(t, http.MethodGet, "api/commits/"+w.c[2][:12]+"/checks", w.key, nil)
	if typ, _ := errorOf(answer); status != http.StatusBadRequest || typ != "invalid_request" {
		t.Errorf("an abbreviated id = %d %v, want 400 invalid_request", status, answer)
	}
}

func TestReport_KeepsTheResultsOfTheCommitsReportedLast(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.report(t, w.c[1], "build", "passed", "")
	w.fill(t, 199)
	w.report(t, w.c[1], "lint", "passed", "")
	w.report(t, w.c[4], "build", "passed", "")
	if got := w.count(t, "branch_checks WHERE name = 'build'"); got != 200 {
		t.Errorf("%d results of build are left after 201 reports, want 200", got)
	}
	if got := w.items(t, "api/commits/"+w.c[1]+"/checks"); len(got) != 1 || got[0]["name"] != "lint" {
		t.Errorf("the first commit has %v, want the result of the other check alone", got)
	}
}

func TestReport_KeepsTheResultsARedStateNames(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	w.reported(t, "c1 passed")
	w.reported(t, "c2 failed")
	w.fill(t, 199)
	w.reported(t, "c4 failed")
	if got := w.count(t, "branch_checks"); got != 202 {
		t.Errorf("%d results are left, want the last 200 and the two the state names", got)
	}
	if c := check(t, w.main(t), "build"); c["last_green"] != w.c[1] || c["first_red"] != w.c[2] {
		t.Errorf("the check is %v, want it good at %s and bad from %s", c, w.c[1], w.c[2])
	}
}

func TestWorkspaceDelete_RemovesTheResults(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	w.report(t, w.c[4], "build", "failed", "")
	w.recreate(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	if got := w.items(t, "api/commits/"+w.c[4]+"/checks"); len(got) != 0 {
		t.Errorf("the workspace created again has the results %v, want none", got)
	}
	if got := w.main(t); got["state"] != "unknown" || w.count(t, "branch_states") != 0 {
		t.Errorf("the main of the workspace created again is %v, want it unknown and no state stored", got)
	}
}

// branchCheck is the type of the event of a report.
const branchCheck = "parley.branch.check"

// archive archives api.
func (w *world) archive(t *testing.T) {
	t.Helper()
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspaces SET status = 'archived' WHERE slug = 'api'`)
		return err
	})
}

// recreate deletes api and adds it again under its slug.
func (w *world) recreate(t *testing.T) {
	t.Helper()
	w.archive(t)
	if status, body := w.Call(t, http.MethodDelete, "/api/v1/workspaces/api", w.key, nil); status != http.StatusNoContent {
		t.Fatalf("delete api = %d %s, want 204", status, body)
	}
	w.c = [5]string{}
	w.addAPI(t)
}

// fill stores n passed results of build on commits of main that are not
// there, each reported after every one before.
func (w *world) fill(t *testing.T, n int) {
	t.Helper()
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		for i := range n {
			if _, err := tx.ExecContext(ctx, `INSERT INTO branch_checks (workspace_slug, branch, name, sha, status, summary, actor_type,
	updated_at, report, decided, decided_at, decided_report)
SELECT 'api', 'main', 'build', ?, 'passed', '', 'pat', 1, MAX(report) + 1, 'passed', 1, MAX(report) + 1
FROM branch_checks WHERE name = 'build'`, fmt.Sprintf("%040x", i+1)); err != nil {
				return err
			}
		}
		return nil
	})
}

// metadata is the event's metadata, decoded.
func metadata(t *testing.T, e interface{ MarshalJSON() ([]byte, error) }) map[string]any {
	t.Helper()
	raw, err := e.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Metadata
}

func TestReport_AnnouncesEachChangeOfAStateOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "a", "checks": ["build", "e2e"]}, {"name": "b", "targets": ["*"], "checks": ["build"]}, {"name": "c", "checks": ["lint"]}`)
	w.landed(t, 1, w.c[2])
	w.reported(t, "c1 passed")
	w.reported(t, "c1 passed e2e")
	w.wantAnnounced(t, "green for the first time")

	w.reported(t, "c2 failed")
	w.wantAnnounced(t, "once it failed", "a red", "b red")
	red := w.written(t, branchRed)[0]
	want := map[string]any{"branch": "main", "rule": "a", "checks": []any{"build"}, "sha": w.c[2], "last_green": w.c[1], "first_red": w.c[2], "suspects": []any{1.0}}
	if got := metadata(t, red); !reflect.DeepEqual(got, want) || red.ActorType != "system" || red.ResourceType != "branch" || red.ResourceID != "main" {
		t.Errorf("the event is %+v with %v, want the hub's about main with %v", red, got, want)
	}
	since := w.health(t, "")[0]["since"]

	w.reported(t, "c3 failed")
	w.reported(t, "c3 failed e2e")
	w.reported(t, "c4 pending")
	w.wantAnnounced(t, "while it stays red", "a red", "b red")
	if got := w.health(t, "")[0]; got["since"] != since || since == nil {
		t.Errorf("the state is red since %v, want %v as before the later reports", got["since"], since)
	}

	w.reported(t, "c4 passed")
	w.wantAnnounced(t, "once one of two checks passed", "a red", "b red", "b green")
	w.reported(t, "c4 passed e2e")
	w.wantAnnounced(t, "once both passed", "a red", "b red", "b green", "a green")
	green := w.written(t, branchGreen)[1]
	want = map[string]any{"branch": "main", "rule": "a", "checks": []any{"build", "e2e"}, "sha": w.c[4]}
	if got := metadata(t, green); !reflect.DeepEqual(got, want) || green.ActorType != "system" {
		t.Errorf("the event is %+v with %v, want the hub's with %v", green, got, want)
	}
}

func TestReport_AnnouncesAStateThatChangedWithoutOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.reported(t, "c3 failed")
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	if got := w.main(t); got["state"] != "red" {
		t.Fatalf("main is %v under the new rule, want it red", got)
	}
	w.wantAnnounced(t, "after the rule was added")
	w.reported(t, "c4 failed")
	w.wantAnnounced(t, "after the next report", "r red")

	gitrepotest.SetRef(t, w.api, "refs/heads/main", w.c[2])
	w.reported(t, "c1 passed")
	w.wantAnnounced(t, "after main was moved and a commit left on it passed", "r red", "r green")
}

func TestReport_AnnouncesOnceForReportsAtTheSameTime(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	w.reported(t, "c1 passed")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			status, answer := w.send(t, http.MethodPut, "api/commits/"+w.c[3+i%2]+"/checks/build", w.ci, map[string]any{"status": "failed"})
			if status != http.StatusOK {
				t.Errorf("a report at the same time as others = %d %v, want 200", status, answer)
			}
		})
	}
	wg.Wait()
	w.wantAnnounced(t, "after eight failed reports at once", "r red")
}

func TestReport_JudgesWithAResultStoredWhileGitWasAsked(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	// While git is asked for the order of the commits, after the head of
	// main and the results were read, main gains a commit that failed.
	w.whileGitIsAsked(func() {
		next := gitrepotest.CommitOn(t, w.api, "main", w.c[4], "5", map[string]string{"5": "5"})
		if status, answer := w.send(t, http.MethodPut, "api/commits/"+next+"/checks/build", w.ci, map[string]any{"status": "failed"}); status != http.StatusOK {
			t.Errorf("the report in between = %d %v, want 200", status, answer)
		}
	})
	w.reported(t, "c3 passed")
	w.wantAnnounced(t, "after a good result of an older commit than the failed one", "r red")
	if got := w.main(t); got["state"] != "red" {
		t.Errorf("main is %v, want it red", got)
	}
}

// whileGitIsAsked runs fn once, when the component next asks git for the
// order of commits, which fn may make it do again.
func (w *world) whileGitIsAsked(fn func()) {
	var done atomic.Bool
	between := func(args []string) {
		if slices.Contains(args, "merge-base") && done.CompareAndSwap(false, true) {
			fn()
		}
	}
	w.onGit.Store(&between)
}

// stateOf is the state last stored of branch under the rule r.
func (w *world) stateOf(t *testing.T, branch string) string {
	t.Helper()
	var state string
	if err := w.Store.Main().QueryRow(`SELECT state FROM branch_states WHERE branch = ? AND rule = 'r'`, branch).Scan(&state); err != nil {
		t.Fatalf("the state of %s: %v", branch, err)
	}
	return state
}

func TestMeasure_SeesTheFirstReportOfABranchWhileGitWasAsked(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	const rule = `{"name": "r", "checks": ["build"], "targets": ["main", "release/*"], "pause": true}`
	w.rules(t, rule)
	w.reported(t, "c3 passed")
	w.whileGitIsAsked(func() { w.report(t, w.c[2], "build", "failed", "release/1") })
	w.rules(t, rule)
	if got := w.stateOf(t, "release/1"); got != "red" {
		t.Errorf("the branch first reported on while the policy was replaced is %s, want red", got)
	}
}

func TestMeasure_JudgesALandWithAReportMadeAfterItWasAsked(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"], "pause": true}`)
	w.reported(t, "c3 passed")
	gitrepotest.CommitOn(t, w.api, "work", w.c[4], "w", map[string]string{"w": "w"})
	status, opened := w.send(t, http.MethodPost, "api/changes", w.key, map[string]any{"source": map[string]any{"branch": "work"}, "intent": "why"})
	if status != http.StatusCreated {
		t.Fatalf("open = %d %v, want 201", status, opened)
	}
	path := fmt.Sprint("api/changes/", opened["number"])
	hubtest.Eventually(t, "the mergeability is known", func() bool {
		_, ch := w.send(t, http.MethodGet, path, w.key, nil)
		return ch["mergeable"] == "clean"
	})
	w.whileGitIsAsked(func() { w.reported(t, "c4 failed") })
	status, answer := w.send(t, http.MethodPost, path+"/land?wait=10", w.key, nil)
	if typ, _ := errorOf(answer); status != http.StatusConflict || typ != "policy_blocked" {
		t.Errorf("the land asked before the report that broke the branch = %d %v, want 409 policy_blocked", status, answer)
	}
}

func TestReport_StoresNothingWhenAStateCannotBeAnnounced(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	w.gate.fail.Store(branchRed)
	status, answer := w.send(t, http.MethodPut, "api/commits/"+w.c[4]+"/checks/build", w.ci, map[string]any{"status": "failed"})
	if typ, _ := errorOf(answer); status != http.StatusInternalServerError || typ != "internal" {
		t.Errorf("without a log the report = %d %v, want 500 internal", status, answer)
	}
	if n := w.count(t, "branch_checks") + w.count(t, "branch_states") + len(w.written(t, branchCheck)); n != 0 {
		t.Errorf("%d results, states and events are left, want none", n)
	}
}

// The types of the events of a state.
const (
	branchRed   = "parley.branch.red"
	branchGreen = "parley.branch.green"
)

// wantAnnounced checks that the states announced so far are want, each a
// rule and its state, in the order of the events.
func (w *world) wantAnnounced(t *testing.T, when string, want ...string) {
	t.Helper()
	var got []string
	for _, e := range w.written(t, branchRed, branchGreen) {
		got = append(got, fmt.Sprint(metadata(t, e)["rule"], " ", strings.TrimPrefix(e.Type, "parley.branch.")))
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s, the states announced are %v, want %v", when, got, want)
	}
}
