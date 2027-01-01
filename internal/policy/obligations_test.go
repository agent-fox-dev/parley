package policy_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/land"
	"github.com/agent-fox-dev/parley/internal/obligation"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// obligationsPath is the route of the obligations of the change number of
// api.
func obligationsPath(number int64) string { return changePath("api", number) + "/obligations" }

// oblige reports the obligation key on the change number of api, as dana
// with her API key, from another change unless from is 0. Its paths are none
// the change touches, which makes no difference to whether it counts.
func (w *world) oblige(t *testing.T, number int64, key string, from int64) {
	t.Helper()
	body := map[string]any{"instruction": "use retries.max", "paths": []string{"elsewhere/**"}}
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

// obligationEvents are the events of obligations on the change number of
// api after seq, each as "<key> <state> <due> <from>".
func (w *world) obligationEvents(t *testing.T, seq, number int64) []string {
	t.Helper()
	out := []string{}
	for _, r := range w.eventsAfter(t, seq, obligation.EventObligation) {
		var m map[string]any
		if err := json.Unmarshal(r.Metadata, &m); err != nil {
			t.Fatal(err)
		}
		if m["number"] == float64(number) {
			out = append(out, fmt.Sprint(m["key"], " ", m["state"], " ", m["due"], " ", m["from"]))
		}
	}
	return out
}

// follows has the obligations brought in line with the changes they come
// from.
func (w *world) follows(t *testing.T) {
	t.Helper()
	if err := w.obliged.Follow(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// posts posts to path of the change number of api, as dana, and fails the
// test unless it is done.
func (w *world) posts(t *testing.T, number int64, path string) {
	t.Helper()
	if r := w.send(t, http.MethodPost, changePath("api", number)+path, w.danaKey, nil, nil); r.status != http.StatusOK {
		t.Fatalf("%s of %d = %d %s, want 200", path, number, r.status, r.body)
	}
}

func TestObligations_AreDueOnceTheirSourceLanded(t *testing.T) {
	t.Parallel()
	// Each follows the land, made after seq, and returns the position after
	// which the event is looked for.
	for name, then := range map[string]func(t *testing.T, w *world, seq int64) int64{
		"the hub follows the land":                 func(t *testing.T, w *world, seq int64) int64 { w.follows(t); return seq },
		"the hub stops before it follows the land": func(t *testing.T, w *world, seq int64) int64 { w.Restart(t); return seq },
		"the land left the log before the hub read it": func(t *testing.T, w *world, _ int64) int64 {
			if _, err := w.events.Expire(context.Background(), time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			b, err := w.events.Bounds(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			w.follows(t)
			return b.LastSeq
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
			one, two := w.openTouching(t, "one", "a"), w.openTouching(t, "two", "b")
			w.checked(t, "api", one)
			w.oblige(t, one, "from-two", two)
			w.oblige(t, two, "from-one", one)
			w.wantOutstanding(t, "before the land", two, change.LandingReady)
			seq := w.seq(t)
			if status, a := w.land(t, "api", one, w.danaKey, nil); status != http.StatusOK || a["status"] != "landed" {
				t.Fatalf("land the first = %d %v, want it landed: what it owes is not due", status, a)
			}
			seq = then(t, w, seq)
			hubtest.Eventually(t, "the obligation is told to be due", func() bool { return len(w.obligationEvents(t, seq, two)) > 0 })
			w.follows(t)
			if got, want := w.obligationEvents(t, seq, two), []string{fmt.Sprint("from-one open true ", one)}; !reflect.DeepEqual(got, want) {
				t.Errorf("the events after the land are %q, want %q", got, want)
			}
			if got := w.obligationEvents(t, seq, one); len(got) != 0 {
				t.Errorf("the landed change has the events %q, want none", got)
			}
			w.wantOutstanding(t, "after the land", two, change.LandingPending, fmt.Sprint("from-one open ", one))
		})
	}
}

func TestObligations_AreJudgedByTheirSourceBeforeTheHubFollowsIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
	one, two := w.openTouching(t, "one", "a"), w.openTouching(t, "two", "b")
	w.checked(t, "api", one)
	w.oblige(t, two, "k", one)
	if status, a := w.land(t, "api", one, w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("land the source = %d %v, want it landed", status, a)
	}
	w.checked(t, "api", two)
	if status, a := w.land(t, "api", two, w.danaKey, nil); status != http.StatusConflict {
		t.Errorf("a land right after that of the source = %d %v, want 409", status, a)
	}
}

// guard is a target guard that lets every land go on after it ran.
type guard func(in land.TargetInput)

func (g guard) Check(_ context.Context, in land.TargetInput) (land.TargetAnswer, error) {
	g(in)
	return land.TargetAnswer{}, nil
}

func TestObligations_HoldBackALandThatTheirSourceOvertakes(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
	one, two := w.openTouching(t, "one", "a"), w.openTouching(t, "two", "b")
	w.checked(t, "api", one)
	w.checked(t, "api", two)
	w.oblige(t, two, "k", one)
	var overtaken atomic.Bool
	w.lands.AddTargetGuard(guard(func(land.TargetInput) {
		if overtaken.CompareAndSwap(false, true) {
			if status, a := w.land(t, "api", one, w.danaKey, nil); status != http.StatusOK {
				t.Errorf("land the source meanwhile = %d %v, want it landed", status, a)
			}
		}
	}))

	status, a := w.land(t, "api", two, w.danaKey, nil)

	if got := w.readChange(t, "api", two).State; status != http.StatusConflict || got != change.StateOpen {
		t.Errorf("a land whose source landed while it ran = %d %v and the change is %s, want 409 and it open", status, a, got)
	}
}

func TestObligations_HoldBackAStackThatLandsTheirSourceToo(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
	one := w.openTouching(t, "one", "a")
	commit(t, w.api, "two", w.readChange(t, "api", one).HeadSHA, map[string]string{"b": "two\n"})
	two := w.open(t, "api", "two", func(in *change.OpenInput) { in.DependsOn = &one }).Number
	w.checked(t, "api", one)
	w.checked(t, "api", two)
	w.oblige(t, two, "k", one)
	stack := map[string]any{"stack": true}

	status, a := w.land(t, "api", two, w.danaKey, stack)
	e, _ := a["error"].(map[string]any)
	attempt, _ := e["details"].(map[string]any)
	blocked, _ := attempt["blocked"].(map[string]any)
	if got, want := outstandingIn(blocked), []string{fmt.Sprint("k open ", one)}; status != http.StatusConflict || blocked["change"] != float64(two) || !reflect.DeepEqual(got, want) {
		t.Fatalf("the land of the stack = %d %v, want 409 with %q outstanding on %d", status, a, want, two)
	}
	w.wantOutstanding(t, "while its source is open", two, change.LandingReady)

	w.answers(t, two, "k")
	if status, a := w.land(t, "api", two, w.danaKey, stack); status != http.StatusOK {
		t.Errorf("the land of the stack once it is answered = %d %v, want 200", status, a)
	}
}

func TestObligations_CountAgainAsSoonAsTheirSourceIsRestored(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
	one, two := w.openTouching(t, "one", "a"), w.openTouching(t, "two", "b")
	w.oblige(t, two, "k", one)
	w.posts(t, one, "/abandon")
	w.follows(t)
	w.posts(t, one, "/restore")
	w.checked(t, "api", one)
	if status, a := w.land(t, "api", one, w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("land the restored source = %d %v, want it landed", status, a)
	}
	w.checked(t, "api", two)
	if status, a := w.land(t, "api", two, w.danaKey, nil); status != http.StatusConflict {
		t.Errorf("a land before the hub followed the restore = %d %v, want 409", status, a)
	}
}

func TestObligations_AreDismissedWhileTheirSourceIsAbandoned(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
	source, number := w.openTouching(t, "source", "a"), w.openTouching(t, "one", "b")
	for _, key := range []string{"answered", "by-dana", "open"} {
		w.oblige(t, number, key, source)
	}
	w.answers(t, number, "answered")
	w.settles(t, number, "by-dana", "dismiss", map[string]any{"reason": "no"})
	before := w.obligations(t, number)

	seq := w.seq(t)
	w.posts(t, source, "/abandon")
	w.follows(t)
	if got, want := w.obligations(t, number), []string{"answered dismissed", "by-dana dismissed", "open dismissed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("with the source abandoned they are %q, want %q", got, want)
	}
	if got, want := w.obligationEvents(t, seq, number), []string{fmt.Sprint("answered dismissed false ", source), fmt.Sprint("open dismissed false ", source)}; !reflect.DeepEqual(got, want) {
		t.Errorf("the events are %q, want %q", got, want)
	}
	r := w.get(t, obligationsPath(number), w.danaKey)
	for _, item := range r.json["items"].([]any) {
		o := item.(map[string]any)
		d, _ := o["decision"].(map[string]any)
		if byHub := o["key"] != "by-dana"; byHub && (d["by"] != nil || d["reason"] != "source_abandoned") || !byHub && d["reason"] != "no" {
			t.Errorf("the decision on %v is %v, want the hub's for source_abandoned and dana's kept", o["key"], d)
		}
	}

	w.posts(t, source, "/restore")
	w.follows(t)
	if got := w.obligations(t, number); !reflect.DeepEqual(got, before) {
		t.Errorf("with the source restored they are %q, want %q as before", got, before)
	}
}

func TestObligations_LoseAConfirmationToOtherContent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "confirmed"}}`)
	number := w.openTouching(t, "one", "a")
	for _, key := range []string{"answered", "confirmed", "dismissed", "open"} {
		w.oblige(t, number, key, 0)
	}
	w.answers(t, number, "answered")
	w.answers(t, number, "confirmed")
	w.settles(t, number, "confirmed", "confirm", nil)
	w.settles(t, number, "dismissed", "dismiss", map[string]any{"reason": "no"})
	before, seq := w.obligations(t, number), w.seq(t)

	w.record(t, "one", w.rebased(t, "one", map[string]string{"a": "one\n"}), change.KindPush, w.danaCaller())
	if ch := w.readChange(t, "api", number); ch.Version != 2 {
		t.Fatalf("the change has version %d, want 2", ch.Version)
	}
	if got := w.obligations(t, number); !reflect.DeepEqual(got, before) || len(w.obligationEvents(t, seq, number)) != 0 {
		t.Errorf("after a patch-equivalent version they are %q, want %q and no event", got, before)
	}

	w.edited(t, "one", "a")
	if got, want := w.obligations(t, number), []string{"answered answered due", "confirmed answered due", "dismissed dismissed due", "open open due"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after a version with other content they are %q, want %q", got, want)
	}
	if got, want := w.obligationEvents(t, seq, number), []string{"confirmed answered true <nil>"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the events are %q, want %q", got, want)
	}
	w.wantOutstanding(t, "after the version", number, change.LandingPending, "answered answered <nil>", "confirmed answered <nil>", "open open <nil>")
}

func TestObligations_ThatOtherContentUnconfirmsGoWithAnAbandonedSource(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	source, number := w.openTouching(t, "source", "b"), w.openTouching(t, "one", "a")
	w.oblige(t, number, "k", source)
	w.answers(t, number, "k")
	w.settles(t, number, "k", "confirm", nil)
	w.posts(t, source, "/abandon")
	w.follows(t)
	w.edited(t, "one", "a")
	if got := w.obligations(t, number); !reflect.DeepEqual(got, []string{"k dismissed"}) {
		t.Errorf("after other content they are %q, want it dismissed with its source", got)
	}
	w.posts(t, source, "/restore")
	w.follows(t)
	if got := w.obligations(t, number); !reflect.DeepEqual(got, []string{"k answered"}) {
		t.Errorf("once the source is restored they are %q, want it answered", got)
	}
}

func TestObligations_ALostConfirmationAsksNoAgentWhoseVerdictIsCarried(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"default": {"agents": ["sec"], "obligations": "confirmed"}}`)
	number := w.openTouching(t, "one", "a")
	w.give(t, number, sec, approves)
	w.edited(t, "one", "a")
	w.oblige(t, number, "k", 0)
	w.answers(t, number, "k")
	w.settles(t, number, "k", "confirm", nil)
	seq := w.seq(t)

	w.record(t, "one", w.rebased(t, "one", map[string]string{"a": "one\n"}), change.KindPush, w.danaCaller())

	w.wantOutstanding(t, "back at the content sec approved,", number, change.LandingPending, "k answered <nil>")
	if got := w.asked(t, seq, number, 3, "sec"); got != 0 {
		t.Errorf("sec was asked %d times for the version its verdict was carried to, want never", got)
	}
}

func TestObligations_AFailureOnOneChangeLeavesTheOthersFollowed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"default": {"obligations": "answered"}}`)
	source, held, other := w.openTouching(t, "source", "a"), w.openTouching(t, "held", "b"), w.openTouching(t, "other", "c")
	w.checked(t, "api", held)
	w.oblige(t, held, "k", source)
	w.oblige(t, other, "k", source)
	w.answers(t, other, "k")
	w.wantOutstanding(t, "before", held, change.LandingReady)
	w.posts(t, source, "/abandon")
	seq := w.seq(t)

	exec := func(stmt string) {
		w.inTx(t, func(ctx context.Context, tx *sql.Tx) error { _, err := tx.ExecContext(ctx, stmt); return err })
	}
	exec(fmt.Sprintf(`CREATE TRIGGER stuck BEFORE INSERT ON change_obligations WHEN NEW.number = %d BEGIN SELECT RAISE(ABORT, 'stuck'); END`, held))
	if err := w.obliged.Follow(context.Background()); err == nil {
		t.Error("following with a change that cannot be stored = nil, want its error")
	}
	if got := w.obligations(t, other); !reflect.DeepEqual(got, []string{"k dismissed"}) {
		t.Errorf("the other change has %q, want its obligation dismissed", got)
	}
	exec(`DROP TRIGGER stuck`)
	w.follows(t)
	if got := w.obligations(t, held); !reflect.DeepEqual(got, []string{"k dismissed"}) {
		t.Errorf("once it can be stored the change has %q, want its obligation dismissed", got)
	}
	if got := w.obligationEvents(t, seq, other); len(got) != 1 {
		t.Errorf("the other change has the events %q, want one though it was followed twice", got)
	}
}
