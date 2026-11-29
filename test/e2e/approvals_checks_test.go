package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
)

// reviewPolicy asks one approval of the owner and the check test of every
// change of demo.
var reviewPolicy = map[string]any{
	"default": map[string]any{"approvals": 1, "approvers": []string{"owner"}, "checks": []string{"test"}},
}

// setReviewPolicy sets reviewPolicy on demo as the developer.
func (h *lifecycleHub) setReviewPolicy(t *testing.T) {
	t.Helper()
	if status, body := h.Call(t, http.MethodPut, "/api/v1/workspaces/demo/policy", h.key, reviewPolicy); status != http.StatusOK {
		t.Fatalf("PUT demo's policy = %d %s, want 200", status, body)
	}
}

// requirement is the one requirement of the landing of the change number
// of demo, with the landing's status.
func (h *lifecycleHub) requirement(t *testing.T, number string) (status string, counted any, checks string) {
	t.Helper()
	landing, _ := h.read(t, h.key, number)["landing"].(map[string]any)
	reqs, _ := landing["requirements"].([]any)
	if len(reqs) != 1 {
		t.Fatalf("the landing of demo#%s is %v, want one requirement", number, landing)
	}
	req := reqs[0].(map[string]any)
	approvals, _ := req["approvals"].(map[string]any)
	raw, _ := json.Marshal(req["checks"])
	status, _ = landing["status"].(string)
	return status, approvals["counted"], string(raw)
}

// items are the items of the list GET path answers the developer.
func (h *lifecycleHub) items(t *testing.T, path string) []map[string]any {
	t.Helper()
	list, _ := h.get(t, path)["items"].([]any)
	out := []map[string]any{}
	for _, it := range list {
		out = append(out, it.(map[string]any))
	}
	return out
}

// A review agent reports the check the policy asks for with a token that
// can only report checks, the agent cannot certify its own change with the
// token bound to its fork, and the owner's approval from the shell makes
// the change ready; both commands that list the evidence show it.
func TestApprovalsChecks_ACheckReportAndTheOwnersApprovalMakeAChangeReady(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	h.setReviewPolicy(t)
	agent := cloneAs(t, h.forkHub, h.agent, "demo--t1")
	agent("checkout", "--quiet", "-b", "feat")
	commitFile(t, agent, "b.txt", "b\n", "Add b")
	agent("push", "--quiet", "origin", "feat")
	n := h.open(t, h.agent, "demo--t1", "feat", map[string]any{"intent": "why"})
	if status, _, _ := h.requirement(t, n); status != "pending" {
		t.Fatalf("demo#%s opened with landing %s, want pending", n, status)
	}
	ci := h.IssuePAT(t, identity.PATSpec{UserID: h.user, Permissions: []string{"checks:write"}, CreatedAt: time.Now()})

	check := h.runAs(t, ci, "change", "check", "demo", n, "test", "--status", "passed")
	if check.code != 0 || check.json(t)["status"] != "passed" {
		t.Fatalf("change check exited %d with %s %s, want 0 and the passed check", check.code, check.stdout, check.stderr)
	}
	if status, _, _ := h.requirement(t, n); status != "pending" {
		t.Errorf("after the check report the landing is %s, want pending until an approval counts", status)
	}
	status, body := h.Call(t, http.MethodPost, "/api/v1/workspaces/demo/changes/"+n+"/approvals", h.agent, map[string]any{"verdict": "approve"})
	if status != http.StatusForbidden || (writeAnswer{json: decoded(t, body)}).errorType() != "token_bound" {
		t.Errorf("the fork token's verdict = %d %s, want 403 token_bound", status, body)
	}

	approve := h.runAs(t, h.key, "change", "approve", "demo", n)
	if approve.code != 0 || !reflect.DeepEqual(approve.json(t)["counts_for"], []any{"default"}) {
		t.Fatalf("change approve exited %d with %s %s, want 0 and counts_for [default]", approve.code, approve.stdout, approve.stderr)
	}
	if status, counted, named := h.requirement(t, n); status != "ready" || counted != float64(1) || named != `[{"name":"test","status":"passed"}]` {
		t.Errorf("the landing is %s with %v counted and checks %s, want ready, 1 and test passed", status, counted, named)
	}

	approvals := h.runAs(t, h.key, "change", "approvals", "demo", n)
	items, _ := approvals.json(t)["items"].([]any)
	if approvals.code != 0 || len(items) != 1 {
		t.Fatalf("change approvals exited %d with %s, want 0 and the owner's verdict alone", approvals.code, approvals.stdout)
	}
	verdict := items[0].(map[string]any)
	if str(verdict, "by", "actor_id") != h.user || !reflect.DeepEqual(verdict["counts_for"], []any{"default"}) {
		t.Errorf("change approvals listed %v, want the owner's verdict counting for default", verdict)
	}
	checks := h.runAs(t, h.key, "change", "checks", "demo", n)
	results, _ := checks.json(t)["items"].([]any)
	if checks.code != 0 || len(results) != 1 || results[0].(map[string]any)["name"] != "test" || results[0].(map[string]any)["status"] != "passed" {
		t.Errorf("change checks exited %d with %s, want 0 and test passed", checks.code, checks.stdout)
	}
	if got := typesOf(h.changeEvents(t, n, 0, "parley.change.check", "parley.change.approve", "parley.change.reject")); !reflect.DeepEqual(got, []string{"parley.change.check", "parley.change.approve"}) {
		t.Errorf("the evidence events of demo#%s = %v, want the check and then the approval", n, got)
	}
}

// The verdicts and the check result of a change follow a rebase that keeps
// its content, so it stays ready, and are left behind by a commit that
// changes it, which leaves the change pending; the evidence of the earlier
// versions stays readable.
func TestApprovalsChecks_EvidenceSurvivesAPureRebaseAndNotAContentChange(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	h.setReviewPolicy(t)
	agentpat := h.IssuePAT(t, identity.PATSpec{UserID: h.user, CreatedAt: time.Now(),
		Permissions: []string{"changes:read", "changes:write", "changes:approve", "git:write", "checks:write"}})
	commits := "/api/v1/workspaces/demo/scm/commits"
	work := scmWrite(t, h.workspaceHub, http.MethodPost, commits, agentpat, map[string]any{
		"branch": "work", "base_ref": "main", "message": "Add work",
		"operations": []map[string]any{{"op": "put", "path": "work.txt", "content": "work\n"}},
	})
	if work.status != http.StatusCreated {
		t.Fatalf("the commit creating work = %d %s, want 201", work.status, work.body)
	}
	n := h.open(t, agentpat, "demo", "work", map[string]any{"intent": "why"})
	approvals := "/workspaces/demo/changes/" + n + "/approvals"
	checks := "/workspaces/demo/changes/" + n + "/checks"
	send := func(credential, method, path string, body map[string]any) {
		t.Helper()
		if status, raw := h.Call(t, method, "/api/v1"+path, credential, body); status/100 != 2 {
			t.Fatalf("%s %s = %d %s, want success", method, path, status, raw)
		}
	}

	send(agentpat, http.MethodPost, approvals, map[string]any{"verdict": "approve"})
	if _, counted, _ := h.requirement(t, n); counted != float64(0) {
		t.Errorf("after the agent approved with the token that created the version, %v counted, want 0", counted)
	}
	send(agentpat, http.MethodPut, checks+"/test", map[string]any{"status": "passed"})
	// The owner's API key replaces the verdict the owner's agent token gave,
	// one verdict per user and version; the member's, which no approver
	// form of the policy names, is the second verdict the rebase carries.
	send(h.key, http.MethodPost, approvals, map[string]any{"verdict": "approve"})
	send(h.memberKey, http.MethodPost, approvals, map[string]any{"verdict": "approve"})
	if status, counted, _ := h.requirement(t, n); status != "ready" || counted != float64(1) {
		t.Fatalf("after the owner approved, the landing is %s with %v counted, want ready with 1", status, counted)
	}

	main := scmWrite(t, h.workspaceHub, http.MethodPost, commits, h.key, map[string]any{
		"branch": "main", "expected_head_sha": refHead(t, h.workspaceHub, "demo", "main", h.key), "message": "Elsewhere",
		"operations": []map[string]any{{"op": "put", "path": "other.txt", "content": "other\n"}},
	})
	if main.status != http.StatusCreated {
		t.Fatalf("the owner's commit on main = %d %s, want 201", main.status, main.body)
	}
	if rb := scmWrite(t, h.workspaceHub, http.MethodPost, "/api/v1/workspaces/demo/scm/rebase", agentpat,
		map[string]any{"branch": "work", "onto": "main"}); rb.status != http.StatusOK || rb.json["status"] != "rebased" {
		t.Fatalf("the rebase of work = %d %s, want 200 rebased", rb.status, rb.body)
	}
	h.until(t, n, "reached version 2", func(c map[string]any) bool { return c["version"] == float64(2) })
	if pe := h.version(t, n, "2")["patch_equivalent_to"]; pe != float64(1) {
		t.Errorf("version 2 is patch-equivalent to %v, want 1", pe)
	}
	carried := h.items(t, approvals+"?version=2")
	if len(carried) != 2 || carried[0]["carried_from"] != float64(1) || carried[1]["carried_from"] != float64(1) {
		t.Errorf("the verdicts on version 2 are %v, want both carried from 1", carried)
	}
	if current := h.items(t, checks); len(current) != 1 || current[0]["name"] != "test" || current[0]["version"] != float64(1) || current[0]["status"] != "passed" {
		t.Errorf("the checks of version 2 are %v, want test passed on version 1", current)
	}
	if status, _, _ := h.requirement(t, n); status != "ready" {
		t.Errorf("after the pure rebase the landing is %s, want ready", status)
	}

	edit := scmWrite(t, h.workspaceHub, http.MethodPost, commits, agentpat, map[string]any{
		"branch": "work", "expected_head_sha": refHead(t, h.workspaceHub, "demo", "work", h.key), "message": "Change work",
		"operations": []map[string]any{{"op": "put", "path": "work.txt", "content": "work, changed\n"}},
	})
	if edit.status != http.StatusCreated {
		t.Fatalf("the content change on work = %d %s, want 201", edit.status, edit.body)
	}
	h.until(t, n, "reached version 3", func(c map[string]any) bool { return c["version"] == float64(3) })
	if v3, current := h.items(t, approvals+"?version=3"), h.items(t, checks); len(v3) != 0 || len(current) != 0 {
		t.Errorf("version 3 has verdicts %v and checks %v, want none of either", v3, current)
	}
	if status, counted, named := h.requirement(t, n); status != "pending" || counted != float64(0) || named != `[{"name":"test","status":"pending"}]` {
		t.Errorf("after the content change the landing is %s with %v counted and checks %s, want pending, 0 and test pending", status, counted, named)
	}
	for _, v := range []string{"1", "2"} {
		if got := h.items(t, approvals+"?version="+v); len(got) != 2 {
			t.Errorf("the verdicts on version %s are %v, want the two still readable", v, got)
		}
		if got := h.items(t, checks+"?version="+v); len(got) != 1 || got[0]["status"] != "passed" {
			t.Errorf("the checks of version %s are %v, want test passed still readable", v, got)
		}
	}
}

// mustAs is runAs of a command that must exit 0.
func (h *lifecycleHub) mustAs(t *testing.T, credential string, args ...string) ran {
	t.Helper()
	r := h.runAs(t, credential, args...)
	if r.code != 0 {
		t.Fatalf("parley %v exited %d; stderr = %q", args, r.code, r.stderr)
	}
	return r
}

// addReviewer has the developer, from the shell, create the agent
// sec-review, mint a token for it that reads changes and gives verdicts,
// and assign it to demo, the order a policy that names it needs. It returns
// the token's value.
func (h *lifecycleHub) addReviewer(t *testing.T) string {
	t.Helper()
	h.mustAs(t, h.key, "agent", "create", "sec-review")
	token, _ := h.mustAs(t, h.key, "agent", "token", "create", "sec-review", "--name", "ci",
		"--permissions", "changes:read,changes:approve,git:read,workspaces:read").json(t)["token"].(string)
	if token == "" {
		t.Fatal("agent token create printed no token value")
	}
	h.mustAs(t, h.key, "workspace", "agent", "add", "demo", "sec-review")
	return token
}

// setPolicy has the developer set doc as the policy of demo from a file,
// and returns the revision the command printed.
func (h *lifecycleHub) setPolicy(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return h.mustAs(t, h.key, "policy", "set", "demo", "--file", file).json(t)
}

// reviewed is what the requirement of rule shows in the landing of the
// change number of demo: the landing's status, the approvals counted and
// the status of the agent sec-review, "" when the requirement does not show
// exactly that one agent.
func (h *lifecycleHub) reviewed(t *testing.T, number, rule string) (status string, counted any, reviewer string) {
	t.Helper()
	landing, _ := h.read(t, h.key, number)["landing"].(map[string]any)
	reqs, _ := landing["requirements"].([]any)
	status, _ = landing["status"].(string)
	for _, r := range reqs {
		req, _ := r.(map[string]any)
		if req["rule"] != rule {
			continue
		}
		approvals, _ := req["approvals"].(map[string]any)
		if agents, _ := req["agents"].([]any); len(agents) == 1 {
			if entry, _ := agents[0].(map[string]any); entry["username"] == "sec-review" {
				reviewer, _ = entry["status"].(string)
			}
		}
		return status, approvals["counted"], reviewer
	}
	t.Fatalf("the landing of demo#%s is %v, want a requirement of %s", number, landing, rule)
	return "", nil, ""
}

// deployNeedsReview is a policy whose rule deploy needs the agent
// sec-review.
var deployNeedsReview = map[string]any{"rules": []map[string]any{
	{"name": "deploy", "paths": []string{"deploy/**"}, "require": map[string]any{"agents": []string{"sec-review"}}},
}}

// openDeployChange has the developer set deployNeedsReview on demo, once the
// reviewer is assigned, and a contributor's agent open a change of demo from
// its fork that touches deploy/. It returns the reviewer's token, the
// revision policy set printed and the change's number, once the change's
// mergeability is computed.
func (h *lifecycleHub) openDeployChange(t *testing.T) (reviewer string, revision map[string]any, number string) {
	t.Helper()
	reviewer = h.addReviewer(t)
	revision = h.setPolicy(t, deployNeedsReview)
	agent := cloneAs(t, h.forkHub, h.agent, "demo--t1")
	agent("checkout", "--quiet", "-b", "feat")
	if err := os.MkdirAll(filepath.Join(strings.TrimSpace(agent("rev-parse", "--show-toplevel")), "deploy"), 0o700); err != nil {
		t.Fatal(err)
	}
	commitFile(t, agent, "deploy/x", "x\n", "Add deploy/x")
	agent("push", "--quiet", "origin", "feat")
	number = h.open(t, h.agent, "demo--t1", "feat", map[string]any{"intent": "why"})
	h.until(t, number, "computed", computed)
	return reviewer, revision, number
}

// A developer names a review agent in the policy of a part of the
// repository; a change touching it waits for that agent, and the agent's
// approval from the shell, with its own token, makes it ready and has it
// announced once.
func TestApprovalsChecks_ARequiredAgentsApprovalMakesAChangeReady(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer, _, n := h.openDeployChange(t)

	rules, _ := h.mustAs(t, h.key, "policy", "get", "demo").json(t)["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("policy get printed the rules %v, want deploy alone", rules)
	}
	deploy, _ := rules[0].(map[string]any)
	require, _ := deploy["require"].(map[string]any)
	if deploy["name"] != "deploy" || !reflect.DeepEqual(require["agents"], []any{"sec-review"}) || require["fresh_agents"] != false {
		t.Errorf("policy get printed the rule %v, want deploy with agents [sec-review] and fresh_agents false", deploy)
	}
	if status, _, agent := h.reviewed(t, n, "deploy"); status != "pending" || agent != "pending" {
		t.Fatalf("demo#%s opened with landing %s and the agent %q, want both pending", n, status, agent)
	}
	if ready := h.changeEvents(t, n, 0, change.EventReady); len(ready) != 0 {
		t.Errorf("demo#%s was announced landable before the agent approved: %v", n, ready)
	}
	if diff := h.runAs(t, reviewer, "change", "diff", "demo", n); diff.code != 0 || !strings.Contains(diff.stdout, "deploy/x") {
		t.Errorf("change diff with the agent's token exited %d with %s %s, want 0 and the diff of deploy/x", diff.code, diff.stdout, diff.stderr)
	}

	approve := h.runAs(t, reviewer, "change", "approve", "demo", n)
	if approve.code != 0 || !reflect.DeepEqual(approve.json(t)["counts_for"], []any{"deploy"}) {
		t.Fatalf("change approve with the agent's token exited %d with %s %s, want 0 and counts_for [deploy]", approve.code, approve.stdout, approve.stderr)
	}
	if status, counted, agent := h.reviewed(t, n, "deploy"); status != "ready" || agent != "approved" || counted != float64(0) {
		t.Errorf("after the agent approved the landing is %s with the agent %q and %v approvals counted, want ready, approved and 0", status, agent, counted)
	}
	h.until(t, n, "announced landable", func(map[string]any) bool { return len(h.changeEvents(t, n, 0, change.EventReady)) > 0 })
	if ready := h.changeEvents(t, n, 0, change.EventReady); len(ready) != 1 {
		t.Errorf("the ready events of demo#%s = %v, want one", n, ready)
	}
}

// The owner's approval counts as a person's and never as the agent's, so
// the change still waits for the agent. The agent's verdict follows a
// rebase that keeps the content, unless the policy asks for a verdict on
// the version itself, which the agent then gives.
func TestApprovalsChecks_APersonCannotStandInForARequiredAgentAndARebaseFollowsFreshAgents(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer := h.addReviewer(t)
	policy := func(fresh bool) map[string]any {
		return map[string]any{"default": map[string]any{
			"approvals": 1, "approvers": []string{"owner"}, "agents": []string{"sec-review"}, "fresh_agents": fresh}}
	}
	h.setPolicy(t, policy(false))
	agentpat := h.IssuePAT(t, identity.PATSpec{UserID: h.user, CreatedAt: time.Now(),
		Permissions: []string{"changes:read", "changes:write", "git:write"}})
	commits := "/api/v1/workspaces/demo/scm/commits"
	work := scmWrite(t, h.workspaceHub, http.MethodPost, commits, agentpat, map[string]any{
		"branch": "work", "base_ref": "main", "message": "Add work",
		"operations": []map[string]any{{"op": "put", "path": "work.txt", "content": "work\n"}},
	})
	if work.status != http.StatusCreated {
		t.Fatalf("the commit creating work = %d %s, want 201", work.status, work.body)
	}
	n := h.open(t, agentpat, "demo", "work", map[string]any{"intent": "why"})
	approve := func(who, credential string) {
		t.Helper()
		if r := h.runAs(t, credential, "change", "approve", "demo", n); r.code != 0 {
			t.Fatalf("change approve by %s exited %d: %s", who, r.code, r.stderr)
		}
	}
	want := func(when, status string, counted float64, agent string) {
		t.Helper()
		if gotStatus, gotCounted, gotAgent := h.reviewed(t, n, "default"); gotStatus != status || gotCounted != counted || gotAgent != agent {
			t.Errorf("%s the landing is %s with %v approvals counted and the agent %q, want %s, %v and %s",
				when, gotStatus, gotCounted, gotAgent, status, counted, agent)
		}
	}

	approve("the owner", h.key)
	want("after the owner's approval alone", "pending", 1, "pending")
	approve("the agent", reviewer)
	want("after the agent's approval", "ready", 1, "approved")

	main := scmWrite(t, h.workspaceHub, http.MethodPost, commits, h.key, map[string]any{
		"branch": "main", "expected_head_sha": refHead(t, h.workspaceHub, "demo", "main", h.key), "message": "Elsewhere",
		"operations": []map[string]any{{"op": "put", "path": "other.txt", "content": "other\n"}},
	})
	if main.status != http.StatusCreated {
		t.Fatalf("the owner's commit on main = %d %s, want 201", main.status, main.body)
	}
	if rb := scmWrite(t, h.workspaceHub, http.MethodPost, "/api/v1/workspaces/demo/scm/rebase", agentpat,
		map[string]any{"branch": "work", "onto": "main"}); rb.status != http.StatusOK || rb.json["status"] != "rebased" {
		t.Fatalf("the rebase of work = %d %s, want 200 rebased", rb.status, rb.body)
	}
	h.until(t, n, "reached version 2", func(c map[string]any) bool { return c["version"] == float64(2) })
	if pe := h.version(t, n, "2")["patch_equivalent_to"]; pe != float64(1) {
		t.Fatalf("version 2 is patch-equivalent to %v, want 1", pe)
	}
	want("after the pure rebase, at version 2,", "ready", 1, "approved")

	if rev := h.setPolicy(t, policy(true)); rev["revision"] != float64(2) {
		t.Fatalf("policy set printed %v, want revision 2", rev)
	}
	want("once the policy wants a fresh verdict of the agent", "pending", 1, "pending")
	approve("the agent, of version 2", reviewer)
	want("after the agent approved version 2", "ready", 1, "approved")
}

// A change is ready on the review agent's approval when the owner shuts the
// agent out of the workspace: the change waits again for the agent the
// policy still names, a land is refused, and the owner lands it with an
// override and a reason, which the land attempt records.
func TestApprovalsChecks_AnOverrideLandsPastARemovedReviewer(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer, revision, n := h.openDeployChange(t)
	h.mustAs(t, reviewer, "change", "approve", "demo", n)
	if status, _, agent := h.reviewed(t, n, "deploy"); status != "ready" || agent != "approved" {
		t.Fatalf("after the agent approved the landing is %s with the agent %q, want ready and approved", status, agent)
	}

	h.mustAs(t, h.key, "workspace", "agent", "remove", "demo", "sec-review")

	if status, _, agent := h.reviewed(t, n, "deploy"); status != "pending" || agent != "pending" {
		t.Errorf("after the removal the landing is %s with the agent %q, want both pending", status, agent)
	}
	if got := h.mustAs(t, h.key, "policy", "get", "demo").json(t); !reflect.DeepEqual(got, revision) || got["revision"] != float64(1) {
		t.Errorf("after the removal policy get printed %v, want revision 1 as policy set printed it, naming sec-review: %v", got, revision)
	}

	refused := h.runAs(t, h.key, "change", "land", "demo", n, "--wait")
	if refused.code == 0 || refused.errorType(t) != "policy_blocked" {
		t.Errorf("change land without an override exited %d with %s %s, want a failure of type policy_blocked", refused.code, refused.stdout, refused.stderr)
	}
	if c := h.read(t, h.key, n); c["state"] != "open" {
		t.Fatalf("after the refused land demo#%s is %v, want open", n, c["state"])
	}

	landed := h.runAs(t, h.key, "change", "land", "demo", n, "--override", "hotfix", "--wait")
	if landed.code != 0 {
		t.Fatalf("change land --override exited %d: %s", landed.code, landed.stderr)
	}
	a := landed.json(t)
	if a["status"] != "landed" || str(a, "override", "reason") != "hotfix" {
		t.Errorf("change land --override printed %s, want a landed attempt with the override reason hotfix", landed.stdout)
	}
	shown := h.mustAs(t, h.key, "land", "show", "demo", str(a, "id")).json(t)
	if shown["status"] != "landed" || str(shown, "override", "reason") != "hotfix" {
		t.Errorf("land show printed %v, want the landed attempt with the override reason hotfix", shown)
	}
	if c := h.read(t, h.key, n); c["state"] != "landed" || str(c, "landed", "land_id") != str(a, "id") {
		t.Errorf("demo#%s is %v with landed %v, want landed by the attempt %v", n, c["state"], c["landed"], a["id"])
	}
}
