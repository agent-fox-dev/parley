package e2e

import (
	"fmt"
	"testing"
)

// needsPerson is the type of the event a review agent's question writes.
const needsPerson = "parley.change.needs_person"

// escalated has the review agent ask question on the change number of demo
// from the shell, and returns the id of its verdict.
func (h *lifecycleHub) escalated(t *testing.T, reviewer, number, question string) string {
	t.Helper()
	id, _ := h.mustAs(t, reviewer, "change", "escalate", "demo", number, "--question", question).json(t)["id"].(string)
	if id == "" {
		t.Fatal("change escalate printed no verdict with an id")
	}
	return id
}

// wantReviewed reports an error unless the landing of the change number of
// demo is status and shows the agent sec-review as agent.
func (h *lifecycleHub) wantReviewed(t *testing.T, when, number, status, agent string) {
	t.Helper()
	if gotStatus, _, got := h.reviewed(t, number, "deploy"); gotStatus != status || got != agent {
		t.Errorf("%s the landing of demo#%s is %s with the agent %q, want %s and %s", when, number, gotStatus, got, status, agent)
	}
}

// A review agent that is unsure asks a person. The owner finds the question
// in their inbox; an approval that does not name it leaves the change
// waiting, one that answers it lets the change land without an override.
func TestEscalation_AnAgentsQuestionHoldsAChangeUntilAPersonAnswersIt(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer, _, n := h.openDeployChange(t)
	const question = "Should a failed charge be retried for free?"
	id := h.escalated(t, reviewer, n, question)

	h.wantReviewed(t, "after the question", n, "pending", "needs_person")
	items, _ := h.mustAs(t, h.key, "inbox").json(t)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("the owner's inbox prints %v, want demo#%s alone", items, n)
	}
	reasons, _ := items[0].(map[string]any)["reasons"].([]any)
	if len(reasons) != 1 {
		t.Fatalf("the owner's inbox gives the reasons %v, want the question alone", reasons)
	}
	if r := reasons[0].(map[string]any); r["kind"] != "question" || r["question"] != question || r["approval_id"] != id {
		t.Errorf("the owner's inbox gives the reason %v, want the question with its id %s", r, id)
	}

	h.mustAs(t, h.key, "change", "approve", "demo", n)
	h.wantReviewed(t, "after an approval without an answer", n, "pending", "needs_person")
	h.mustAs(t, h.key, "change", "approve", "demo", n, "--answer", id)
	h.wantReviewed(t, "after the answer", n, "ready", "approved")

	land := h.mustAs(t, h.key, "change", "land", "demo", n).json(t)
	if override, shown := land["override"]; land["status"] != "landed" || !shown || override != nil {
		t.Errorf("change land printed %v, want it landed without an override", land)
	}
	if evs := h.changeEvents(t, n, 0, needsPerson); len(evs) != 1 || evs[0].meta["question"] != question {
		t.Errorf("the event log holds the questions %v, want the one asked", evs)
	}
}

// The target moves after a person has answered an agent's question. The
// rebased change keeps both, so that nobody is asked a second time.
func TestEscalation_AnAnsweredQuestionSurvivesARebase(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer, _, n := h.openDeployChange(t)
	id := h.escalated(t, reviewer, n, "May x be deployed?")
	h.mustAs(t, h.key, "change", "approve", "demo", n, "--answer", id)

	owner := cloneAs(t, h.forkHub, h.key, "demo")
	owner("checkout", "--quiet", "-b", "other")
	commitFile(t, owner, "other.txt", "other\n", "Add other")
	owner("push", "--quiet", "origin", "other")
	other := h.open(t, h.key, "demo", "other", map[string]any{"intent": "why"})
	h.until(t, other, "computed", computed)
	h.mustAs(t, h.key, "change", "land", "demo", other)

	// The author's agent asks for the restack: a version excludes the
	// approvals of the credential that had it made, the owner's among them.
	h.mustAs(t, h.agent, "change", "restack", "demo", n)
	ch := h.until(t, n, "restacked", func(c map[string]any) bool { return c["version"] == 2.0 && computed(c) })
	if v := h.version(t, n, "2"); fmt.Sprint(v["patch_equivalent_to"]) != "1" {
		t.Fatalf("version 2 is %v, want it patch-equivalent to version 1", v)
	}
	h.wantReviewed(t, "after the restack", n, "ready", "approved")
	if next, _ := ch["next"].(map[string]any); next["who"] != "ready" {
		t.Errorf("after the restack next is %v, want the change ready", next)
	}
	if evs := h.changeEvents(t, n, 0, needsPerson, reviewRequested); len(evs) != 2 {
		t.Errorf("the event log holds %v, want the one request and the one question of version 1", typesOf(evs))
	}
	h.mustAs(t, h.key, "change", "land", "demo", n)
	if state := h.read(t, h.key, n)["state"]; state != "landed" {
		t.Errorf("after the land demo#%s is %v, want landed", n, state)
	}
}
