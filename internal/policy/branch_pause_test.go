package policy_test

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/hubtest"
)

// apiPauses is a policy that holds back the changes of api/ while build
// fails on main.
const apiPauses = `{"after_landing": [{"name": "main-build", "checks": ["build"], "pause": true, "paths": ["api/**"], "exclude": ["api/docs/**"]}]}`

// built reports that the check name has status on the commit sha of the
// branch of api.
func (w *world) built(t *testing.T, branch, sha, name, status string) {
	t.Helper()
	r := w.send(t, http.MethodPut, "/api/v1/workspaces/api/commits/"+sha+"/checks/"+name, w.danaKey, map[string]any{"status": status, "branch": branch}, nil)
	if r.status != http.StatusOK {
		t.Fatalf("report %s %s on %s = %d %s, want 200", name, status, branch, r.status, r.body)
	}
}

// landsFile lands a change of its own that adds the file path to main, by
// dana, and returns its number and the commit it made main's head.
func (w *world) landsFile(t *testing.T, branch, path string, adjust ...func(*change.OpenInput)) (number int64, sha string) {
	t.Helper()
	n := w.openTouching(t, branch, path, adjust...)
	w.checked(t, "api", n)
	status, a := w.land(t, "api", n, w.danaKey, nil)
	if status != http.StatusOK || a["status"] != "landed" {
		t.Fatalf("land %s = %d %v, want it landed", change.Ref("api", n), status, a)
	}
	return n, a["landed_sha"].(string)
}

// brokenByLand puts doc as the policy of api, whose build passed on base,
// and lands a change after which build fails: main is red, and the change
// is the suspect. It returns the change and its commit.
func (w *world) brokenByLand(t *testing.T, doc string) (number int64, sha string) {
	t.Helper()
	w.putPolicy(t, doc)
	w.built(t, "main", w.base, "build", "passed")
	number, sha = w.landsFile(t, "culprit", "api/culprit.go")
	w.built(t, "main", sha, "build", "failed")
	return number, sha
}

// pausedBy are the rules in paused of the landing, or of the blocked member
// of an attempt, l.
func pausedBy(t *testing.T, l map[string]any) []string {
	t.Helper()
	list, ok := l["paused"].([]any)
	if !ok {
		t.Fatalf("%v has no list paused", l)
	}
	rules := []string{}
	for _, p := range list {
		rules = append(rules, p.(map[string]any)["rule"].(string))
	}
	return rules
}

// wantPaused checks the status of the landing of the change number of api,
// and the rules that hold it back.
func (w *world) wantPaused(t *testing.T, when string, number int64, status string, rules ...string) {
	t.Helper()
	l := w.landing(t, number)
	if got := pausedBy(t, l); l["status"] != status || !slices.Equal(got, rules) {
		t.Errorf("%s, %s has the landing %v, want %s held by %v", when, change.Ref("api", number), l, status, rules)
	}
}

func TestBranchPause_HoldsBackTheChangesARedRuleSelects(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	commit(t, w.api, "release/1", w.base, map[string]string{"r": "r"})
	_, sha := w.brokenByLand(t, `{
  "rules": [{"name": "vault", "paths": ["api/vault/**"], "require": {"block": true}}, {"name": "reviewed", "paths": ["api/reviewed/**"], "require": {"approvals": 1}}],
  "after_landing": [
    {"name": "main-build", "checks": ["build"], "pause": true, "paths": ["api/**"], "exclude": ["api/docs/**"]},
    {"name": "told-only", "checks": ["build"]},
    {"name": "all", "checks": ["lint"], "pause": true},
    {"name": "fine", "checks": ["fine"], "pause": true},
    {"name": "quiet", "checks": ["never"], "pause": true}]}`)
	w.built(t, "main", sha, "fine", "passed")
	release := func(in *change.OpenInput) { in.TargetBranch = new("release/1") }
	draft := func(in *change.OpenInput) { in.Draft = true }
	rows := []struct {
		name, path string
		adjust     []func(*change.OpenInput)
		status     string
		rules      []string
		// under is the status and the rules once lint fails as well.
		under      string
		underRules []string
	}{
		{"a file the paths select", "api/x.go", nil, change.LandingPending, []string{"main-build"}, change.LandingPending, []string{"main-build", "all"}},
		{"a file they do not", "docs/x.md", nil, change.LandingReady, nil, change.LandingPending, []string{"all"}},
		{"an excluded file", "api/docs/x.md", nil, change.LandingReady, nil, change.LandingPending, []string{"all"}},
		{"another target", "api/y.go", []func(*change.OpenInput){release}, change.LandingReady, nil, change.LandingReady, nil},
		{"one that waits for an approval as well", "api/reviewed/x", nil, change.LandingPending, []string{"main-build"}, change.LandingPending, []string{"main-build", "all"}},
		{"a draft", "api/draft.go", []func(*change.OpenInput){draft}, change.LandingBlocked, []string{"main-build"}, change.LandingBlocked, []string{"main-build", "all"}},
		{"one under a block", "api/vault/x", nil, change.LandingBlocked, []string{"main-build"}, change.LandingBlocked, []string{"main-build", "all"}},
	}
	numbers := make([]int64, len(rows))
	for i, tc := range rows {
		numbers[i] = w.openTouching(t, fmt.Sprint("row-", i), tc.path, tc.adjust...)
		w.checked(t, "api", numbers[i])
		w.wantPaused(t, tc.name, numbers[i], tc.status, tc.rules...)
	}
	held := w.landing(t, numbers[0])
	if len(pausedBy(t, held)) != 1 {
		t.Fatalf("the landing of the held change is %v, want one entry in paused", held)
	}
	pause := held["paused"].([]any)[0].(map[string]any)
	if want := map[string]any{"rule": "main-build", "branch": "main", "checks": []any{"build"}, "since": pause["since"]}; !reflect.DeepEqual(pause, want) || pause["since"] == nil {
		t.Errorf("the change is held by %v, want %v with the time it began", pause, want)
	}
	if reqs := held["requirements"].([]any); len(reqs) != 1 || reqs[0].(map[string]any)["satisfied"] != true {
		t.Errorf("the requirements of the held change are %v, want the default's, satisfied", reqs)
	}
	if got := w.landing(t, numbers[5]); got["reason"] != "draft" {
		t.Errorf("the held draft is blocked for %v, want its being a draft", got["reason"])
	}

	w.built(t, "main", sha, "lint", "failed")
	for i, tc := range rows {
		commit(t, w.api, fmt.Sprint("again-", i), w.base, map[string]string{tc.path: "again"})
		n := w.open(t, "api", fmt.Sprint("again-", i), tc.adjust...).Number
		w.checked(t, "api", n)
		w.wantPaused(t, tc.name+", with two red rules", n, tc.under, tc.underRules...)
	}
}

func TestBranchPause_LetsTheRevertOfASuspectThrough(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"after_landing": [
    {"name": "main-build", "checks": ["build"], "pause": true}, {"name": "main-lint", "checks": ["lint"], "pause": true}]}`)
	innocent, before := w.landsFile(t, "innocent", "api/innocent.go")
	w.built(t, "main", before, "build", "passed")
	suspect, sha := w.landsFile(t, "suspect", "api/suspect.go")
	w.built(t, "main", sha, "build", "failed")
	reverting := func(n int64) func(*change.OpenInput) {
		return func(in *change.OpenInput) { in.Reverts, in.Kind = &n, change.KindRevert }
	}
	repair := w.openTouching(t, "revert-suspect", "api/r1.go", reverting(suspect))
	other := w.openTouching(t, "revert-innocent", "api/r2.go", reverting(innocent))
	w.checked(t, "api", repair)
	w.checked(t, "api", other)
	w.wantPaused(t, "the revert of the suspect", repair, change.LandingReady)
	w.wantPaused(t, "the revert of a change before it", other, change.LandingPending, "main-build")

	w.built(t, "main", before, "lint", "failed")
	if _, _, err := w.policy.Reevaluate(t.Context(), "api", repair); err != nil {
		t.Fatal(err)
	}
	w.wantPaused(t, "the revert of the suspect, once another rule is red for an earlier change", repair, change.LandingPending, "main-lint")
}

func TestBranchPause_AHeldChangeLandsWithAnOverrideAlone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.brokenByLand(t, apiPauses)
	n := w.openTouching(t, "held", "api/x.go", w.byMel)
	w.checked(t, "api", n)
	head := gitrepotest.Refs(t, w.api, "refs/heads/")["main"]

	status, a := w.land(t, "api", n, w.danaKey, nil)
	e, _ := a["error"].(map[string]any)
	attempt, _ := e["details"].(map[string]any)
	blocked, _ := attempt["blocked"].(map[string]any)
	if status != http.StatusConflict || e["error_type"] != "policy_blocked" || attempt["status"] != "blocked" || !reflect.DeepEqual(blocked["paused"], w.landing(t, n)["paused"]) || len(pausedBy(t, blocked)) != 1 {
		t.Errorf("land the held change = %d %v, want 409 policy_blocked with what the landing shows paused", status, a)
	}
	if got := gitrepotest.Refs(t, w.api, "refs/heads/")["main"]; got != head {
		t.Errorf("main moved to %s, want it left at %s", got, head)
	}

	override := map[string]any{"override": map[string]any{"reason": "this is the fix"}}
	if status, a := w.land(t, "api", n, w.melKey, override); status == http.StatusOK {
		t.Errorf("the override of the author, who is not the owner, = %d %v, want it refused", status, a)
	}
	status, a = w.land(t, "api", n, w.danaKey, override)
	if status != http.StatusOK || a["status"] != "landed" || !reflect.DeepEqual(a["override"], override["override"]) {
		t.Errorf("the owner's override = %d %v, want it landed with the reason on record", status, a)
	}
}

func TestBranchPause_JudgesALandByTheBranchAsItIsThen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.brokenByLand(t, apiPauses)
	n := w.openTouching(t, "held", "api/x.go")
	w.checked(t, "api", n)
	w.wantPaused(t, "while main is red", n, change.LandingPending, "main-build")

	// The forced move takes the failed commit off main and tells nobody.
	gitrepotest.SetRef(t, w.api, "refs/heads/main", w.base)
	w.wantPaused(t, "after the move", n, change.LandingPending, "main-build")
	if status, a := w.land(t, "api", n, w.danaKey, nil); status != http.StatusOK || a["status"] != "landed" {
		t.Errorf("land on the branch moved back to a good commit = %d %v, want it landed", status, a)
	}
}

func TestEvaluatePolicy_LeavesTheStateOfTheBranchOut(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.brokenByLand(t, apiPauses)
	n := w.openTouching(t, "held", "api/x.go")
	w.checked(t, "api", n)
	for _, body := range []map[string]any{{"paths": []string{"api/x.go"}}, {"change": n}} {
		r := w.send(t, http.MethodPost, "/api/v1/workspaces/api/policy/evaluate", w.danaKey, body, nil)
		if r.status != http.StatusOK || r.json["status"] != change.LandingReady || len(pausedBy(t, r.json)) != 0 {
			t.Errorf("evaluate %v = %d %s, want it ready with nothing paused", body, r.status, r.body)
		}
	}
}

func TestBranchPause_AReportEvaluatesTheChangesIntoTheBranchAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, apiPauses)
	commit(t, w.api, "release/1", w.base, map[string]string{"r": "r"})
	w.built(t, "main", w.base, "build", "passed")
	_, sha := w.landsFile(t, "culprit", "api/culprit.go")
	release := func(in *change.OpenInput) { in.TargetBranch = new("release/1") }
	first, second := w.openChecked(t, "api/a.go"), w.openChecked(t, "api/b.go")
	docs, elsewhere := w.openChecked(t, "docs/a.md"), w.openChecked(t, "api/c.go", release)

	w.built(t, "main", sha, "build", "failed")
	w.wantPaused(t, "red", first, change.LandingPending, "main-build")
	w.wantPaused(t, "red", second, change.LandingPending, "main-build")
	w.wantPaused(t, "red", docs, change.LandingReady)
	w.wantPaused(t, "red", elsewhere, change.LandingReady)

	seq := w.seq(t)
	w.built(t, "main", sha, "build", "passed")
	for _, n := range []int64{first, second, docs, elsewhere} {
		w.wantPaused(t, "green", n, change.LandingReady)
	}
	for n, want := range map[int64]int{first: 1, second: 1, docs: 0, elsewhere: 0} {
		if got := len(w.readyEvents(t, seq, n)); got != want {
			t.Errorf("the report that repaired main announced %s %d times, want %d", change.Ref("api", n), got, want)
		}
	}
}

func TestBranchPause_AReportFailsWithTheEvaluationItCauses(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sha := w.brokenByLand(t, apiPauses)
	n := w.openChecked(t, "api/x.go")
	seq := w.seq(t)
	w.readyGate.fail.Store(true)
	path := "/api/v1/workspaces/api/commits/" + sha + "/checks/build"
	r := w.send(t, http.MethodPut, path, w.danaKey, map[string]any{"status": "passed"}, nil)
	if e, _ := r.json["error"].(map[string]any); r.status != http.StatusInternalServerError || e["error_type"] != "internal" {
		t.Errorf("the report = %d %s, want 500 internal", r.status, r.body)
	}
	w.wantPaused(t, "after the failed report", n, change.LandingPending, "main-build")
	if events := w.eventsAfter(t, seq, ""); len(events) != 0 {
		t.Errorf("the failed report left the events %v, want none", events)
	}
	health := w.get(t, "/api/v1/workspaces/api/branch-health", w.danaKey)
	if state := health.json["items"].([]any)[0].(map[string]any)["state"]; state != "red" {
		t.Errorf("after the failed report main is %v, want red", state)
	}

	w.readyGate.fail.Store(false)
	w.built(t, "main", sha, "build", "passed")
	w.wantPaused(t, "after the repeated report", n, change.LandingReady)
}

func TestBranchPause_LandsAHeldChangeByItselfOnceTheBranchIsGreen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sha := w.brokenByLand(t, apiPauses)
	n := w.openChecked(t, "api/x.go", func(in *change.OpenInput) { in.AutoLand = new(true) })
	w.wantPaused(t, "while main is red", n, change.LandingPending, "main-build")
	seq := w.seq(t)
	w.built(t, "main", sha, "build", "passed")
	hubtest.Eventually(t, "the held change lands", func() bool { return w.readChange(t, "api", n).State == change.StateLanded })
	if got := len(w.readyEvents(t, seq, n)); got != 1 {
		t.Errorf("the change was announced %d times, want once", got)
	}
	lands := w.get(t, changePath("api", n)+"/lands", w.danaKey).json["items"].([]any)
	if a := lands[0].(map[string]any); len(lands) != 1 || a["trigger"] != "auto_land" || a["override"] != nil {
		t.Errorf("the change has the lands %v, want one by auto_land without an override", lands)
	}
}

func TestBranchPause_ANewPolicyHoldsAndReleasesAtOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.brokenByLand(t, `{"after_landing": [{"name": "main-build", "checks": ["build"]}]}`)
	n := w.openChecked(t, "api/x.go")
	w.wantPaused(t, "under a rule that only tells", n, change.LandingReady)
	for _, tc := range []struct {
		name, doc, status string
		rules             []string
	}{
		{"the rule is given pause", apiPauses, change.LandingPending, []string{"main-build"}},
		{"another rule takes its place", `{"after_landing": [{"name": "other", "checks": ["build"], "pause": true}]}`, change.LandingPending, []string{"other"}},
		{"the rule asks another check", `{"after_landing": [{"name": "other", "checks": ["lint"], "pause": true}]}`, change.LandingReady, nil},
		{"the rule pauses again", apiPauses, change.LandingPending, []string{"main-build"}},
		{"the rule is removed", `{}`, change.LandingReady, nil},
	} {
		w.putPolicy(t, tc.doc)
		w.wantPaused(t, tc.name, n, tc.status, tc.rules...)
	}
}
