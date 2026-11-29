package policy_test

import (
	"context"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/policy"
)

// reevaluated evaluates the change number of api again and returns the
// landing GET then answers.
func (w *world) reevaluated(t *testing.T, number int64) map[string]any {
	t.Helper()
	if _, _, err := w.policy.Reevaluate(context.Background(), "api", number); err != nil {
		t.Fatalf("Reevaluate %d: %v", number, err)
	}
	return w.landing(t, number)
}

// agentStatuses are the agents of the requirement of rule in res, nil when
// it has no such requirement.
func agentStatuses(res policy.Result, rule string) []policy.AgentStatus {
	for _, r := range res.Requirements {
		if r.Rule == rule {
			return r.Agents
		}
	}
	return nil
}

func TestAgents_ARequirementShowsTheVerdictOfEachAgentItsRuleNames(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, sec := w.agent(t, w.dana, "sec")
	_, rev := w.agent(t, w.dana, "rev")
	w.putPolicy(t, `{"rules": [{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["sec", "rev"]}}]}`)
	n := w.openPushedFiles(t, "work", map[string]string{"deploy/a.yaml": "a: 1\n", "docs/a.md": "work\n"}).number
	first := w.readChange(t, "api", n).HeadSHA

	if l := w.landing(t, n); !reflect.DeepEqual(agentsOf(l, "default"), []any{}) {
		t.Errorf("the default's requirement has the agents %v, want []", agentsOf(l, "default"))
	}
	var revApproval string
	for _, s := range []struct {
		name string
		// act gives or withdraws a verdict; nil for the change as opened.
		act        func(t *testing.T)
		want       []any
		wantStatus string
	}{
		{"no verdict", nil, agentEntries("sec", "pending", "rev", "pending"), change.LandingPending},
		{"sec approves", func(t *testing.T) { w.give(t, n, sec, approves) }, agentEntries("sec", "approved", "rev", "pending"), change.LandingPending},
		{"rev rejects", func(t *testing.T) { w.give(t, n, rev, rejects) }, agentEntries("sec", "approved", "rev", "rejected"), change.LandingPending},
		{"rev approves instead", func(t *testing.T) { revApproval = w.give(t, n, rev, approves)["id"].(string) },
			agentEntries("sec", "approved", "rev", "approved"), change.LandingReady},
		{"rev withdraws", func(t *testing.T) {
			if r := w.withdraw(t, n, revApproval, rev); r.status != http.StatusNoContent {
				t.Fatalf("withdraw = %d %s, want 204", r.status, r.body)
			}
		}, agentEntries("sec", "approved", "rev", "pending"), change.LandingPending},
		{"a version that is patch-equivalent to none", func(t *testing.T) { w.edited(t, "work", "deploy/a.yaml") },
			agentEntries("sec", "pending", "rev", "pending"), change.LandingPending},
	} {
		if s.act != nil {
			s.act(t)
		}
		l := w.landing(t, n)
		if got := agentsOf(l, "deploy"); !reflect.DeepEqual(got, s.want) || l["status"] != s.wantStatus || l["reason"] != nil {
			t.Errorf("%s: the requirement deploy has the agents %v in a landing %v with reason %v, want %v in a %s one with none",
				s.name, got, l["status"], l["reason"], s.want, s.wantStatus)
		}
	}

	// The re-evaluation answers what it stored, and a land of version 1 is
	// judged with the verdicts on version 1.
	res, _, err := w.policy.Reevaluate(ctx, "api", n)
	if want := []policy.AgentStatus{{Username: "sec", Status: "pending"}, {Username: "rev", Status: "pending"}}; err != nil ||
		!reflect.DeepEqual(agentStatuses(res, "deploy"), want) || !reflect.DeepEqual(agentStatuses(res, "default"), []policy.AgentStatus{}) {
		t.Errorf("Reevaluate = %+v, %v; want deploy with %+v and the default with no agent", res, err, want)
	}
	res, _, err = w.policy.JudgeVersion(ctx, "api", n, 1, w.base, first)
	if want := []policy.AgentStatus{{Username: "sec", Status: "approved"}, {Username: "rev", Status: "pending"}}; err != nil ||
		!reflect.DeepEqual(agentStatuses(res, "deploy"), want) || res.Status != change.LandingPending {
		t.Errorf("JudgeVersion of version 1 = %+v, %v; want pending, deploy with %+v", res, err, want)
	}
}

func TestAgents_ACarriedVerdictGivesTheStatusUnlessTheRuleWantsFreshAgents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fresh bool
		// verdict is the one sec gives on version 1, and given sec's entry
		// there, in a landing of the status givenStatus.
		verdict            map[string]any
		given, givenStatus string
		// want is sec's entry on the patch-equivalent version 2, in a
		// landing of the status wantStatus.
		want, wantStatus string
	}{
		{"a carried verdict counts", false, approves, "approved", change.LandingReady, "approved", change.LandingReady},
		{"fresh agents", true, approves, "approved", change.LandingReady, "pending", change.LandingPending},
		{"a carried rejection counts", false, rejects, "rejected", change.LandingPending, "rejected", change.LandingPending},
		{"fresh agents drop a carried rejection", true, rejects, "rejected", change.LandingPending, "pending", change.LandingPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			_, sec := w.agent(t, w.dana, "sec")
			w.putPolicy(t, `{"default": {"agents": ["sec"], "fresh_agents": `+strconv.FormatBool(tc.fresh)+`}}`)
			p := w.openPushed(t, "work")
			w.give(t, p.number, sec, tc.verdict)
			if l := w.landing(t, p.number); l["status"] != tc.givenStatus || !reflect.DeepEqual(agentsOf(l, "default"), agentEntries("sec", tc.given)) {
				t.Fatalf("landing of version 1 after the verdict of sec = %v, want %s with sec %s", l, tc.givenStatus, tc.given)
			}

			w.record(t, "work", w.rebased(t, "work", map[string]string{"work.txt": "work\n"}), change.KindRebase, w.danaCaller())
			if v := w.readChange(t, "api", p.number).Version; v != 2 {
				t.Fatalf("the change is at version %d, want 2", v)
			}
			l := w.landing(t, p.number)
			if got := agentsOf(l, "default"); !reflect.DeepEqual(got, agentEntries("sec", tc.want)) || l["status"] != tc.wantStatus {
				t.Errorf("landing of version 2 = %v, want %s with sec %s", l, tc.wantStatus, tc.want)
			}
			w.give(t, p.number, sec, approves)
			if l := w.landing(t, p.number); l["status"] != change.LandingReady || !reflect.DeepEqual(agentsOf(l, "default"), agentEntries("sec", "approved")) {
				t.Errorf("landing after sec approved version 2 itself = %v, want ready with sec approved", l)
			}
		})
	}
}

func TestAgents_AUsernameThatNamesNoAssignedAgentIsPending(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// gone makes sec no agent assigned to api, and deleted reports
		// whether the agent is deleted by it.
		gone    func(t *testing.T, w *world)
		deleted bool
	}{
		{"the assignment is removed", func(t *testing.T, w *world) { w.remove(t, "/api/v1/workspaces/api/agents/sec", w.danaKey) }, false},
		{"the agent is deleted", func(t *testing.T, w *world) { w.remove(t, "/api/v1/user/agents/sec", w.danaKey) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			_, sec := w.agent(t, w.dana, "sec")
			w.putPolicy(t, `{"default": {"agents": ["sec"]}}`)
			// One change of api's own, and one from a task fork into api:
			// for both the assignment to api is the one that matters.
			changes := []int64{w.openTouching(t, "own", "own.txt"),
				w.openTouching(t, "forked", "forked.txt", func(in *change.OpenInput) { in.SourceWorkspace = "api--f1" })}
			// each asserts sec's entry and the landing's status on both.
			each := func(when, status, landing string, landingOf func(*testing.T, int64) map[string]any) {
				t.Helper()
				for _, n := range changes {
					l := landingOf(t, n)
					if got := agentsOf(l, "default"); !reflect.DeepEqual(got, agentEntries("sec", status)) || l["status"] != landing {
						t.Errorf("%s, change %d: landing %v, want %s with sec %s", when, n, l, landing, status)
					}
				}
			}
			for _, n := range changes {
				w.give(t, n, sec, approves)
			}
			each("after sec approved", "approved", change.LandingReady, w.landing)

			tc.gone(t, w)
			each("once sec is gone", "pending", change.LandingPending, w.landing)
			if !tc.deleted {
				w.remove(t, "/api/v1/user/agents/sec", w.danaKey)
			}

			// An agent created later under the username inherits nothing.
			_, later := w.agent(t, w.mel, "sec")
			each("with a new agent named sec", "pending", change.LandingPending, w.reevaluated)
			for _, n := range changes {
				w.give(t, n, later, approves)
			}
			each("after the new sec approved", "approved", change.LandingReady, w.landing)
		})
	}
}

func TestAgents_AgentsAndPeopleCountApart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	// old is a person while the policy is written, and an agent after it.
	person := w.CreateUser(t, "old")
	w.putPolicy(t, `{"rules": [
{"name": "a", "paths": ["a/**"], "require": {"approvals": 1, "approvers": ["member"]}},
{"name": "b", "paths": ["b/**"], "require": {"approvals": 1, "approvers": ["user:old", "member"]}},
{"name": "c", "paths": ["c/**"], "require": {"approvals": 1, "approvers": ["owner"], "agents": ["sec"]}}]}`)
	var org string
	if err := w.Store.Main().QueryRow(`SELECT id FROM orgs WHERE name = 'old'`).Scan(&org); err != nil {
		t.Fatal(err)
	}
	w.remove(t, "/api/v1/users/"+person, w.Token)
	w.remove(t, "/api/v1/orgs/"+org, w.Token)
	_, old := w.agent(t, w.dana, "old")
	// opened is a change that touches the paths of a, b and c.
	opened := func(t *testing.T, branch string) int64 {
		t.Helper()
		return w.openPushedFiles(t, branch, map[string]string{"a/a.txt": branch + "\n", "b/b.txt": branch + "\n", "c/c.txt": branch + "\n"}).number
	}

	// state is, of a requirement, the approvals counted, whether it is
	// satisfied and sec's status where the rule names it.
	type state struct {
		counted   any
		satisfied any
		sec       any
	}
	expect := func(t *testing.T, n int64, when string, want map[string]state, wantStatus string) {
		t.Helper()
		l := w.landing(t, n)
		got := map[string]state{}
		for _, rule := range []string{"a", "b", "c"} {
			req := requirementFor(l, rule)
			approvals, _ := req["approvals"].(map[string]any)
			s := state{counted: approvals["counted"], satisfied: req["satisfied"]}
			if agents, _ := req["agents"].([]any); len(agents) == 1 {
				s.sec = agents[0].(map[string]any)["status"]
			}
			got[rule] = s
		}
		if !reflect.DeepEqual(got, want) || l["status"] != wantStatus {
			t.Errorf("%s: requirements %+v in a %v landing, want %+v in a %s one", when, got, l["status"], want, wantStatus)
		}
	}

	t.Run("the approval of an agent counts toward no approver form", func(t *testing.T) {
		n := opened(t, "approved")
		w.give(t, n, sec, approves)
		w.give(t, n, old, approves)
		expect(t, n, "after sec and old approved", map[string]state{
			"a": {0.0, false, nil}, "b": {0.0, false, nil}, "c": {0.0, false, "approved"}}, change.LandingPending)
		w.give(t, n, w.melKey, approves)
		expect(t, n, "after the member mel approved", map[string]state{
			"a": {1.0, true, nil}, "b": {1.0, true, nil}, "c": {0.0, false, "approved"}}, change.LandingPending)
	})
	t.Run("the rejection of an agent holds back only the requirement that names it", func(t *testing.T) {
		n := opened(t, "rejected")
		w.give(t, n, w.melKey, approves)
		w.give(t, n, w.danaKey, approves)
		w.give(t, n, sec, approves)
		expect(t, n, "before a rejection", map[string]state{
			"a": {2.0, true, nil}, "b": {2.0, true, nil}, "c": {1.0, true, "approved"}}, change.LandingReady)
		w.give(t, n, old, rejects)
		expect(t, n, "after old, which no rule names as an agent, rejected", map[string]state{
			"a": {2.0, true, nil}, "b": {2.0, true, nil}, "c": {1.0, true, "approved"}}, change.LandingReady)
		w.give(t, n, sec, rejects)
		expect(t, n, "after sec rejected", map[string]state{
			"a": {2.0, true, nil}, "b": {2.0, true, nil}, "c": {1.0, false, "rejected"}}, change.LandingPending)
	})
	t.Run("the verdict of a person changes no entry of agents", func(t *testing.T) {
		n := opened(t, "person")
		expect(t, n, "before a verdict", map[string]state{
			"a": {0.0, false, nil}, "b": {0.0, false, nil}, "c": {0.0, false, "pending"}}, change.LandingPending)
		w.give(t, n, w.danaKey, approves)
		w.give(t, n, w.melKey, approves)
		expect(t, n, "after the owner approved with an API key, and a member", map[string]state{
			"a": {2.0, true, nil}, "b": {2.0, true, nil}, "c": {1.0, false, "pending"}}, change.LandingPending)
		w.give(t, n, sec, rejects)
		w.give(t, n, w.danaKey, rejects)
		w.give(t, n, w.danaKey, approves)
		expect(t, n, "after the owner rejected and approved again beside sec's rejection", map[string]state{
			"a": {2.0, true, nil}, "b": {2.0, true, nil}, "c": {1.0, false, "rejected"}}, change.LandingPending)
	})
}
