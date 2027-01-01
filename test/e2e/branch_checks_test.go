package e2e

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/land"
)

// afterLanding replaces demo's policy with one that asks nothing of a
// change and judges main by the check build, and returns a token as a
// runner has it, which reports checks and reads changes.
func (h *lifecycleHub) afterLanding(t *testing.T) string {
	t.Helper()
	policy := map[string]any{"after_landing": []map[string]any{{"name": "main-build", "targets": []string{"main"}, "checks": []string{"build"}}}}
	if status, body := h.Call(t, http.MethodPut, "/api/v1/workspaces/demo/policy", h.key, policy); status != http.StatusOK {
		t.Fatalf("PUT demo's policy = %d %s, want 200", status, body)
	}
	return h.IssuePAT(t, identity.PATSpec{UserID: h.user, Permissions: []string{"checks:write", "changes:read"}})
}

// landedFile lands a change of its own that adds file to main and returns
// its number and the commit it made main's head.
func (h *lifecycleHub) landedFile(t *testing.T, file string) (number, sha string) {
	t.Helper()
	h.commitOnBranch(t, "add-"+file, file, file+"\n", "Add "+file)
	n := h.open(t, h.key, "demo", "add-"+file, map[string]any{"intent": "why"})
	h.until(t, n, "computed", computed)
	status, a := h.land(t, h.key, n, "")
	if status != http.StatusOK || a["status"] != land.StatusLanded {
		t.Fatalf("the land of demo#%s = %d %v, want 200 landed", n, status, a)
	}
	return n, str(a, "landed_sha")
}

// built reports, as the runner with its token, that build has status on
// the commit sha.
func (h *lifecycleHub) built(t *testing.T, runner, sha, status string) {
	t.Helper()
	r := h.runAs(t, runner, "land", "check", "demo", sha, "build", "--status", status)
	if r.code != 0 || str(r.json(t), "status") != status || str(r.json(t), "branch") != "main" {
		t.Fatalf("land check %s %s exited %d with %s %s, want 0 and the result on main", sha, status, r.code, r.stdout, r.stderr)
	}
}

// wantHealth checks that land health --fail-on-red exits with code and
// shows main in state, with the changes suspects suspected.
func (h *lifecycleHub) wantHealth(t *testing.T, when, runner string, code int, state string, suspects ...string) {
	t.Helper()
	r := h.runAs(t, runner, "land", "health", "demo", "--fail-on-red")
	items, _ := r.json(t)["items"].([]any)
	if r.code != code || len(items) != 1 {
		t.Fatalf("%s, land health exited %d with %s %s, want %d and one state", when, r.code, r.stdout, r.stderr, code)
	}
	main := items[0].(map[string]any)
	var got []string
	check := main["checks"].([]any)[0].(map[string]any)
	if s, ok := check["suspects"].(map[string]any); ok {
		for _, c := range s["changes"].([]any) {
			got = append(got, fmt.Sprint(c.(map[string]any)["number"]))
		}
	}
	if main["branch"] != "main" || main["state"] != state || !slices.Equal(got, suspects) {
		t.Errorf("%s, main is %v with the suspects %v, want %s with %v", when, main["state"], got, state, suspects)
	}
}

// wantBranchEvents checks how many events say that main broke and that it
// is good again.
func (h *lifecycleHub) wantBranchEvents(t *testing.T, red, green int) {
	t.Helper()
	reds, greens := h.logged(t, "parley.branch.red"), h.logged(t, "parley.branch.green")
	if len(reds) != red || len(greens) != green {
		t.Errorf("the log holds the events %v and %v, want %d that main is red and %d that it is green", reds, greens, red, green)
	}
}

// Two changes land whose own checks passed, and the build of main after
// the second fails: the runner's report names that change, its revert lands
// while main is red, and the next build makes main green again.
func TestBranchChecks_AFailedBuildNamesTheChangeThatBrokeTheBranch(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	runner := h.afterLanding(t)
	_, good := h.landedFile(t, "good.txt")
	broke, bad := h.landedFile(t, "bad.txt")
	h.built(t, runner, good, "passed")
	h.wantHealth(t, "after the first build", runner, 0, "green")
	h.built(t, runner, bad, "failed")
	h.wantHealth(t, "after the second build", runner, 3, "red", broke)
	h.wantBranchEvents(t, 1, 0)

	r := h.runAs(t, h.key, "change", "revert", "demo", broke)
	if r.code != 0 {
		t.Fatalf("change revert exited %d: %s", r.code, r.stderr)
	}
	m := fmt.Sprint(r.json(t)["number"])
	h.until(t, m, "computed", computed)
	l := h.runAs(t, h.key, "change", "land", "demo", m, "--wait")
	if l.code != 0 || l.json(t)["status"] != land.StatusLanded {
		t.Fatalf("change land of the revert exited %d with %s %s, want 0 and a landed attempt", l.code, l.stdout, l.stderr)
	}
	h.wantHealth(t, "once the revert landed", runner, 3, "red", broke)
	h.built(t, runner, str(l.json(t), "landed_sha"), "passed")
	h.wantHealth(t, "after the revert's build", runner, 0, "green")
	h.wantBranchEvents(t, 1, 1)
}

// A runner that built only the last of three landed commits learns that
// each of them can have broken main, and narrows that down with a build in
// the middle.
func TestBranchChecks_AResultInBetweenNarrowsTheSuspects(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	runner := h.afterLanding(t)
	h.built(t, runner, refHead(t, h.workspaceHub, "demo", "main", h.key), "passed")
	first, _ := h.landedFile(t, "one.txt")
	second, middle := h.landedFile(t, "two.txt")
	third, last := h.landedFile(t, "three.txt")
	h.built(t, runner, last, "failed")
	h.wantHealth(t, "after the last build", runner, 3, "red", third, second, first)
	h.built(t, runner, middle, "passed")
	h.wantHealth(t, "after the build in the middle", runner, 3, "red", third)
	h.wantBranchEvents(t, 1, 0)
}
