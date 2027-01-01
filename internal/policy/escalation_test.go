package policy_test

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
)

// eventNeedsPerson is the type of the event a question writes.
const eventNeedsPerson = "parley.change.needs_person"

// asks is the body of an agent's question on the current version.
func asks(question string) map[string]any {
	return map[string]any{"verdict": "needs_person", "question": question}
}

// answering is body with the questions it answers.
func answering(body map[string]any, questions ...string) map[string]any {
	return map[string]any{"verdict": body["verdict"], "answers": questions}
}

// ask has the agent with token ask question on the current version of the
// change number of api, and returns the id of its verdict.
func (w *world) ask(t *testing.T, number int64, token, question string) string {
	t.Helper()
	return w.give(t, number, token, asks(question))["id"].(string)
}

// waiting is the entry of an agent whose question id is open.
func waiting(username, id, question string) map[string]any {
	return map[string]any{"username": username, "status": "needs_person", "approval_id": id, "question": question}
}

// done is the entry of an agent with the status.
func done(username, status string) map[string]any {
	return map[string]any{"username": username, "status": status}
}

// wantAgents reports an error unless the landing of the change number of
// api has status and the requirement of rule shows the agents entries.
func (w *world) wantAgents(t *testing.T, when string, number int64, status, rule string, entries ...any) {
	t.Helper()
	l := w.landing(t, number)
	if got := agentsOf(l, rule); l["status"] != status || !reflect.DeepEqual(got, entries) {
		t.Errorf("%s, the landing is %v, want %s with the agents %v of %s", when, l, status, entries, rule)
	}
}

// verdicts are the verdicts on version version of the change number of
// api, as dana lists them, newest first.
func (w *world) verdicts(t *testing.T, number, version int64) []map[string]any {
	t.Helper()
	r := w.get(t, fmt.Sprintf("%s?version=%d", approvalsPath(number), version), w.danaKey)
	if r.status != http.StatusOK {
		t.Fatalf("list the verdicts of %d = %d %s, want 200", number, r.status, r.body)
	}
	out := []map[string]any{}
	for _, item := range r.json["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func TestEscalation_AQuestionIsTheAgentsOneVerdictOnTheVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	n := w.openPushed(t, "work").number
	for _, s := range []struct {
		name   string
		body   map[string]any
		status int
		// question is the one the verdict shows, nil for none.
		question any
	}{
		{"a question", asks("May a retry be free?"), http.StatusCreated, "May a retry be free?"},
		{"a second question", asks("May it be free twice?"), http.StatusOK, "May it be free twice?"},
		{"an approval instead", approves, http.StatusOK, nil},
	} {
		r := w.postVerdict(t, n, sec, s.body)
		if r.status != s.status || r.json["verdict"] != s.body["verdict"] || r.json["version"] != 1.0 {
			t.Fatalf("%s = %d %s, want %d with the verdict on version 1", s.name, r.status, r.body, s.status)
		}
		question, present := r.json["question"]
		if !present || question != s.question || !reflect.DeepEqual(r.json["answers"], []any{}) {
			t.Errorf("%s is answered %s, want the question %v and no answers", s.name, r.body, s.question)
		}
		if got := w.verdicts(t, n, 1); !reflect.DeepEqual(got, []map[string]any{r.json}) {
			t.Errorf("after %s the verdicts are %v, want only %s", s.name, got, r.body)
		}
	}
}

func TestEscalation_RefusesAQuestionThatIsNotOneLineOrNotAnAgents(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	n := w.openPushed(t, "work").number
	danaPAT := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:approve"}})
	longest := strings.Repeat("é", 299) + "?"
	with := func(body map[string]any, question any) map[string]any {
		return map[string]any{"verdict": body["verdict"], "question": question}
	}
	accepted := w.postVerdict(t, n, sec, asks(longest))
	if accepted.status != http.StatusCreated {
		t.Errorf("a question of 300 characters = %d, want 201", accepted.status)
	}
	stored := accepted.json
	seq := w.seq(t)
	for _, tc := range []struct {
		name, credential string
		body             any
		status           int
		errorType        string
	}{
		{"no question", sec, map[string]any{"verdict": "needs_person"}, http.StatusBadRequest, "invalid_request"},
		{"an empty question", sec, asks(""), http.StatusBadRequest, "invalid_request"},
		{"a question of 301 characters", sec, asks("é" + longest), http.StatusBadRequest, "invalid_request"},
		{"a question with a line feed", sec, asks("May it\nbe free?"), http.StatusBadRequest, "invalid_request"},
		{"a question with a carriage return", sec, asks("May it\rbe free?"), http.StatusBadRequest, "invalid_request"},
		{"a question with a line separator", sec, asks("May it\u2028be free?"), http.StatusBadRequest, "invalid_request"},
		{"a statement", sec, asks("It may be free."), http.StatusBadRequest, "invalid_request"},
		{"a question that is no string", sec, with(asks(""), 1), http.StatusBadRequest, "invalid_request"},
		{"an approval with a question", sec, with(approves, "May it?"), http.StatusBadRequest, "invalid_request"},
		{"a rejection with a question", sec, with(rejects, "May it?"), http.StatusBadRequest, "invalid_request"},

		{"the owner with an API key", w.danaKey, asks("May it?"), http.StatusForbidden, "forbidden"},
		{"the owner with a PAT", danaPAT, asks("May it?"), http.StatusForbidden, "forbidden"},
		{"a member", w.melKey, asks("May it?"), http.StatusForbidden, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := w.postVerdict(t, n, tc.credential, tc.body)
			if r.status != tc.status || r.errorType() != tc.errorType {
				t.Errorf("= %d %s, want %d %s", r.status, r.body, tc.status, tc.errorType)
			}
			if tc.status == http.StatusBadRequest && !strings.Contains(string(r.body), "question") {
				t.Errorf("the refusal %s does not name question", r.body)
			}
			if got := w.verdicts(t, n, 1); !reflect.DeepEqual(got, []map[string]any{stored}) {
				t.Errorf("the verdicts are %v, want only the one before: %v", got, stored)
			}
			if evs := w.verdictEvents(t, seq); len(evs) != 0 {
				t.Errorf("%d verdict events written, want none", len(evs))
			}
		})
	}
}

func TestEscalation_AQuestionHoldsTheLandingUntilACountedApprovalNamesIt(t *testing.T) {
	t.Parallel()
	for _, approvals := range []int{0, 1} {
		t.Run(fmt.Sprintf("with %d approvals required", approvals), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			_, sec := w.agent(t, w.dana, "sec")
			w.putPolicy(t, fmt.Sprintf(`{"default": {"agents": ["sec"], "approvals": %d, "approvers": ["owner"]}}`, approvals))
			n := w.openPushed(t, "work").number
			w.give(t, n, w.danaKey, approves)
			r := w.give(t, n, sec, asks("May it?"))
			id := r["id"].(string)
			if !reflect.DeepEqual(r["counts_for"], []any{"default"}) {
				t.Errorf("the question counts for %v, want the rule that names sec", r["counts_for"])
			}
			open := waiting("sec", id, "May it?")
			w.wantAgents(t, "after an approval before the question", n, change.LandingPending, "default", open)
			w.give(t, n, w.danaKey, approves)
			w.wantAgents(t, "after an approval that names no question", n, change.LandingPending, "default", open)
			if got := w.counted(t, n); got != 1.0 {
				t.Errorf("%v approvals count, want the owner's", got)
			}

			seq := w.seq(t)
			a := w.give(t, n, w.danaKey, answering(approves, id))
			if !reflect.DeepEqual(a["answers"], []any{id}) {
				t.Errorf("the approval answers %v, want [%s]", a["answers"], id)
			}
			w.wantAgents(t, "after the owner's answer", n, change.LandingReady, "default", done("sec", "approved"))
			evs := w.verdictEvents(t, seq)
			if len(evs) != 1 || !strings.Contains(string(evs[0].Metadata), `"answers":["`+id+`"]`) {
				t.Errorf("the events of the answer are %+v, want one that names the question", evs)
			}
		})
	}
}

func TestEscalation_AQuestionOfAnAgentNoRuleNamesHoldsNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, rev := w.agent(t, w.dana, "rev")
	n := w.openPushed(t, "work").number
	before := w.landing(t, n)
	r := w.give(t, n, rev, asks("May it?"))
	if !reflect.DeepEqual(r["counts_for"], []any{}) {
		t.Errorf("the question counts for %v, want nothing", r["counts_for"])
	}
	if got := w.landing(t, n); got["status"] != change.LandingReady || !reflect.DeepEqual(got, before) {
		t.Errorf("the landing is %v, want it ready as before: %v", got, before)
	}
}

func TestEscalation_OnlyAnApprovalThatCountsForTheRuleAnswersIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"rules": [
		{"name": "mels", "paths": ["work.txt"], "require": {"agents": ["sec"], "approvers": ["user:mel"]}},
		{"name": "owners", "paths": ["other.txt"], "require": {"agents": ["sec"], "approvers": ["owner"]}}]}`)
	p := w.openPushedFiles(t, "work", map[string]string{"work.txt": "work\n", "other.txt": "other\n"})
	id := w.ask(t, p.number, sec, "May it?")
	open, approved := waiting("sec", id, "May it?"), done("sec", "approved")
	check := func(when, status string, mels, owners any) {
		t.Helper()
		w.wantAgents(t, when, p.number, status, "mels", mels)
		w.wantAgents(t, when, p.number, status, "owners", owners)
	}
	if a := w.give(t, p.number, p.patPush, answering(approves, id)); !reflect.DeepEqual(a["answers"], []any{id}) {
		t.Errorf("the approval of the creating credential answers %v, want the question stored", a["answers"])
	}
	check("after an answer with the credential that created the version", change.LandingPending, open, open)
	w.give(t, p.number, w.danaKey, answering(approves, id))
	check("after the owner's answer", change.LandingPending, open, approved)
	w.give(t, p.number, w.melKey, answering(approves, id))
	check("after mel's answer", change.LandingReady, approved, approved)
}

func TestEscalation_ARejectionWithAnswersKeepsTheQuestionOpen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"default": {"agents": ["sec"], "approvers": ["owner"]}}`)
	n := w.openPushed(t, "work").number
	id := w.ask(t, n, sec, "May it?")
	if a := w.give(t, n, w.danaKey, answering(rejects, id)); !reflect.DeepEqual(a["answers"], []any{id}) {
		t.Errorf("the rejection answers %v, want [%s]", a["answers"], id)
	}
	w.wantAgents(t, "after the rejection", n, change.LandingPending, "default", waiting("sec", id, "May it?"))
	if approvals := only(w.landing(t, n))["approvals"].(map[string]any); approvals["rejected"] != true {
		t.Errorf("the requirement shows %v, want the rejection", approvals)
	}
	w.give(t, n, w.danaKey, answering(approves, id))
	w.wantAgents(t, "after the approval", n, change.LandingReady, "default", done("sec", "approved"))
}

func TestEscalation_AnotherApprovalOfThePersonKeepsTheirAnswers(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	_, rev := w.agent(t, w.dana, "rev")
	w.putPolicy(t, `{"default": {"agents": ["sec", "rev"], "approvers": ["owner"]}}`)
	n := w.openPushed(t, "work").number
	a, b := w.ask(t, n, sec, "May a?"), w.ask(t, n, rev, "May b?")
	w.give(t, n, w.danaKey, answering(approves, a))
	w.wantAgents(t, "after the first answer", n, change.LandingPending, "default", done("sec", "approved"), waiting("rev", b, "May b?"))
	got := w.give(t, n, w.danaKey, answering(approves, b, a, b))["answers"].([]any)
	if len(got) != 2 || !slices.Contains(got, any(a)) || !slices.Contains(got, any(b)) {
		t.Errorf("the second approval answers %v, want both questions once", got)
	}
	w.wantAgents(t, "after the second answer", n, change.LandingReady, "default", done("sec", "approved"), done("rev", "approved"))
}

func TestEscalation_AnAnswerGoesWithEitherVerdict(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"default": {"agents": ["sec"], "approvers": ["owner"]}}`)
	n := w.openPushed(t, "work").number
	withdrawn := func(t *testing.T, id, credential string) {
		t.Helper()
		if r := w.withdraw(t, n, id, credential); r.status != http.StatusNoContent {
			t.Fatalf("withdraw = %d %s, want 204", r.status, r.body)
		}
	}
	for _, tc := range []struct {
		name string
		// act takes one of the two verdicts back: the agent's question or
		// the owner's approval that answers it. It returns the question
		// open then, "" for none.
		act func(t *testing.T, question, approval string) string
	}{
		{"the approval is replaced by a rejection and given again", func(t *testing.T, question, _ string) string {
			w.give(t, n, w.danaKey, rejects)
			w.give(t, n, w.danaKey, approves)
			return question
		}},
		{"the approval is withdrawn", func(t *testing.T, question, approval string) string {
			withdrawn(t, approval, w.danaKey)
			return question
		}},
		{"the agent asks anew", func(t *testing.T, _, _ string) string { return w.ask(t, n, sec, "May it?") }},
		{"the agent withdraws the question", func(t *testing.T, question, _ string) string {
			withdrawn(t, question, sec)
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			question := w.ask(t, n, sec, "May it?")
			approval := w.give(t, n, w.danaKey, answering(approves, question))["id"].(string)
			w.wantAgents(t, "after the answer", n, change.LandingReady, "default", done("sec", "approved"))
			want := done("sec", "pending")
			if open := tc.act(t, question, approval); open != "" {
				want = waiting("sec", open, "May it?")
			}
			w.wantAgents(t, "then", n, change.LandingPending, "default", want)
			for _, v := range w.verdicts(t, n, 1) {
				if !reflect.DeepEqual(v["answers"], []any{}) {
					t.Errorf("the verdict %v still answers a question", v)
				}
			}
		})
	}
}

func TestEscalation_RefusesAnswersThatNameNoQuestionOfTheVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	_, rev := w.agent(t, w.dana, "rev")
	n := w.openPushed(t, "work").number
	earlier := w.ask(t, n, sec, "May version 1?")
	w.edited(t, "work", "work.txt")
	approval := w.give(t, n, w.melKey, approves)["id"].(string)
	id := w.ask(t, n, sec, "May it?")
	for _, tc := range []struct {
		name, credential string
		body             map[string]any
	}{
		{"an unknown id", w.danaKey, answering(approves, id, "nope")},
		{"the id of an approval", w.danaKey, answering(approves, approval)},
		{"the id of a question on another version", w.danaKey, answering(approves, earlier)},
		{"21 ids", w.danaKey, answering(approves, slices.Repeat([]string{id}, 21)...)},
		{"a string", w.danaKey, map[string]any{"verdict": "approve", "answers": id}},
		{"null", w.danaKey, map[string]any{"verdict": "approve", "answers": nil}},
		{"a number in the list", w.danaKey, map[string]any{"verdict": "reject", "answers": []any{1}}},
		{"an agent that approves", rev, answering(approves, id)},
		{"a question with answers", rev, map[string]any{"verdict": "needs_person", "question": "May I?", "answers": []string{id}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := w.verdicts(t, n, 2)
			r := w.postVerdict(t, n, tc.credential, tc.body)
			if r.status != http.StatusBadRequest || r.errorType() != "invalid_request" || !strings.Contains(string(r.body), "answers") {
				t.Errorf("= %d %s, want 400 invalid_request naming answers", r.status, r.body)
			}
			if got := w.verdicts(t, n, 2); !reflect.DeepEqual(got, before) {
				t.Errorf("the verdicts are %v, want them as before: %v", got, before)
			}
		})
	}
	if got := w.give(t, n, w.danaKey, answering(approves, slices.Repeat([]string{id}, 20)...))["answers"]; !reflect.DeepEqual(got, []any{id}) {
		t.Errorf("20 ids of one question are answered %v, want it once", got)
	}
}

func TestEscalation_ARebaseCarriesTheQuestionWithItsAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		fresh, answered bool
		// status is the landing's on the patch-equivalent version 2, and
		// entry the status of sec there.
		status, entry string
		requests      int
	}{
		{"an answered question", false, true, change.LandingReady, "approved", 0},
		{"an open question", false, false, change.LandingPending, "needs_person", 0},
		{"an answered question under fresh_agents", true, true, change.LandingPending, "pending", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			_, sec := w.agent(t, w.dana, "sec")
			w.putPolicy(t, fmt.Sprintf(`{"default": {"agents": ["sec"], "approvers": ["owner"], "fresh_agents": %t}}`, tc.fresh))
			n := w.openPushed(t, "work").number
			first := w.ask(t, n, sec, "May it?")
			if tc.answered {
				w.give(t, n, w.danaKey, answering(approves, first))
			}
			seq := w.seq(t)
			w.record(t, "work", w.rebased(t, "work", map[string]string{"work.txt": "work\n"}), change.KindRebase, w.danaCaller())

			var question string
			var answers []any
			for _, v := range w.verdicts(t, n, 2) {
				if v["verdict"] == "needs_person" {
					question, _ = v["id"].(string)
					if v["question"] != "May it?" || v["carried_from"] != 1.0 || question == first {
						t.Errorf("the carried question is %v, want a copy of it", v)
					}
				} else {
					answers, _ = v["answers"].([]any)
				}
			}
			entry := done("sec", tc.entry)
			if tc.entry == "needs_person" {
				entry = waiting("sec", question, "May it?")
			}
			w.wantAgents(t, "after the rebase", n, tc.status, "default", entry)
			if tc.answered && !reflect.DeepEqual(answers, []any{question}) {
				t.Errorf("the carried approval answers %v, want the carried question %s", answers, question)
			}
			if got := w.requests(t, seq); len(got) != tc.requests {
				t.Errorf("%d review requests were written for version 2, want %d", len(got), tc.requests)
			}
			if !tc.answered {
				w.give(t, n, w.danaKey, answering(approves, question))
				w.wantAgents(t, "after the answer on version 2", n, change.LandingReady, "default", done("sec", "approved"))
			}
		})
	}
}

func TestEscalation_AVersionWithOtherContentStartsWithoutQuestions(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"default": {"agents": ["sec"], "approvers": ["owner"]}}`)
	n := w.openPushed(t, "work").number
	w.give(t, n, w.danaKey, answering(approves, w.ask(t, n, sec, "May it?")))
	w.edited(t, "work", "other.txt")
	w.wantAgents(t, "after the edit", n, change.LandingPending, "default", done("sec", "pending"))
	if got := w.verdicts(t, n, 2); len(got) != 0 {
		t.Errorf("version 2 has the verdicts %v, want none", got)
	}
}

func TestEscalation_AnAnswerOnAnEarlierVersionCountsOnTheCurrentOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	_, rev := w.agent(t, w.dana, "rev")
	w.putPolicy(t, `{"default": {"agents": ["sec", "rev"], "approvers": ["owner"]}}`)
	n := w.openPushed(t, "work").number
	secs, revs := w.ask(t, n, sec, "May a?"), w.ask(t, n, rev, "May b?")
	w.record(t, "work", w.rebased(t, "work", map[string]string{"work.txt": "work\n"}), change.KindRebase, w.danaCaller())
	// rev asks anew on version 2, which the answer to its first question
	// does not reach.
	anew := w.ask(t, n, rev, "May b be twice?")
	body := answering(approves, secs, revs)
	body["version"] = 1
	w.give(t, n, w.danaKey, body)
	w.wantAgents(t, "after the answers on version 1", n, change.LandingPending, "default",
		done("sec", "approved"), waiting("rev", anew, "May b be twice?"))
	w.give(t, n, w.danaKey, answering(approves, anew))
	w.wantAgents(t, "after the answer on version 2", n, change.LandingReady, "default", done("sec", "approved"), done("rev", "approved"))
}
