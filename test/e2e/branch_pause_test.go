package e2e

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/land"
)

// redMain gives demo a policy that holds back the changes of api/ while
// build fails on main, lets a change land after which it does, and returns
// the runner's token and that change.
func (h *lifecycleHub) redMain(t *testing.T) (runner, broke string) {
	t.Helper()
	policy := map[string]any{"after_landing": []map[string]any{{"name": "main-build", "checks": []string{"build"}, "pause": true, "paths": []string{"api/**"}}}}
	if status, body := h.Call(t, http.MethodPut, "/api/v1/workspaces/demo/policy", h.key, policy); status != http.StatusOK {
		t.Fatalf("PUT demo's policy = %d %s, want 200", status, body)
	}
	runner = h.IssuePAT(t, identity.PATSpec{UserID: h.user, Permissions: []string{"checks:write", "changes:read"}})
	h.built(t, runner, refHead(t, h.workspaceHub, "demo", "main", h.key), "passed")
	broke, sha := h.landedFile(t, "api/broken.txt")
	h.built(t, runner, sha, "failed")
	return runner, broke
}

// opened opens a change that adds file, with the members more, and waits
// until its mergeability is known.
func (h *lifecycleHub) opened(t *testing.T, file string, more map[string]any) string {
	t.Helper()
	h.commitOnBranch(t, "add-"+file, file, file+"\n", "Add "+file)
	more["intent"] = "why"
	n := h.open(t, h.key, "demo", "add-"+file, more)
	h.until(t, n, "computed", computed)
	return n
}

// held reports whether the change c is pending with main-build in paused
// and waits for the hub.
func held(c map[string]any) bool {
	l := c["landing"].(map[string]any)
	paused := l["paused"].([]any)
	return l["status"] == "pending" && len(paused) == 1 && str(paused[0].(map[string]any), "rule") == "main-build" && str(c, "next", "who") == "hub"
}

// blamed are the changes that parley inbox lists for having broken main.
func (h *lifecycleHub) blamed(t *testing.T) []string {
	t.Helper()
	r := h.runAs(t, h.key, "inbox", "--as", "author")
	if r.code != 0 {
		t.Fatalf("inbox exited %d: %s", r.code, r.stderr)
	}
	var out []string
	for _, e := range r.json(t)["items"].([]any) {
		e := e.(map[string]any)
		if str(e["reasons"].([]any)[0].(map[string]any), "kind") == "broke_branch" {
			out = append(out, fmt.Sprint(e["number"]))
		}
	}
	return out
}

// The build of main fails after a land: the changes of api/ are held, one
// of docs/ lands, the author finds the culprit in the inbox and reverts
// it, and the next good build lets the held change land by itself.
func TestBranchPause_HeldChangesLandByThemselvesOnceTheBranchIsRepaired(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	runner, broke := h.redMain(t)
	waits := h.opened(t, "api/next.txt", map[string]any{"auto_land": true})
	docs := h.opened(t, "docs/a.txt", map[string]any{})
	if c := h.read(t, h.key, waits); !held(c) {
		t.Fatalf("while main is red the change of api/ is %v, want it held for the hub", c)
	}
	if r := h.runAs(t, h.key, "change", "land", "demo", docs, "--wait"); r.code != 0 {
		t.Fatalf("change land of the docs exited %d with %s %s, want it landed", r.code, r.stdout, r.stderr)
	}
	if got := h.blamed(t); !slices.Equal(got, []string{broke}) {
		t.Errorf("the inbox blames %v, want %s", got, broke)
	}

	r := h.runAs(t, h.key, "change", "revert", "demo", broke)
	if r.code != 0 {
		t.Fatalf("change revert exited %d: %s", r.code, r.stderr)
	}
	revert := fmt.Sprint(r.json(t)["number"])
	h.until(t, revert, "computed", computed)
	l := h.runAs(t, h.key, "change", "land", "demo", revert, "--wait")
	if l.code != 0 || l.json(t)["status"] != land.StatusLanded {
		t.Fatalf("change land of the revert exited %d with %s %s, want it landed while main is red", l.code, l.stdout, l.stderr)
	}
	if got := h.blamed(t); got != nil {
		t.Errorf("once the revert landed the inbox blames %v, want nobody", got)
	}
	if c := h.read(t, h.key, waits); !held(c) {
		t.Errorf("before the next build the change of api/ is %v, want it held still", c)
	}

	h.built(t, runner, str(l.json(t), "landed_sha"), "passed")
	h.until(t, waits, "landed", func(c map[string]any) bool { return c["state"] == "landed" })
	attempts := h.get(t, "/workspaces/demo/changes/"+waits+"/lands")["items"].([]any)
	if a := attempts[0].(map[string]any); len(attempts) != 1 || a["trigger"] != land.TriggerAutoLand || a["override"] != nil {
		t.Errorf("the held change has the lands %v, want one by auto_land without an override", attempts)
	}
	var order []string
	for _, n := range []string{broke, docs, revert, waits} {
		order = append(order, str(h.read(t, h.key, n), "landed", "sha"))
	}
	if got := strings.Fields(git(t, h.repo("demo"), "rev-list", "--reverse", "--first-parent", "-4", "main")); !slices.Equal(got, order) {
		t.Errorf("main ends with %v, want the lands of the broken change, the docs, the revert and the held change, %v", got, order)
	}
}

// A change repairs main without reverting anything: it is held like every
// other, and the owner lands it with an override, which holds for it alone.
func TestBranchPause_AnOwnersOverrideLandsAFix(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	h.redMain(t)
	fix, other := h.opened(t, "api/fix.txt", map[string]any{}), h.opened(t, "api/other.txt", map[string]any{})
	if c := h.read(t, h.key, fix); !held(c) {
		t.Fatalf("while main is red the fix is %v, want it held for the hub", c)
	}
	if r := h.runAs(t, h.key, "change", "land", "demo", fix, "--wait"); r.code == 0 || !strings.Contains(r.stderr, "policy_blocked") {
		t.Errorf("change land without an override exited %d with %s %s, want policy_blocked", r.code, r.stdout, r.stderr)
	}
	r := h.runAs(t, h.key, "change", "land", "demo", fix, "--override", "repairs the build", "--wait")
	if r.code != 0 || r.json(t)["status"] != land.StatusLanded || str(r.json(t), "override", "reason") != "repairs the build" {
		t.Errorf("change land --override exited %d with %s %s, want it landed with the reason on record", r.code, r.stdout, r.stderr)
	}
	if c := h.read(t, h.key, other); !held(c) {
		t.Errorf("after the override the other change is %v, want it held still", c)
	}
}
