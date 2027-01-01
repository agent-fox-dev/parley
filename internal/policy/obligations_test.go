package policy_test

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// obligationsPath is the route of the obligations of the change number of
// api.
func obligationsPath(number int64) string { return changePath("api", number) + "/obligations" }

// oblige reports the obligation key on the change number of api, as dana
// with her API key, from another change unless from is 0.
func (w *world) oblige(t *testing.T, number int64, key string, from int64) {
	t.Helper()
	body := map[string]any{"instruction": "use retries.max"}
	if from != 0 {
		body["from"] = from
	}
	if status, answer := w.Call(t, http.MethodPut, obligationsPath(number)+"/"+key, w.danaKey, body); status != http.StatusCreated {
		t.Fatalf("report %s on %d = %d %s, want 201", key, number, status, answer)
	}
}

// obligations are the obligations of the change number of api, by key,
// each as "<key> <state>", with " due" after it when it is.
func (w *world) obligations(t *testing.T, number int64) []string {
	t.Helper()
	r := w.get(t, obligationsPath(number), w.danaKey)
	items, ok := r.json["items"].([]any)
	if !ok {
		t.Fatalf("list the obligations of %d = %d %s, want a list", number, r.status, r.body)
	}
	out := []string{}
	for _, item := range items {
		o := item.(map[string]any)
		s := fmt.Sprint(o["key"], " ", o["state"])
		if o["due"] == true {
			s += " due"
		}
		out = append(out, s)
	}
	return out
}

func TestObligations_GoWithTheirWorkspace(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.oblige(t, w.openTouching(t, "one", "a"), "k", 0)
	w.remove(t, "/api/v1/workspaces/api--f1", w.danaKey)
	w.remove(t, "/api/v1/workspaces/api--m1", w.melKey)
	w.setStatus(t, "api", workspace.StatusArchived)
	w.remove(t, "/api/v1/workspaces/api", w.danaKey)
	w.addRepository(t, "api", w.dana, w.org)
	number := w.openTouching(t, "two", "a")
	if got := w.obligations(t, number); number != 1 || len(got) != 0 {
		t.Errorf("change %d of the workspace created again has the obligations %v, want the first change without any", number, got)
	}
}

// answers answers the obligation key of the change number of api, as dana.
func (w *world) answers(t *testing.T, number int64, key string) map[string]any {
	t.Helper()
	return w.settles(t, number, key, "answer", map[string]any{"comment": "done"})
}

// settles posts action on the obligation key of the change number of api,
// as dana with her API key, which created no version, and returns the
// obligation.
func (w *world) settles(t *testing.T, number int64, key, action string, body any) map[string]any {
	t.Helper()
	r := w.send(t, http.MethodPost, obligationsPath(number)+"/"+key+"/"+action, w.danaKey, body, nil)
	if r.status != http.StatusOK {
		t.Fatalf("%s %s on %d = %d %s, want 200", action, key, number, r.status, r.body)
	}
	return r.json
}

// outstandingIn are the keys outstanding in the landing l, each once per
// requirement, as "<key> <state> <from>".
func outstandingIn(l map[string]any) []string {
	out := []string{}
	reqs, _ := l["requirements"].([]any)
	for _, r := range reqs {
		for _, o := range r.(map[string]any)["obligations"].(map[string]any)["outstanding"].([]any) {
			o := o.(map[string]any)
			out = append(out, fmt.Sprint(o["key"], " ", o["state"], " ", o["from"]))
		}
	}
	return out
}

// wantOutstanding reports an error unless the landing of the change number
// of api has status and the keys of want outstanding.
func (w *world) wantOutstanding(t *testing.T, when string, number int64, status string, want ...string) {
	t.Helper()
	l := w.landing(t, number)
	if got := outstandingIn(l); l["status"] != status || !reflect.DeepEqual(got, append([]string{}, want...)) {
		t.Errorf("%s the landing is %v with %q outstanding, want %s with %q", when, l["status"], got, status, want)
	}
}

// levels is a policy with a path per level of obligations.
const levels = `{"rules": [
	{"name": "answered", "paths": ["answered/**"], "require": {"obligations": "answered"}},
	{"name": "confirmed", "paths": ["confirmed/**"], "require": {"obligations": "confirmed"}}]}`

func TestObligations_HoldAChangeBackAtTheLevelOfItsRule(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, levels)
	source := w.openTouching(t, "source", "src")
	changes := map[string]int64{"none": w.openTouching(t, "none", "x"), "answered": w.openTouching(t, "answered", "answered/x"),
		"confirmed": w.openTouching(t, "confirmed", "confirmed/x")}
	for _, tc := range []struct {
		state string
		// answered and confirmed are whether it is outstanding there.
		answered, confirmed bool
	}{{"open", true, true}, {"answered", false, true}, {"confirmed", false, false}, {"dismissed", false, false}} {
		for _, from := range []int64{0, source} {
			key := fmt.Sprint(tc.state, "-", from)
			for level, number := range changes {
				w.oblige(t, number, key, from)
				if tc.state == "answered" || tc.state == "confirmed" {
					w.answers(t, number, key)
				}
				switch tc.state {
				case "confirmed":
					w.settles(t, number, key, "confirm", nil)
				case "dismissed":
					w.settles(t, number, key, "dismiss", map[string]any{"reason": "no"})
				}
				when := fmt.Sprintf("with one that is %s from %d, at the level %s,", tc.state, from, level)
				if from == 0 && (level == "answered" && tc.answered || level == "confirmed" && tc.confirmed) {
					w.wantOutstanding(t, when, number, change.LandingPending, key+" "+tc.state+" <nil>")
				} else {
					w.wantOutstanding(t, when, number, change.LandingReady)
				}
				if got := requirementFor(w.landing(t, number), level); level != "none" && got["obligations"].(map[string]any)["level"] != level {
					t.Errorf("the requirement is %v, want the level %s", got, level)
				}
				if tc.state == "open" || tc.state == "answered" {
					w.settles(t, number, key, "dismiss", map[string]any{"reason": "the next case"})
				}
			}
		}
	}

	number := changes["confirmed"]
	for _, key := range []string{"b", "a"} {
		w.oblige(t, number, key, 0)
	}
	w.answers(t, number, "b")
	w.wantOutstanding(t, "with two,", number, change.LandingPending, "a open <nil>", "b answered <nil>")
}

func TestObligations_AreJudgedInTheTransactionThatWritesThem(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "confirmed"}}`)
	number := w.openTouching(t, "one", "a")
	w.checked(t, "api", number)
	w.oblige(t, number, "k", 0)
	w.wantOutstanding(t, "after the report", number, change.LandingPending, "k open <nil>")
	w.answers(t, number, "k")
	w.wantOutstanding(t, "after the answer", number, change.LandingPending, "k answered <nil>")

	seq := w.seq(t)
	w.readyGate.fail.Store(true)
	dismiss := func() answer {
		return w.send(t, http.MethodPost, obligationsPath(number)+"/k/dismiss", w.danaKey, map[string]any{"reason": "no"}, nil)
	}
	if r := dismiss(); r.status != http.StatusInternalServerError {
		t.Errorf("a dismissal whose parley.change.ready is not written = %d %s, want 500", r.status, r.body)
	}
	if got := w.obligations(t, number); !reflect.DeepEqual(got, []string{"k answered due"}) || w.seq(t) != seq {
		t.Errorf("it left %q and events after %d, want the obligation answered and none", got, seq)
	}
	w.readyGate.fail.Store(false)
	if r := dismiss(); r.status != http.StatusOK {
		t.Fatalf("the dismissal = %d %s, want 200", r.status, r.body)
	}
	w.wantOutstanding(t, "after the dismissal", number, change.LandingReady)
	if got := w.readyEvents(t, seq, number); len(got) != 1 {
		t.Errorf("the dismissal of the only one wrote %d parley.change.ready, want one", len(got))
	}
}

func TestObligations_AnOverrideLandsPastThem(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
	number := w.openTouching(t, "one", "a")
	w.checked(t, "api", number)
	w.oblige(t, number, "k", 0)
	status, a := w.land(t, "api", number, w.danaKey, nil)
	e, _ := a["error"].(map[string]any)
	attempt, _ := e["details"].(map[string]any)
	if status != http.StatusConflict || e["error_type"] != "policy_blocked" {
		t.Fatalf("the land = %d %v, want 409 policy_blocked", status, a)
	}
	if got := outstandingIn(attempt["blocked"].(map[string]any)); !reflect.DeepEqual(got, []string{"k open <nil>"}) {
		t.Errorf("the land is blocked by %q, want the open obligation", got)
	}
	override := map[string]any{"override": map[string]any{"reason": "it is for later"}}
	if status, a := w.land(t, "api", number, w.danaKey, override); status != http.StatusOK || a["status"] != "landed" || !reflect.DeepEqual(a["override"], override["override"]) {
		t.Errorf("the land with an override = %d %v, want it landed with it", status, a)
	}
}
