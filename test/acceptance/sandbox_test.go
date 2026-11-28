package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/test/acceptance/harness"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Every scenario here runs against a real OpenShell gateway, named by
// harness.Gateway's variable, or is skipped. Each starts its hub with the
// profiles it names and deletes every sandbox it created when it ends.

// gatewayHub starts a hub connected to the gateway, with the [sandbox]
// settings given and the profiles named, and the cast around demo.
func gatewayHub(t *testing.T, settings string, profiles ...string) (*harness.Hub, *harness.Cast) {
	t.Helper()
	hub := harness.Start(t, harness.SandboxOptions(t, settings, profiles...))
	return hub, hub.Cast()
}

// storeSecrets stores the workspace secrets of demo, by name, as its owner.
func storeSecrets(t *testing.T, hub *harness.Hub, cast *harness.Cast, secrets map[string]string) {
	t.Helper()
	for name, value := range secrets {
		hub.CLI(cast.OwnerKey, "secrets", "create", name+"="+value, "--workspace", cast.Demo.Slug).Must(t)
	}
}

// commitIn runs script with sh -c in s's working directory and fails the
// test unless it exits 0.
func commitIn(t *testing.T, s *harness.Sandbox, script string) {
	t.Helper()
	if e := s.Exec("sh", "-c", script); e.ExitCode != 0 {
		t.Fatalf("%q in sandbox %s exited %d:\n%s%s", script, s.ID, e.ExitCode, e.Stdout, e.Stderr)
	}
}

// gitAs is git with an author, which a sandbox's image need not configure.
const gitAs = "git -c user.name=Agent -c user.email=agent@example.test"

// curl asks for target from inside s and returns the exit code.
func curl(s *harness.Sandbox, target string) int {
	return s.Exec("curl", "-fsS", "--max-time", "10", target).ExitCode
}

// proposalFor is the open proposal among items whose rule names host, nil
// when there is none: the host is only inside the rule and its summary.
func proposalFor(items []map[string]any, host string) map[string]any {
	for _, p := range items {
		if p["state"] == "open" && names(p, host) {
			return p
		}
	}
	return nil
}

// names reports whether the rule or the summary of a proposal or a rule
// names host.
func names(obj map[string]any, host string) bool {
	rule, _ := json.Marshal(obj["rule"])
	return strings.Contains(string(rule), host) || strings.Contains(harness.Str(obj["summary"]), host)
}

// openProposal asks for target from inside s, which no rule lets reach it,
// and returns the open proposal the denial raised, once the hub lists it.
func openProposal(t *testing.T, hub *harness.Hub, s *harness.Sandbox, target, host string) map[string]any {
	t.Helper()
	if code := curl(s, target); code == 0 {
		t.Fatalf("sandbox %s reached %s with no rule allowing it", s.ID, target)
	}
	var p map[string]any
	harness.Eventually(t, "an open proposal for "+host+" in sandbox "+s.ID, func() bool {
		p = proposalFor(hub.Get(s.Credential, s.Path("/proposals")).Items(), host)
		return p != nil
	})
	return p
}

// denied reports whether the event log holds parley.sandbox.deny for the
// sandbox s and host.
func denied(t *testing.T, hub *harness.Hub, s *harness.Sandbox, host string) bool {
	t.Helper()
	for _, e := range eventLog(t, hub, s.Credential, "workspace="+s.Workspace+"&types=parley.sandbox.deny", 0) {
		if e["resource_id"] == s.ID && harness.Field(e, "metadata.host") == host {
			return true
		}
	}
	return false
}

func TestSandbox_ForkWithSandboxChecksOutAndPushOpensAChange(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "default")

	r := hub.Call(http.MethodPost, "/api/v1/workspaces/demo/forks", cast.OwnerKey,
		map[string]any{"sandbox": map[string]any{"profile": "default"}})
	fork := harness.Str(harness.Field(r.Body, "workspace.slug"))
	var s *harness.Sandbox
	if obj, ok := r.Body["sandbox"].(map[string]any); ok {
		s = hub.AdoptSandbox(cast.OwnerKey, fork, obj)
	}
	r.Want(t, http.StatusCreated)
	if kind := harness.Field(r.Body, "workspace.kind"); kind != "fork" || s == nil || s.ID == "" {
		t.Fatalf("the fork-create answer holds a workspace of kind %v and the sandbox %v, want a fork and a sandbox:\n%s", kind, s, r.Raw)
	}
	s.WaitReady()

	head := mainHeadOf(t, hub, cast.OwnerKey, fork)
	e := hub.CLI(cast.OwnerKey, "sandbox", "exec", fork, s.ID, "--", "git", "rev-parse", "HEAD")
	if e.Code != 0 || strings.TrimSpace(e.Stdout) != head {
		t.Errorf("git rev-parse HEAD in the sandbox exited %d printing %q, want the fork's main %s:\n%s", e.Code, e.Stdout, head, e.Stderr)
	}
	// The hub requires an intent to open a change.
	push := hub.CLI(cast.OwnerKey, "sandbox", "exec", fork, s.ID, "--", "sh", "-c",
		"echo hi > s.txt && git add s.txt && "+gitAs+" commit -q -m s && "+
			"git push -o parley.change -o 'parley.intent=add s.txt' origin HEAD:refs/heads/work")
	if push.Code != 0 {
		t.Fatalf("the commit and push in the sandbox exited %d:\n%s%s", push.Code, push.Stdout, push.Stderr)
	}
	open := hub.Get(cast.OwnerKey, "/api/v1/workspaces/demo/changes?state=open").Items()
	if len(open) != 1 || harness.Field(open[0], "source.workspace_slug") != fork {
		t.Errorf("demo's open changes are %v, want one whose source workspace is %s", open, fork)
	}
}

func TestSandbox_WorkloadSeesPlaceholdersOnly(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "cred", "exposing")
	values := map[string]string{"MODEL_KEY": "mk-real-value", "DEPLOY_KEY": "dk-real-value"}
	storeSecrets(t, hub, cast, values)

	aliceFork := hub.Fork(cast.OwnerKey, "demo", nil, nil)
	s1 := hub.Sandbox(cast.OwnerKey, aliceFork.Slug, map[string]any{"profile": "cred"})
	env := environment(t, s1)
	var key string
	for _, line := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(line, "PARLEY_API_KEY="); ok {
			key = v
		}
	}
	// The runtime, not the hub, puts the hub credential's placeholder there.
	if key == "" {
		t.Errorf("the sandbox's environment holds no PARLEY_API_KEY, want the hub credential's placeholder:\n%s", env)
	} else if st := hub.Call(http.MethodGet, "/api/v1/user", key, nil).Status; st != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/user with the sandbox's PARLEY_API_KEY answered %d, want 401: it is a real credential", st)
	}
	for name, value := range values {
		if strings.Contains(env, value) {
			t.Errorf("the environment of a sandbox exposing no secret holds the value of %s", name)
		}
	}

	// bob may only read demo, so the parent's secret is not his to expose.
	bobFork := hub.Fork(cast.MemberKey, "demo", nil, nil)
	s2 := hub.Sandbox(cast.MemberKey, bobFork.Slug, map[string]any{"profile": "exposing"})
	if strings.Contains(environment(t, s2), values["DEPLOY_KEY"]) {
		t.Errorf("the environment of the read-only member's sandbox holds the value of the parent's DEPLOY_KEY")
	}
	if got := s2.Get(); strings.Contains(string(got.Raw), "DEPLOY_KEY") {
		t.Errorf("the read-only member's sandbox names an exposed DEPLOY_KEY: %s", got.Raw)
	}
}

func TestSandbox_ExposedSecretIsReadableInsideAndNamedNotShownOutside(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "exposing")
	const value = "dk-real-value"
	storeSecrets(t, hub, cast, map[string]string{"DEPLOY_KEY": value})

	fork := hub.Fork(cast.OwnerKey, "demo", nil, nil)
	s := hub.Sandbox(cast.OwnerKey, fork.Slug, map[string]any{
		"profile": "exposing", "command": []string{"sh", "-c", `echo "$DEPLOY_KEY"; exec sleep 86400`},
	})
	if got := s.Exec("printenv", "DEPLOY_KEY").Stdout; got != value+"\n" {
		t.Errorf("printenv DEPLOY_KEY in the sandbox printed %q, want the secret's value", got)
	}

	created, _ := json.Marshal(eventsOf(eventLog(t, hub, cast.OwnerKey, "workspace="+fork.Slug+"&types=parley.sandbox.create", 0), s.ID))
	for what, doc := range map[string]string{
		"GET /api/v1/sandbox-profiles":    string(hub.Get(cast.OwnerKey, "/api/v1/sandbox-profiles").Raw),
		"the sandbox object":              string(s.Get().Raw),
		"the parley.sandbox.create event": string(created),
	} {
		if !strings.Contains(doc, "DEPLOY_KEY") || strings.Contains(doc, value) {
			t.Errorf("%s names DEPLOY_KEY: %t, holds its value: %t, want named and not shown:\n%s",
				what, strings.Contains(doc, "DEPLOY_KEY"), strings.Contains(doc, value), doc)
		}
	}

	var logs string
	harness.Eventually(t, "the sandbox's stored log to hold the redacted line", func() bool {
		logs = hub.CLI(cast.OwnerKey, "sandbox", "logs", fork.Slug, s.ID).Stdout
		return strings.Contains(logs, "[redacted]")
	})
	if strings.Contains(logs, value) {
		t.Errorf("parley sandbox logs printed the secret's value:\n%s", logs)
	}
}

// environment is what env prints in s, failing the test unless it ran
// and printed the environment.
func environment(t *testing.T, s *harness.Sandbox) string {
	t.Helper()
	e := s.Exec("env")
	if e.ExitCode != 0 || !strings.Contains(e.Stdout, "PATH=") {
		t.Fatalf("env in sandbox %s exited %d printing\n%s%s\nwant 0 and an environment holding PATH", s.ID, e.ExitCode, e.Stdout, e.Stderr)
	}
	return e.Stdout
}

// eventsOf are the events among all whose resource is the sandbox id.
func eventsOf(all []map[string]any, id string) []map[string]any {
	var of []map[string]any
	for _, e := range all {
		if e["resource_id"] == id {
			of = append(of, e)
		}
	}
	return of
}

func TestSandbox_RefusalsCredentialMissingTokenBoundInsufficientScope(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "default", "needs")
	forks := func() int { return len(hub.Get(cast.OwnerKey, "/api/v1/workspaces/demo/forks").Items()) }

	n0 := forks()
	r := hub.Call(http.MethodPost, "/api/v1/workspaces/demo/forks", cast.OwnerKey,
		map[string]any{"sandbox": map[string]any{"profile": "needs"}})
	if obj, ok := r.Body["sandbox"].(map[string]any); ok {
		hub.AdoptSandbox(cast.OwnerKey, harness.Str(harness.Field(r.Body, "workspace.slug")), obj)
	}
	if msg := harness.Str(harness.Field(r.Body, "error.message")); r.Status != http.StatusUnprocessableEntity ||
		r.ErrorType() != "credential_missing" || !strings.Contains(msg, "ABSENT_KEY") {
		t.Errorf("a fork with a sandbox needing an absent secret answered %d %s, want 422 credential_missing naming ABSENT_KEY", r.Status, r.Raw)
	}
	if n := forks(); n != n0 {
		t.Errorf("demo has %d forks after the refused create, want %d: the fork was left behind", n, n0)
	}

	target, host := harness.Page(t)
	f := hub.Fork(cast.OwnerKey, "demo", harness.AgentScopes, nil)
	s := hub.Sandbox(cast.OwnerKey, f.Slug, map[string]any{"profile": "default"})
	scopes, _ := harness.Field(s.Body, "hub_access.scopes").([]any)
	if !slices.Contains(scopes, any("git:write")) || !slices.Contains(scopes, any("changes:write")) {
		t.Fatalf("the sandbox's hub credential holds %v, want git:write and changes:write", scopes)
	}
	p := harness.Str(openProposal(t, hub, s, target, host)["id"])

	a := hub.Call(http.MethodPost, s.Path("/proposals/"+p+"/approve"), f.Token, map[string]any{})
	if a.Status != http.StatusForbidden || a.ErrorType() != "token_bound" {
		t.Errorf("the approval with the fork's bound token answered %d %s, want 403 token_bound", a.Status, a.Raw)
	}
	if proposalFor(hub.Get(cast.OwnerKey, s.Path("/proposals")).Items(), host) == nil {
		t.Errorf("proposal %s is no longer open after the refused approval", p)
	}

	pat := hub.PAT(cast.Alice, []string{"sandboxes:read", "sandboxes:write"})
	x := hub.Call(http.MethodPost, s.Path("/exec"), pat, map[string]any{"command": []string{"touch", "/tmp/ran"}})
	if x.Status != http.StatusForbidden || x.ErrorType() != "insufficient_scope" {
		t.Errorf("an exec with a PAT lacking changes:write answered %d %s, want 403 insufficient_scope", x.Status, x.Raw)
	}
	if code := s.Exec("test", "-e", "/tmp/ran").ExitCode; code == 0 {
		t.Errorf("/tmp/ran exists in the sandbox: the refused exec ran")
	}
}

func TestSandbox_DeniedHostIsReportedAndOpensAfterApproval(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "default")
	target, host := harness.Page(t)
	fork := hub.Fork(cast.OwnerKey, "demo", nil, nil)
	s := hub.Sandbox(cast.OwnerKey, fork.Slug, map[string]any{"profile": "default"})

	if code := curl(s, target); code == 0 {
		t.Fatalf("sandbox %s reached %s with no rule allowing it", s.ID, target)
	}
	harness.EventuallyWithin(t, 20*time.Second, "parley.sandbox.deny for "+host, func() bool { return denied(t, hub, s, host) })
	var p map[string]any
	harness.Eventually(t, "parley sandbox proposals to list an open proposal for "+host, func() bool {
		listed := hub.CLI(cast.OwnerKey, "sandbox", "proposals", fork.Slug, s.ID).Must(t)
		p = proposalFor(objectsOf(listed.JSON(), "items"), host)
		return p != nil
	})
	hub.CLI(cast.OwnerKey, "sandbox", "approve", fork.Slug, s.ID, harness.Str(p["id"]), "--acknowledge-findings").Must(t)
	harness.Eventually(t, "the sandbox to reach "+target+" after the approval", func() bool { return curl(s, target) == 0 })
}

func TestSandbox_WorkspaceRuleAppliesToNewSandboxesOnly(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "default")
	key := cast.OwnerKey
	target, host := harness.Page(t)
	sandboxOn := func(ws string) *harness.Sandbox {
		return hub.Sandbox(key, ws, map[string]any{"profile": "default"})
	}
	s1 := sandboxOn(hub.Fork(key, "demo", nil, nil).Slug)
	s0 := sandboxOn(hub.Fork(key, "demo", nil, nil).Slug)
	p := harness.Str(openProposal(t, hub, s1, target, host)["id"])

	hub.Call(http.MethodPost, s1.Path("/proposals/"+p+"/approve"), key,
		map[string]any{"scope": "workspace", "acknowledge_findings": true}).Want(t, http.StatusOK)
	var rule map[string]any
	rules := objectsOf(hub.CLI(key, "sandbox", "rules", "demo").Must(t).JSON(), "items")
	for _, m := range rules {
		if names(m, host) {
			if rule != nil {
				t.Errorf("demo holds more than one rule for %s: %v", host, rules)
			}
			rule = m
		}
	}
	if rule == nil {
		t.Fatalf("demo's sandbox rules are %v, want one for %s", rules, host)
	}

	for what, s := range map[string]*harness.Sandbox{
		"a new sandbox on demo":       sandboxOn("demo"),
		"a new sandbox on a new fork": sandboxOn(hub.Fork(key, "demo", nil, nil).Slug),
	} {
		if code := curl(s, target); code != 0 {
			t.Errorf("%s did not reach %s under the workspace rule (curl exited %d)", what, target, code)
		}
		if items := hub.Get(key, s.Path("/proposals")).Items(); len(items) != 0 {
			t.Errorf("%s has the proposals %v, want none", what, items)
		}
	}
	if code := curl(s0, target); code == 0 {
		t.Errorf("a sandbox running before the approval reached %s: the rule applied to it", target)
	}
	harness.Eventually(t, "parley.sandbox.deny for the sandbox running before the approval", func() bool { return denied(t, hub, s0, host) })

	hub.CLI(key, "sandbox", "rule-delete", "demo", harness.Str(rule["id"])).Must(t)
	s4 := sandboxOn("demo")
	if code := curl(s4, target); code == 0 {
		t.Errorf("a sandbox created after the rule was deleted reached %s", target)
	}
	harness.Eventually(t, "parley.sandbox.deny for the sandbox created after the delete", func() bool { return denied(t, hub, s4, host) })
}

func TestSandbox_CapacityRefusalNamesTheLimitHit(t *testing.T) {
	harness.Require(t, harness.Gateway)
	t.Parallel()
	limits := []string{"max_per_workspace", "max_sandboxes", "max_per_org", "max_per_user"}
	for _, limit := range limits {
		t.Run(limit, func(t *testing.T) {
			harness.Parallel(t)
			hub, cast := gatewayHub(t, limit+" = 1", "default")
			key := cast.OwnerKey
			// The second request goes where only this limit is reached:
			// demo's family for the workspace limit, another workspace of
			// acme for the hub's and the organization's, and one in alice's
			// own organization for the user's.
			second := "demo"
			switch limit {
			case "max_sandboxes", "max_per_org":
				second = hub.Register(cast.Alice, "other", hub.Origin(), map[string]any{"org_id": "acme"}).Slug
			case "max_per_user":
				second = hub.Workspace(cast.Alice, "solo").Slug
			}
			first := hub.Sandbox(key, "demo", map[string]any{"profile": "default"})

			_, r := hub.TrySandbox(key, second, map[string]any{"profile": "default"})
			msg := harness.Str(harness.Field(r.Body, "error.message"))
			if r.Status != http.StatusTooManyRequests || r.ErrorType() != "sandbox_capacity" || !strings.Contains(msg, limit) {
				t.Errorf("the second sandbox answered %d %s, want 429 sandbox_capacity naming %s", r.Status, r.Raw, limit)
			}
			for _, other := range limits {
				if other != limit && strings.Contains(msg, other) {
					t.Errorf("the refusal %q names %s, want %s only", msg, other, limit)
				}
			}
			if all := hub.Get(hub.AdminToken, "/api/v1/sandboxes").Items(); len(all) != 1 {
				t.Errorf("the hub holds %d sandboxes after the refusal, want 1: %v", len(all), all)
			}

			hub.CLI(key, "sandbox", "delete", "demo", first.ID).Must(t)
			first.WaitState(30*time.Second, "deleted")
			if s, r := hub.TrySandbox(key, second, map[string]any{"profile": "default"}); s == nil {
				t.Errorf("the same request after the delete answered %d %s, want 201", r.Status, r.Raw)
			}
		})
	}
}

func TestSandbox_CheckpointsRestoreAndHubRestart(t *testing.T) {
	harness.Require(t, harness.Gateway)
	t.Parallel()
	// The hub's lifecycle pass runs every minute, so an ending under the
	// profile quick (idle timeout 1m, ttl 3m) is seen up to a minute late.
	endings := []struct {
		name, profile string
		end           func(t *testing.T, hub *harness.Hub, key string, s *harness.Sandbox)
		state, reason string
		limit         time.Duration
	}{
		{"stop", "default", func(t *testing.T, hub *harness.Hub, key string, s *harness.Sandbox) {
			hub.CLI(key, "sandbox", "stop", s.Workspace, s.ID).Must(t)
		}, "stopped", "", time.Minute},
		{"idle", "quick", nil, "stopped", "idle", 4 * time.Minute},
		{"expiry", "quick", keepBusy, "deleted", "expired", 6 * time.Minute},
	}
	for _, e := range endings {
		t.Run(e.name, func(t *testing.T) {
			harness.Parallel(t)
			hub, cast := gatewayHub(t, "", "default", "quick")
			key := cast.OwnerKey
			fork := hub.Fork(key, "demo", nil, nil)
			s := hub.Sandbox(key, fork.Slug, map[string]any{"profile": e.profile})
			uncommitted := "uncommitted in " + s.ID + "\n"
			commitIn(t, s, "echo committed > c.txt && git add c.txt && "+gitAs+" commit -q -m 'Add c.txt' && "+
				"printf '%s' '"+uncommitted+"' > u.txt")

			if e.end != nil {
				e.end(t, hub, key, s)
			}
			ended := s.WaitState(e.limit, e.state)
			if reason := harness.Str(ended["state_reason"]); e.reason != "" && reason != e.reason {
				t.Errorf("the sandbox ended %s with the reason %q, want %q", e.state, reason, e.reason)
			}

			refs := hub.Git("", "", "ls-remote", harness.AuthURL(fork.Remote, key), "refs/parley/sandboxes/"+s.ID+"/*").Must(t).Lines()
			if len(refs) == 0 {
				t.Errorf("the fork has no checkpoint ref under refs/parley/sandboxes/%s/", s.ID)
			}
			n := hub.Sandbox(key, fork.Slug, map[string]any{"profile": "default", "restore_from": s.ID})
			if log := n.Exec("git", "log", "--oneline", "--", "c.txt").Stdout; log == "" {
				t.Errorf("the restored sandbox's history has no commit of c.txt")
			}
			if got := n.Exec("cat", "u.txt").Stdout; got != uncommitted {
				t.Errorf("the restored sandbox's u.txt holds %q, want %q", got, uncommitted)
			}
		})
	}

	t.Run("restart", sandboxOutlivesHubRestart)
}

// keepBusy runs an exec in s every 20 s, which keeps it from going idle,
// until the test ends or an exec is refused.
func keepBusy(t *testing.T, hub *harness.Hub, key string, s *harness.Sandbox) {
	done, stopped := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(done); <-stopped })
	go func() {
		defer close(stopped)
		for {
			r := hub.Call(http.MethodPost, s.Path("/exec"), key, map[string]any{"command": []string{"true"}})
			if r.Status != http.StatusOK {
				return
			}
			select {
			case <-done:
				return
			case <-time.After(20 * time.Second):
			}
		}
	}()
}

// sandboxOutlivesHubRestart stops and starts the hub of a sandbox whose
// main process writes a tick a second, which goes on throughout.
func sandboxOutlivesHubRestart(t *testing.T) {
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "default")
	fork := hub.Fork(cast.OwnerKey, "demo", nil, nil)
	r := hub.Sandbox(cast.OwnerKey, fork.Slug, map[string]any{
		"profile": "default", "command": []string{"sh", "-c", "while true; do date +%s >> /tmp/ticks; sleep 1; done"},
	})
	ticks := func() []string { return r.Exec("cat", "/tmp/ticks").Lines() }
	var before []string
	harness.Eventually(t, "the main process to append ticks", func() bool { before = ticks(); return len(before) >= 3 })

	hub.Stop()
	time.Sleep(5 * time.Second) // the sandbox runs on without its hub
	hub.Start()
	harness.EventuallyWithin(t, 60*time.Second, "the sandbox to be shown ready after the restart", func() bool {
		return hub.Call(http.MethodGet, r.Path(""), cast.OwnerKey, nil).Body["state"] == "ready"
	})

	// The file grows on after the restart only while the main process
	// that writes it lives.
	after := ticks()
	time.Sleep(3 * time.Second)
	if later := ticks(); len(later) <= len(after) {
		t.Errorf("the main process appended no tick in the 3 s after the restart (%d ticks, then %d): it did not survive it", len(after), len(later))
	} else {
		after = later
	}
	if len(after) <= len(before) {
		t.Errorf("the main process appended no tick across the restart: %d before, %d after", len(before), len(after))
	}
	gap := 0
	for i := 1; i < len(after); i++ {
		a, errA := strconv.Atoi(after[i-1])
		b, errB := strconv.Atoi(after[i])
		if errA != nil || errB != nil {
			t.Fatalf("the ticks are not whole seconds: %q", after)
		}
		gap = max(gap, b-a)
	}
	if gap > 5 {
		t.Errorf("the main process's ticks have a gap of %d s, want at most 5: the hub's restart stopped it", gap)
	}
}

func TestSandbox_ListsPageAndTheCreateHonoursIdempotencyKey(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "", "default")
	key, admin := cast.OwnerKey, hub.AdminToken
	fork := hub.Fork(key, "demo", nil, nil).Slug
	sandboxes, rules := "/api/v1/workspaces/"+fork+"/sandboxes", "/api/v1/workspaces/demo/sandbox-rules"

	// The lists that are empty only before the first sandbox.
	for _, l := range []listing{
		{empty: "/api/v1/sandboxes", credential: admin},
		{empty: sandboxes, credential: key},
		{empty: rules, credential: key},
	} {
		assertEmptyList(t, hub, l)
	}

	// Three sandboxes on the fork; the first prints three lines and asks
	// for three hosts no rule allows, the second does neither.
	s1 := hub.Sandbox(key, fork, map[string]any{
		"profile": "default", "command": []string{"sh", "-c", "echo one; echo two; echo three; exec sleep 86400"},
	})
	s2 := hub.Sandbox(key, fork, map[string]any{"profile": "default"})
	hub.Sandbox(key, fork, map[string]any{"profile": "default"})
	for range 3 {
		target, _ := harness.Page(t)
		if code := curl(s1, target); code == 0 {
			t.Fatalf("sandbox %s reached %s with no rule allowing it", s1.ID, target)
		}
	}
	open := func() []map[string]any {
		var open []map[string]any
		for _, p := range hub.Get(key, s1.Path("/proposals")).Items() {
			if p["state"] == "open" {
				open = append(open, p)
			}
		}
		return open
	}
	harness.EventuallyWithin(t, time.Minute, "three open proposals of sandbox "+s1.ID, func() bool { return len(open()) >= 3 })
	logs := s1.Path("/logs?source=process")
	harness.Eventually(t, "the three lines of the main process of sandbox "+s1.ID, func() bool {
		return len(hub.Get(key, logs).Items()) >= 3
	})

	lists := map[string]func() listing{
		"/api/v1/sandboxes":                  func() listing { return listing{path: "/api/v1/sandboxes", credential: admin, id: "id"} },
		"/api/v1/workspaces/:slug/sandboxes": func() listing { return listing{path: sandboxes, credential: key, id: "id"} },
		"/api/v1/workspaces/:slug/sandboxes/:id/logs": func() listing {
			return listing{path: logs, empty: s2.Path("/logs?source=process"), credential: key, id: "line"}
		},
		"/api/v1/workspaces/:slug/sandboxes/:id/proposals": func() listing {
			return listing{path: s1.Path("/proposals"), empty: s2.Path("/proposals"), credential: key, id: "id"}
		},
		// Approved for the workspace, the three proposals are demo's rules.
		"/api/v1/workspaces/:slug/sandbox-rules": func() listing {
			for _, p := range open() {
				hub.Call(http.MethodPost, s1.Path("/proposals/"+harness.Str(p["id"])+"/approve"), key,
					map[string]any{"scope": "workspace", "acknowledge_findings": true}).Want(t, http.StatusOK)
			}
			return listing{path: rules, credential: key, id: "id"}
		},
	}
	// A cursor of another list for each: the hub's list gets the fork's.
	cursorOf := func(path, credential string) string {
		c := harness.Str(hub.Get(credential, withQuery(path, "limit=1")).Body["next_cursor"])
		if c == "" {
			t.Fatalf("GET %s?limit=1 gave no cursor to send to the other lists", path)
		}
		return c
	}
	ofHub, ofFork := cursorOf("/api/v1/sandboxes", admin), cursorOf(sandboxes, key)

	swept := 0
	for _, r := range routes {
		if r.outside != gatewaySwept {
			continue
		}
		swept++
		if r.create {
			assertIdempotent(t, hub, r, creation{
				path: sandboxes, credential: key, body: map[string]any{"profile": "default"},
				count: func() int { return len(walk(t, hub, key, sandboxes)) },
			})
			continue
		}
		list, ok := lists[r.path]
		if !ok {
			t.Errorf("GET %s: the scenario has no listing for this list route", r.path)
			continue
		}
		l := list()
		assertEmptyList(t, hub, l)
		other := ofHub
		if r.path == "/api/v1/sandboxes" {
			other = ofFork
		}
		assertPages(t, hub, r, l, other)
	}
	if swept == 0 {
		t.Fatal("the route table has no sandbox row to sweep")
	}
	// The sandbox the idempotent create made is deleted with the others.
	for _, obj := range walk(t, hub, key, sandboxes) {
		if state := obj["state"]; state == "provisioning" || state == "ready" {
			hub.AdoptSandbox(key, fork, obj)
		}
	}
}

// bearer adds a bearer credential to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// servedTools are the tools agentkit-tools serves, in its order, and
// changingTools those it leaves out under --read-only.
var (
	servedTools = []string{
		"read_file", "write_file", "edit_file", "list_files", "find_files", "search_files", "file_outline",
		"find_symbol", "find_references", "execute", "run_command", "code_search", "code_mode",
	}
	changingTools = []string{"write_file", "edit_file", "execute", "run_command"}
)

// toolNames are the names of the tools a listing over REST answered.
func toolNames(r harness.Response) []string {
	var names []string
	for _, d := range objectsOf(r.Body, "tools") {
		names = append(names, harness.Str(d["name"]))
	}
	return names
}

// indexFiles are the files of the tool server's index in s with their
// inodes and the times they were last written, sorted.
func indexFiles(t *testing.T, s *harness.Sandbox) []string {
	t.Helper()
	e := s.Exec("sh", "-c", "find /tmp/parley-tools/index -type f -exec stat -c '%n %i %y' {} + | sort")
	if e.ExitCode != 0 {
		t.Fatalf("listing the index in sandbox %s exited %d:\n%s%s", s.ID, e.ExitCode, e.Stdout, e.Stderr)
	}
	return e.Lines()
}

func TestSandbox_AHarnessWorksInASandboxThroughItsToolServer(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Require(t, harness.ToolServer)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "max_concurrent_execs = 4", "tools")
	key := cast.OwnerKey
	// The fork's token may change the sandbox and holds every scope of the
	// sandbox's hub credential, so it gets every tool.
	fork := hub.Fork(key, "demo", []string{
		"sandboxes:write", "audit:write", "changes:read", "changes:write", "git:read", "git:write", "sessions:write",
	}, nil)
	s := hub.Sandbox(key, fork.Slug, map[string]any{"profile": "tools"})
	const before, after = "package notes // TODO\n", "package notes // done\n"

	// Over REST: the listing, and a call of a tool that changes the sandbox.
	list := hub.Get(key, s.Path("/tools"))
	if names := toolNames(list); list.Body["set"] != "full" || !slices.Equal(names, servedTools) {
		t.Fatalf("the owner's listing answered the set %v with %v, want full with %v", list.Body["set"], names, servedTools)
	}
	w := hub.Call(http.MethodPost, s.Path("/tools/write_file"), key,
		map[string]any{"input": map[string]any{"path": "notes.go", "content": before}}).Want(t, http.StatusOK)
	if w.Body["ok"] != true {
		t.Fatalf("write_file over REST answered %s, want ok", w.Raw)
	}

	// A caller who may only read gets the tools that change nothing.
	reader := hub.PAT(cast.Alice, []string{"sandboxes:read"})
	var unchanging []string
	for _, name := range servedTools {
		if !slices.Contains(changingTools, name) {
			unchanging = append(unchanging, name)
		}
	}
	list = hub.Get(reader, s.Path("/tools"))
	if names := toolNames(list); list.Body["set"] != "read_only" || !slices.Equal(names, unchanging) {
		t.Errorf("the reader's listing answered the set %v with %v, want read_only with %v", list.Body["set"], names, unchanging)
	}
	r := hub.Call(http.MethodPost, s.Path("/tools/read_file"), reader, map[string]any{"input": map[string]any{"path": "notes.go"}})
	if content := harness.Field(r.Body, "data.content"); r.Status != http.StatusOK || r.Body["ok"] != true || content != strings.TrimSuffix(before, "\n") {
		t.Errorf("read_file as the reader answered %d %s, want 200, ok and the content of notes.go", r.Status, r.Raw)
	}
	if x := hub.Call(http.MethodPost, s.Path("/tools/execute"), reader, map[string]any{"input": map[string]any{"command": "id"}}); x.Status != http.StatusForbidden || x.ErrorType() != "insufficient_scope" {
		t.Errorf("execute as the reader answered %d %s, want 403 insufficient_scope", x.Status, x.Raw)
	}

	// Over MCP: the harness is given the URL and the fork's token alone.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "harness", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: hub.URL(s.Path("/mcp")), HTTPClient: &http.Client{Transport: bearer{fork.Token}},
	}, nil)
	if err != nil {
		t.Fatalf("connect to the sandbox's MCP route: %v", err)
	}
	defer func() { _ = session.Close() }()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list the tools over MCP: %v", err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Equal(names, servedTools) {
		t.Fatalf("the harness listed %v, want %v", names, servedTools)
	}
	call := func(name string, arguments map[string]any) map[string]any {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
		if err != nil || res.IsError {
			raw, _ := json.Marshal(res)
			t.Fatalf("call %s over MCP: %v, %s", name, err, raw)
		}
		data, _ := res.StructuredContent.(map[string]any)
		return data
	}
	if found := call("code_search", map[string]any{"query": "TODO"}); !strings.Contains(fmt.Sprint(found["files"]), "notes.go") {
		t.Errorf("code_search for TODO answered %v, want a match in notes.go", found)
	}
	built := indexFiles(t, s)
	if len(built) == 0 {
		t.Errorf("/tmp/parley-tools/index holds no file after a search: the index was not kept")
	}
	call("code_search", map[string]any{"query": "notes"})
	if kept := indexFiles(t, s); !slices.Equal(kept, built) {
		t.Errorf("the second search wrote the index again:\n%s\nbefore it:\n%s", strings.Join(kept, "\n"), strings.Join(built, "\n"))
	}
	call("edit_file", map[string]any{"path": "notes.go", "edits": []map[string]any{{"old_string": "// TODO", "new_string": "// done"}}})
	// While a call runs, its request file is there to be looked at.
	x := call("execute", map[string]any{"command": "stat -c %u /tmp/parley-tools/requests/*.json && id -u"})
	if owners := strings.Fields(harness.Str(x["output"])); len(owners) != 2 || owners[0] != owners[1] {
		t.Errorf("the request file's owner and the workload user are %q, want one request file owned by the user the tool runs as", x["output"])
	}

	var called []string
	for _, e := range eventsOf(eventLog(t, hub, key, "workspace="+fork.Slug+"&types=parley.sandbox.tool_call", 0), s.ID) {
		if harness.Field(e, "metadata.via") != "mcp" {
			continue
		}
		called = append(called, harness.Str(harness.Field(e, "metadata.tool")))
		if harness.Field(e, "metadata.set") != "full" || harness.Field(e, "metadata.ok") != true {
			t.Errorf("the event %v, want a successful call with the full set", e["metadata"])
		}
	}
	if want := []string{"code_search", "code_search", "edit_file", "execute"}; !slices.Equal(called, want) {
		t.Errorf("the event log holds the calls over MCP %v, want %v", called, want)
	}
	if left := s.Exec("sh", "-c", "ls -A /tmp/parley-tools/requests; find . -path ./.git -prune -o -name '*parley-tools*' -print"); strings.TrimSpace(left.Stdout) != "" {
		t.Errorf("the sandbox holds request files, or files of the tools in its working directory:\n%s", left.Stdout)
	}

	// The checkpoint saves the working directory, where only the edit is.
	saved := hub.Call(http.MethodPost, s.Path("/checkpoint"), key, map[string]any{}).Want(t, http.StatusOK)
	refs, _ := harness.Field(saved.Body, "checkpoint.refs").([]any)
	if len(refs) != 1 {
		t.Fatalf("the checkpoint stored the refs %v, want one: %s", refs, saved.Raw)
	}
	ref, _ := refs[0].(map[string]any)
	repo := t.TempDir()
	hub.Git(repo, "", "init", "-q").Must(t)
	hub.Git(repo, "", "fetch", "-q", harness.AuthURL(fork.Remote, key), "refs/parley/sandboxes/"+s.ID+"/"+harness.Str(ref["branch"])).Must(t)
	if got := hub.Git(repo, "", "show", "FETCH_HEAD:notes.go").Must(t).Stdout; got != after {
		t.Errorf("notes.go in the checkpoint holds %q, want the edit %q", got, after)
	}
	head := hub.Git(repo, "", "diff", "--name-only", "FETCH_HEAD~1", "FETCH_HEAD").Must(t).Lines()
	if !slices.Equal(head, []string{"notes.go"}) {
		t.Errorf("the checkpoint's commit of the uncommitted changes holds %v, want notes.go alone", head)
	}
}

// toolResult is the result of a tool call as parley mcp sends it: the text
// of its first content, the JSON object {ok, data, error, detail}.
type toolResult struct {
	OK     bool           `json:"ok"`
	Data   map[string]any `json:"data"`
	Error  string         `json:"error"`
	Detail string         `json:"detail"`
	// Text is the result's whole text, which for code_mode holds what the
	// script returned.
	Text string `json:"-"`
}

// callTool calls the tool name of an MCP session with arguments, failing
// the test when no result came.
func callTool(t *testing.T, session *mcp.ClientSession, stderr fmt.Stringer, name string, arguments map[string]any) toolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("call %s: %v\nstderr of parley mcp:\n%s", name, err, stderr)
	}
	var r toolResult
	for _, c := range res.Content {
		if text, isText := c.(*mcp.TextContent); isText {
			r.Text += text.Text
		}
	}
	_ = json.Unmarshal([]byte(r.Text), &r)
	r.OK = !res.IsError
	return r
}

// A developer starts parley mcp for a fork and its sandbox, whose tools the
// real tool server serves, and one script of the agent works in the
// sandbox and on the hub.
func TestSandbox_OneScriptOfParleyMCPWorksInASandboxAndOnTheHub(t *testing.T) {
	harness.Require(t, harness.Gateway)
	harness.Require(t, harness.ToolServer)
	harness.Parallel(t)
	hub, cast := gatewayHub(t, "max_concurrent_execs = 4", "tools")
	key := cast.OwnerKey
	fork := hub.Fork(key, "demo", nil, nil)
	s := hub.Sandbox(key, fork.Slug, map[string]any{"profile": "tools"})

	cmd, stderr := hub.CLICommand(key, "mcp", "--workspace", fork.Slug, "--sandbox", s.ID)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "harness", Version: "1"}, nil).
		Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect to parley mcp: %v\nstderr:\n%s", err, stderr)
	}
	defer func() { _ = session.Close() }()

	// Every definition of the tool server is one the session can serve.
	// Its code_mode is left to the session's, which also runs commands.
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list the tools of parley mcp: %v\nstderr:\n%s", err, stderr)
	}
	served := map[string]int{}
	for _, tool := range listed.Tools {
		served[tool.Name]++
	}
	for _, name := range servedTools {
		if served[name] != 1 {
			t.Errorf("the session lists the sandbox's tool %s %d times, want once", name, served[name])
		}
	}
	if served["change_show"] != 1 || len(listed.Tools) <= len(servedTools) {
		t.Fatalf("the session lists %d tools, change_show %d times; want the commands beside the sandbox's tools", len(listed.Tools), served["change_show"])
	}

	const before, after = "package notes // TODO\n", "package notes // done\n"
	if w := callTool(t, session, stderr, "write_file", map[string]any{"path": "notes.go", "content": before}); !w.OK {
		t.Fatalf("write_file answered %s, want ok", w.Text)
	}
	script := callTool(t, session, stderr, "code_mode", map[string]any{"script": `
def main():
    found = search_files(pattern="TODO")
    edited = edit_file(path="notes.go", edits=[{"old_string": "// TODO", "new_string": "// done"}])
    ran = execute(command="grep -q done notes.go && git add notes.go && ` + gitAs + ` commit -q -m notes && git push -q -o parley.change -o 'parley.intent=finish the notes' origin HEAD:refs/heads/work")
    change = change_show(slug="demo", number="1")
    for r in [found, edited, ran, change]:
        if is_error(r):
            return "failed: " + str(r)
    return "found=" + str(found) + " ran=" + str(ran) + " state=" + change["state"] + " from=" + change["source"]["workspace_slug"]
`})
	if !script.OK || !strings.Contains(script.Text, "notes.go") || !strings.Contains(script.Text, "state=open from="+fork.Slug) {
		t.Fatalf("the script returned %s; want the match in notes.go and the open change of %s\nstderr:\n%s", script.Text, fork.Slug, stderr)
	}
	// The push from the sandbox carried the edit to the hub.
	repo := t.TempDir()
	hub.Git(repo, "", "init", "-q").Must(t)
	hub.Git(repo, "", "fetch", "-q", harness.AuthURL(fork.Remote, key), "refs/heads/work").Must(t)
	if got := hub.Git(repo, "", "show", "FETCH_HEAD:notes.go").Must(t).Stdout; got != after {
		t.Errorf("notes.go on the fork's branch work holds %q, want the edit %q", got, after)
	}

	// parley mcp sends no bound with a call, so the hub ends one that
	// takes longer than a minute, and the session goes on.
	began := time.Now()
	slow := callTool(t, session, stderr, "execute", map[string]any{"command": "sleep 100", "timeout_s": 120})
	if took := time.Since(began); slow.OK || slow.Error != "timeout" || took < 55*time.Second || took > 90*time.Second {
		t.Errorf("a command of 100 s answered %s after %s, want the failed result timeout after a minute", slow.Text, took.Round(time.Second))
	}
	if r := callTool(t, session, stderr, "read_file", map[string]any{"path": "notes.go"}); !r.OK || !strings.Contains(r.Text, "// done") {
		t.Errorf("read_file after the call that timed out answered %s, want the edited notes.go", r.Text)
	}

	var called []string
	for _, e := range eventsOf(eventLog(t, hub, key, "workspace="+fork.Slug+"&types=parley.sandbox.tool_call", 0), s.ID) {
		called = append(called, harness.Str(harness.Field(e, "metadata.tool")))
		if harness.Field(e, "metadata.via") != "rest" || harness.Field(e, "metadata.set") != "full" {
			t.Errorf("the event %v, want a call over REST with the full set", e["metadata"])
		}
	}
	if want := []string{"write_file", "search_files", "edit_file", "execute", "execute", "read_file"}; !slices.Equal(called, want) {
		t.Errorf("the event log holds the sandbox tool calls %v, want %v", called, want)
	}
}
