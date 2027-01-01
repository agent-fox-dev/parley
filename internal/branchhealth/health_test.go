package branchhealth_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
)

func TestHealth_FollowsFromTheLatestPassedOrFailedResultOfEachCheck(t *testing.T) {
	t.Parallel()
	// A report is "c<commit> <status> [<check>]", of build unless it names
	// another. Each row has a rule and checks of its own.
	rows := []struct {
		name    string
		checks  []string
		reports []string
		want    string
	}{
		{"no result", []string{"build"}, nil, "unknown"},
		{"a passed one", []string{"build"}, []string{"c2 passed"}, "green"},
		{"failed after passed", []string{"build"}, []string{"c2 passed", "c3 failed"}, "red"},
		{"pending after failed", []string{"build"}, []string{"c3 failed", "c4 pending"}, "red"},
		{"pending alone", []string{"build"}, []string{"c3 pending"}, "unknown"},
		{"pending on the commit that failed", []string{"build"}, []string{"c3 failed", "c3 pending"}, "red"},
		{"an older commit passed later", []string{"build"}, []string{"c3 failed", "c2 passed"}, "red"},
		{"passed after failed", []string{"build"}, []string{"c3 failed", "c4 passed"}, "green"},
		{"the same commit passed later", []string{"build"}, []string{"c3 failed", "c3 passed"}, "green"},
		{"one of two checks missing", []string{"build", "e2e"}, []string{"c4 passed"}, "unknown"},
		{"one of two checks failed, the other missing", []string{"build", "e2e"}, []string{"c4 failed e2e"}, "red"},
		{"two checks passed on different commits", []string{"build", "e2e"}, []string{"c4 passed", "c2 passed e2e"}, "green"},
	}
	w := newWorld(t)
	var rules []string
	for i, tc := range rows {
		var checks []string
		for _, c := range tc.checks {
			checks = append(checks, fmt.Sprintf(`"%s-%d"`, c, i))
		}
		rules = append(rules, fmt.Sprintf(`{"name": "r%d", "checks": [%s]}`, i, strings.Join(checks, ",")))
	}
	w.rules(t, strings.Join(rules, ","))
	for i, tc := range rows {
		for _, r := range tc.reports {
			f := append(strings.Fields(r), "build")
			w.reported(t, fmt.Sprintf("%s %s %s-%d", f[0], f[1], f[2], i))
		}
	}
	states := w.health(t, "")
	if len(states) != len(rows) {
		t.Fatalf("%d states are answered, want one of main for each of %d rules", len(states), len(rows))
	}
	for i, tc := range rows {
		got := states[i]
		if got["branch"] != "main" || got["head_sha"] != w.c[4] || got["state"] != tc.want || (got["since"] == nil) != (tc.want == "unknown") {
			t.Errorf("%s: the state is %v, want main at %s %s", tc.name, got, w.c[4], tc.want)
		}
	}
}

func TestHealth_TakesTheResultReportedLastOfTwoSidesOfAMerge(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	side := gitrepotest.CommitOn(t, w.api, "side", w.c[3], "side", map[string]string{"side": "s"})
	gitrepotest.CommitOn(t, w.api, "main", w.c[4], "merge", nil, "merge "+side)
	for _, tc := range []struct{ sha, status, want string }{
		{side, "passed", "green"}, {w.c[4], "failed", "red"}, {side, "passed", "green"},
	} {
		w.report(t, tc.sha, "build", tc.status, "")
		if got := w.main(t); got["state"] != tc.want {
			t.Errorf("after %s on %s main is %v, want %s", tc.status, tc.sha, got, tc.want)
		}
	}
}

func TestHealth_NamesWhatCameBetweenTheLastGoodAndTheFirstBadCommit(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	for i := 1; i <= 4; i++ {
		w.landed(t, int64(i), w.c[i])
	}
	// wantBroken checks last_green, first_red and the suspects of build, as
	// changes, commits and flags.
	wantBroken := func(when string, lastGreen, firstRed any, suspects string) {
		t.Helper()
		c := check(t, w.main(t), "build")
		if c["last_green"] != lastGreen || c["first_red"] != firstRed || suspectsOf(c) != suspects {
			t.Errorf("%s: last_green %v, first_red %v, suspects %s; want %v, %v, %s",
				when, c["last_green"], c["first_red"], suspectsOf(c), lastGreen, firstRed, suspects)
		}
	}
	w.reported(t, "c3 failed")
	wantBroken("without a good commit", nil, w.c[3], "[3] [] false false")
	w.reported(t, "c1 passed")
	wantBroken("once the first commit passed", w.c[1], w.c[3], "[3 2] [] true false")
	w.reported(t, "c4 failed")
	wantBroken("once a later commit failed too", w.c[1], w.c[3], "[3 2] [] true false")
	w.reported(t, "c3 passed")
	wantBroken("once the commit in between passed", w.c[3], w.c[4], "[4] [] true false")

	c := check(t, w.main(t), "build")
	got := c["suspects"].(map[string]any)["changes"].([]any)[0].(map[string]any)
	author, _ := got["author"].(map[string]any)
	want := map[string]any{"number": 4.0, "ref": "api#4", "title": "change 4", "author": author, "session_id": nil, "landed_sha": w.c[4], "reverted_by": nil}
	if !reflect.DeepEqual(got, want) || author["username"] != "dana" {
		t.Errorf("the suspect is %v, want %v by dana", got, want)
	}

	w.reported(t, "c4 passed")
	if c := check(t, w.main(t), "build"); c["status"] != "passed" || c["last_green"] != nil || c["first_red"] != nil || c["suspects"] != nil {
		t.Errorf("a check that passed is %v, want no suspects", c)
	}
}

func TestHealth_NamesAChangeOnceAndTheCommitsOfNone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	w.landed(t, 1, w.c[2], w.c[3])
	w.reported(t, "c1 passed")
	w.reported(t, "c4 failed")
	if got, want := suspectsOf(check(t, w.main(t), "build")), fmt.Sprintf("[1] [%s] true false", w.c[4]); got != want {
		t.Errorf("the suspects are %s, want %s", got, want)
	}
}

func TestHealth_ReadsAtMostOneHundredCommitsOfARange(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["hundred", "more"]}`)
	w.reported(t, "c4 passed hundred")
	w.reported(t, "c4 passed more")
	commits := w.extend(t, 101)
	w.report(t, commits[100], "hundred", "failed", "")
	w.report(t, commits[101], "more", "failed", "")
	state := w.main(t)
	for _, tc := range []struct {
		check, newest string
		truncated     bool
	}{{"hundred", commits[100], false}, {"more", commits[101], true}} {
		s := check(t, state, tc.check)["suspects"].(map[string]any)
		if got := s["commits"].([]any); len(got) != 100 || got[0] != tc.newest || s["truncated"] != tc.truncated {
			t.Errorf("%s has %d suspects from %v, truncated %v; want 100 from %s, truncated %v", tc.check, len(got), got[0], s["truncated"], tc.newest, tc.truncated)
		}
	}
}

func TestHealth_LeavesOutTheResultsOfCommitsThatLeftTheBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.rules(t, `{"name": "r", "checks": ["build"]}`)
	w.reported(t, "c2 passed")
	w.reported(t, "c3 failed")
	if got := w.main(t); got["state"] != "red" {
		t.Fatalf("main is %v, want it red", got)
	}
	gitrepotest.SetRef(t, w.api, "refs/heads/main", w.c[2])
	if got := w.main(t); got["state"] != "green" || got["head_sha"] != w.c[2] {
		t.Errorf("after main was moved back it is %v, want it green at %s", got, w.c[2])
	}
}

func TestBranchHealth_ListsByBranchAndTheRulesPlace(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if got := w.health(t, ""); len(got) != 0 {
		t.Errorf("without rules the states are %v, want none", got)
	}
	w.rules(t, `{"name": "z", "targets": ["main", "release/*"], "checks": ["build"]}, {"name": "a", "checks": ["e2e"]}, {"name": "gone", "targets": ["gone"], "checks": ["build"]}`)
	var got []string
	for next := "start"; next != ""; {
		query := "?limit=1"
		if next != "start" {
			query += "&cursor=" + next
		}
		status, answer := w.send(t, http.MethodGet, "api/branch-health"+query, w.key, nil)
		items, _ := answer["items"].([]any)
		if status != http.StatusOK || len(items) != 1 {
			t.Fatalf("GET branch-health%s = %d %v, want one state", query, status, answer)
		}
		s := items[0].(map[string]any)
		got = append(got, fmt.Sprint(s["branch"], " ", s["rule"]))
		next, _ = answer["next_cursor"].(string)
	}
	if want := []string{"main z", "main a", "release/1 z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the pages hold %v, want %v", got, want)
	}
	if got := w.health(t, "?branch=release/1"); len(got) != 1 || got[0]["branch"] != "release/1" || got[0]["head_sha"] != w.c[2] {
		t.Errorf("with branch=release/1 the states are %v, want that branch's alone", got)
	}
}

func TestReads_RefuseATokenBoundToAForkOnItsParent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	bound := w.addFork(t, "api--f1")
	for _, path := range []string{"api/branch-health", "api/commits/" + w.c[4] + "/checks"} {
		status, answer := w.send(t, http.MethodGet, path, bound, nil)
		if typ, _ := errorOf(answer); status != http.StatusForbidden || typ != "token_bound" {
			t.Errorf("GET %s = %d %v, want 403 token_bound", path, status, answer)
		}
	}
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
