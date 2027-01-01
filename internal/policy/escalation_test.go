package policy_test

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/identity"
)

// eventNeedsPerson is the type of the event a question writes.
const eventNeedsPerson = "parley.change.needs_person"

// asks is the body of an agent's question on the current version.
func asks(question string) map[string]any {
	return map[string]any{"verdict": "needs_person", "question": question}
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
