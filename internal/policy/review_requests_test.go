package policy_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/policy"
)

// reviewRequested is the type of the event that tells an agent a version
// of a change waits for its verdict.
const reviewRequested = "parley.change.review_requested"

// request is a review request as the event log holds it, with its metadata
// decoded.
type request struct {
	event.Record
	meta map[string]any
}

// requests are the review requests written after seq, oldest first.
func (w *world) requests(t *testing.T, seq int64) []request {
	t.Helper()
	var out []request
	for _, r := range w.eventsAfter(t, seq, reviewRequested) {
		q := request{Record: r}
		if err := json.Unmarshal(r.Metadata, &q.meta); err != nil {
			t.Fatalf("decode the metadata %s: %v", r.Metadata, err)
		}
		out = append(out, q)
	}
	return out
}

// asked is how many review requests written after seq ask the agent
// username for version version of the change number of api.
func (w *world) asked(t *testing.T, seq, number, version int64, username string) int {
	t.Helper()
	n := 0
	for _, q := range w.requests(t, seq) {
		if q.Workspace != nil && *q.Workspace == "api" && q.meta["number"] == float64(number) &&
			q.meta["version"] == float64(version) && q.meta["agent"] == username {
			n++
		}
	}
	return n
}

// patch updates the change number of api through the route, as dana, and
// fails the test unless it answers 200.
func (w *world) patch(t *testing.T, number int64, body map[string]any) {
	t.Helper()
	path := "/api/v1/workspaces/api/changes/" + strconv.FormatInt(number, 10)
	if r := w.send(t, http.MethodPatch, path, w.danaKey, body, nil); r.status != http.StatusOK {
		t.Fatalf("PATCH %s %v = %d %s, want 200", path, body, r.status, r.body)
	}
}

// requestGate passes the policy component's events on, and refuses a review
// request while fail is set, as a log that cannot be written.
type requestGate struct {
	policy.EventWriter
	fail atomic.Bool
}

func (g *requestGate) Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error) {
	if in.Type == reviewRequested && g.fail.Load() {
		return event.Record{}, errors.New("the event log is full")
	}
	return g.EventWriter.Emit(ctx, tx, in)
}

// waitsFor is a landing evaluator whose every landing is pending on one
// requirement that waits for the agent it names.
type waitsFor string

func (a waitsFor) EvaluateLanding(context.Context, *sql.Tx, change.Change, change.Version, *string) (change.Landing, error) {
	req, err := json.Marshal(policy.Requirement{Rule: "default", Agents: []policy.AgentStatus{{Username: string(a), Status: "pending"}}})
	return change.Landing{Status: change.LandingPending, Requirements: []json.RawMessage{req}}, err
}

func TestReviewRequests_NameEachWaitingAgentOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	secID, _ := w.agent(t, w.dana, "sec")
	revID, _ := w.agent(t, w.dana, "rev")
	w.putPolicy(t, `{"rules": [
{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["sec", "rev"]}},
{"name": "infra", "paths": ["infra/**"], "require": {"agents": ["sec"]}}]}`)
	seq := w.seq(t)
	n := w.openPushedFiles(t, "work", map[string]string{"deploy/a.yaml": "a: 1\n", "infra/b.tf": "b\n"}).number
	ch := w.readChange(t, "api", n)

	got := w.requests(t, seq)
	if len(got) != 2 {
		t.Fatalf("%d review requests were written for a change that waits for sec and rev, want 2: %+v", len(got), got)
	}
	for i, want := range []struct {
		agent, id string
		rules     []any
	}{{"sec", secID, []any{"deploy", "infra"}}, {"rev", revID, []any{"deploy"}}} {
		q := got[i]
		if q.Workspace == nil || *q.Workspace != "api" || q.ActorType != event.ActorSystem || q.ActorID != nil ||
			q.ResourceType != "change" || q.ResourceID != strconv.FormatInt(n, 10) || q.SessionID != nil {
			t.Errorf("the request for %s is %+v, want one of the system on the change %d of api, with no actor id and no session", want.agent, q.Record, n)
		}
		wantMeta := map[string]any{"number": float64(n), "ref": ch.Ref, "version": 1.0, "head_sha": ch.HeadSHA,
			"agent": want.agent, "agent_id": want.id, "rules": want.rules}
		if !reflect.DeepEqual(q.meta, wantMeta) {
			t.Errorf("the request for %s has the metadata %v, want %v", want.agent, q.meta, wantMeta)
		}
	}

	// A change from a task fork is asked for in its target workspace.
	seq = w.seq(t)
	forked := w.openTouching(t, "forked", "infra/f.tf", func(in *change.OpenInput) { in.SourceWorkspace = "api--f1" })
	got = w.requests(t, seq)
	if len(got) != 1 || got[0].Workspace == nil || *got[0].Workspace != "api" || got[0].meta["agent"] != "sec" ||
		got[0].meta["number"] != float64(forked) || !reflect.DeepEqual(got[0].meta["rules"], []any{"infra"}) {
		t.Errorf("the requests for a change from a task fork are %+v, want one in api for sec by the rule infra", got)
	}
}

func TestReviewRequests_AreWrittenByWhateverStoresALandingThatWaits(t *testing.T) {
	t.Parallel()
	const secByDefault = `{"default": {"agents": ["sec"]}}`
	for _, tc := range []struct {
		name string
		// policy is api's policy when the change is opened, and draft
		// whether it is opened as a draft.
		policy string
		draft  bool
		// before is how many requests for sec and version 1 the opening
		// writes.
		before int
		// stores stores a landing of the change that waits for agent at
		// version.
		stores  func(t *testing.T, w *world, n int64)
		agent   string
		version int64
	}{
		{name: "a new version is recorded", policy: secByDefault, before: 1,
			stores: func(t *testing.T, w *world, _ int64) { w.edited(t, "work", "work.txt") }, agent: "sec", version: 2},
		{name: "a draft is opened", policy: secByDefault, draft: true,
			stores: func(t *testing.T, w *world, n int64) { w.patch(t, n, map[string]any{"state": "open"}) }, agent: "sec", version: 1},
		{name: "the change is retargeted",
			policy: `{"rules": [{"name": "release", "paths": ["**"], "targets": ["release"], "require": {"agents": ["sec"]}}]}`,
			stores: func(t *testing.T, w *world, n int64) {
				gitrepotest.Git(t, w.api, "update-ref", "refs/heads/release", w.base)
				w.patch(t, n, map[string]any{"target_branch": "release"})
			}, agent: "sec", version: 1},
		{name: "the policy newly names the agent", policy: secByDefault, before: 1,
			stores: func(t *testing.T, w *world, _ int64) { w.putPolicy(t, `{"default": {"agents": ["sec", "rev"]}}`) }, agent: "rev", version: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.agent(t, w.dana, "sec")
			w.agent(t, w.dana, "rev")
			w.putPolicy(t, tc.policy)
			n := w.openPushed(t, "work", func(in *change.OpenInput) { in.Draft = tc.draft }).number
			if got := w.asked(t, 0, n, 1, "sec"); got != tc.before {
				t.Fatalf("%d requests for sec once the change is stored, want %d", got, tc.before)
			}

			tc.stores(t, w, n)

			ch := w.readChange(t, "api", n)
			if ch.Version != tc.version || ch.State != change.StateOpen || ch.Landing.Status != change.LandingPending {
				t.Fatalf("the change is %s at version %d with a %s landing, want open at %d and pending", ch.State, ch.Version, ch.Landing.Status, tc.version)
			}
			if got := w.asked(t, 0, n, tc.version, tc.agent); got != 1 {
				t.Errorf("%d requests for %s and version %d, want exactly 1: %+v", got, tc.agent, tc.version, w.requests(t, 0))
			}
			if got := w.asked(t, 0, n, 1, "sec"); tc.agent != "sec" && got != 1 {
				t.Errorf("%d requests for sec and version 1 after another agent was asked, want the 1 of before", got)
			}
		})
	}
}

func TestReviewRequests_AreNeverWrittenTwiceForAnAgentAndVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	const doc = `{"default": {"agents": ["sec"]}}`
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, doc)
	n := w.openPushed(t, "work").number
	if got := w.asked(t, 0, n, 1, "sec"); got != 1 {
		t.Fatalf("%d requests for sec once the change is opened, want 1", got)
	}
	seq := w.seq(t)
	for _, s := range []struct {
		name string
		do   func(t *testing.T)
	}{
		{"a re-evaluation", func(t *testing.T) { w.reevaluated(t, n) }},
		{"a second re-evaluation", func(t *testing.T) { w.reevaluated(t, n) }},
		{"a check result", func(t *testing.T) { w.report(t, n, "ci", map[string]any{"status": "passed"}) }},
		{"the verdict of another user", func(t *testing.T) { w.give(t, n, w.danaKey, approves) }},
		{"the same policy put again", func(t *testing.T) { w.putPolicy(t, doc) }},
		{"a verdict the agent gave and withdrew", func(t *testing.T) {
			id := w.give(t, n, sec, approves)["id"].(string)
			if r := w.withdraw(t, n, id, sec); r.status != http.StatusNoContent {
				t.Fatalf("withdraw = %d %s, want 204", r.status, r.body)
			}
		}},
		{"a re-evaluation once the log no longer holds the request", func(t *testing.T) {
			w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `DELETE FROM hub_events WHERE type = ?`, reviewRequested)
				return err
			})
			w.reevaluated(t, n)
		}},
	} {
		s.do(t)
		if l := w.landing(t, n); l["status"] != change.LandingPending || !reflect.DeepEqual(agentsOf(l, "default"), agentEntries("sec", "pending")) {
			t.Errorf("after %s the landing is %v, want pending with sec pending", s.name, l)
		}
		if got := w.requests(t, seq); len(got) != 0 {
			t.Errorf("after %s %d more requests were written, want none: %+v", s.name, len(got), got)
		}
	}
	if got := w.count(t, "change_review_requests"); got != 1 {
		t.Errorf("%d requests are recorded, want the 1 of the opening", got)
	}
}

func TestReviewRequests_AskNobodyForALandingThatDoesNotWaitInARepository(t *testing.T) {
	t.Parallel()
	const secByDefault = `{"default": {"agents": ["sec"]}}`
	for _, tc := range []struct {
		name string
		// stored stores, for a change of the workspace slug, the landing
		// that asks nobody, given the id and the token of the agent sec,
		// and returns the change's number and the sequence number of the
		// last event before that store.
		slug   string
		stored func(t *testing.T, w *world, secID, sec string) (n, seq int64)
		// status and reason are that landing's.
		status string
		reason *string
		// later stores a landing of the change that waits for sec at
		// version; nil for a change that never asks.
		later   func(t *testing.T, w *world, n int64)
		version int64
	}{
		{name: "a draft", slug: "api", status: change.LandingBlocked, reason: new("draft"),
			stored: func(t *testing.T, w *world, _, _ string) (int64, int64) {
				w.putPolicy(t, secByDefault)
				return w.openPushed(t, "work", func(in *change.OpenInput) { in.Draft = true }).number, 0
			},
			later: func(t *testing.T, w *world, n int64) { w.patch(t, n, map[string]any{"state": "open"}) }, version: 1},
		{name: "a change with nothing to land", slug: "api", status: change.LandingBlocked, reason: new("nothing_to_land"),
			stored: func(t *testing.T, w *world, _, _ string) (int64, int64) {
				n := w.openPushed(t, "work").number
				w.checked(t, "api", n)
				gitrepotest.Git(t, w.api, "update-ref", "refs/heads/main", w.readChange(t, "api", n).HeadSHA)
				w.putPolicy(t, secByDefault)
				return n, 0
			},
			later: func(t *testing.T, w *world, n int64) {
				gitrepotest.Git(t, w.api, "update-ref", "refs/heads/main", w.base)
				w.reevaluated(t, n)
			}, version: 1},
		{name: "a change its rule blocks", slug: "api", status: change.LandingBlocked,
			stored: func(t *testing.T, w *world, _, _ string) (int64, int64) {
				w.putPolicy(t, `{"default": {"agents": ["sec"], "block": true}}`)
				return w.openPushed(t, "work").number, 0
			},
			later: func(t *testing.T, w *world, _ int64) { w.putPolicy(t, secByDefault) }, version: 1},
		{name: "a change the agent approved", slug: "api", status: change.LandingReady,
			stored: func(t *testing.T, w *world, _, sec string) (int64, int64) {
				w.putPolicy(t, secByDefault)
				n := w.openPushed(t, "work").number
				seq := w.seq(t)
				w.give(t, n, sec, approves)
				return n, seq
			},
			later: func(t *testing.T, w *world, _ int64) { w.edited(t, "work", "work.txt") }, version: 2},
		{name: "a change into a task fork", slug: "api--f1", status: change.LandingPending,
			stored: func(t *testing.T, w *world, secID, _ string) (int64, int64) {
				// The fork has no policy, so the landing that waits for
				// sec comes from an evaluator that always answers it; the
				// same landing asks sec for a change into api.
				w.changes.RegisterLandingEvaluator(waitsFor("sec"))
				w.AssignAgent(t, "api--f1", secID, w.dana)
				into := w.openTouching(t, "asked", "asked.txt")
				if got := w.asked(t, 0, into, 1, "sec"); got != 1 {
					t.Fatalf("%d requests for sec for a change into api with that landing, want 1", got)
				}
				seq := w.seq(t)
				commit(t, w.workspaces.RepoPath("api--f1"), "f", w.base, map[string]string{"f.txt": "f\n"})
				return w.open(t, "api--f1", "f").Number, seq
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			secID, sec := w.agent(t, w.dana, "sec")

			n, seq := tc.stored(t, w, secID, sec)

			l := w.readChange(t, tc.slug, n).Landing
			if l.Status != tc.status || !reflect.DeepEqual(l.Reason, tc.reason) {
				t.Fatalf("the landing stored is %s for %v, want %s for %v", l.Status, l.Reason, tc.status, tc.reason)
			}
			if got := w.requests(t, seq); len(got) != 0 {
				t.Errorf("%d review requests were written, want none: %+v", len(got), got)
			}
			if got := w.count(t, "change_review_requests"); seq == 0 && got != 0 {
				t.Errorf("%d requests are recorded, want none", got)
			}
			if tc.later == nil {
				return
			}
			tc.later(t, w, n)
			if got := w.asked(t, seq, n, tc.version, "sec"); got != 1 || len(w.requests(t, seq)) != 1 {
				t.Errorf("once the landing waits for sec, %d requests for it and version %d among %+v, want that one alone",
					got, tc.version, w.requests(t, seq))
			}
		})
	}
}

func TestReviewRequests_ARebaseAsksAgainOnlyForFreshAgents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fresh bool
		want  int
	}{
		{"a carried verdict", false, 0},
		{"fresh agents", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			secID, sec := w.agent(t, w.dana, "sec")
			w.putPolicy(t, `{"default": {"agents": ["sec"], "fresh_agents": `+strconv.FormatBool(tc.fresh)+`}}`)
			p := w.openPushed(t, "work")
			if got := w.asked(t, 0, p.number, 1, "sec"); got != 1 {
				t.Fatalf("%d requests for sec and version 1, want 1", got)
			}
			w.give(t, p.number, sec, approves)
			seq := w.seq(t)

			head := w.rebased(t, "work", map[string]string{"work.txt": "work\n"})
			w.record(t, "work", head, change.KindRebase, w.danaCaller())

			if v := w.readChange(t, "api", p.number).Version; v != 2 {
				t.Fatalf("the change is at version %d, want 2", v)
			}
			got := w.requests(t, seq)
			if len(got) != tc.want {
				t.Fatalf("%d requests were written for the patch-equivalent version, want %d: %+v", len(got), tc.want, got)
			}
			for _, q := range got {
				if q.meta["version"] != 2.0 || q.meta["head_sha"] != head || q.meta["agent"] != "sec" || q.meta["agent_id"] != secID {
					t.Errorf("the request has the metadata %v, want version 2 at %s for sec", q.meta, head)
				}
			}
		})
	}
}

func TestReviewRequests_SkipANameThatIsNoAssignedAgent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.agent(t, w.dana, "sec")
	revID, _ := w.agent(t, w.dana, "rev")
	w.putPolicy(t, `{"rules": [{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["sec", "rev"]}}]}`)
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		_, err := access.DeleteAssignment(ctx, tx, "api", revID)
		return err
	})

	n := w.openPushedFiles(t, "work", map[string]string{"deploy/a.yaml": "a: 1\n"}).number

	if l := w.landing(t, n); l["status"] != change.LandingPending ||
		!reflect.DeepEqual(agentsOf(l, "deploy"), agentEntries("sec", "pending", "rev", "pending")) {
		t.Errorf("the landing is %v, want pending with sec and rev pending", l)
	}
	got := w.requests(t, 0)
	if len(got) != 1 || got[0].meta["agent"] != "sec" || got[0].meta["number"] != float64(n) {
		t.Errorf("the review requests are %+v, want one, for sec", got)
	}
}

func TestReviewRequests_FailTheStoreOfTheLandingWhenTheyCannotBeWritten(t *testing.T) {
	t.Parallel()
	gate := &requestGate{}
	w := newWorld(t, func(d *policy.Deps) {
		gate.EventWriter = d.Events
		d.Events = gate
	})
	w.agent(t, w.dana, "sec")
	const secByDefault = `{"default": {"agents": ["sec"]}}`
	n := w.openPushed(t, "work").number
	before, revision := w.readChange(t, "api", n), w.revisionOf(t, policyPath)

	// A policy replacement whose pass cannot ask sec stores nothing.
	gate.fail.Store(true)
	if r := w.put(t, policyPath, w.danaKey, secByDefault, ""); r.status != http.StatusInternalServerError || r.errorType() != "internal" {
		t.Fatalf("PUT a policy that newly names sec = %d %s, want 500 internal", r.status, r.body)
	}
	if got := w.revisionOf(t, policyPath); got != revision {
		t.Errorf("the policy is at revision %v, was %v", got, revision)
	}
	if after := w.readChange(t, "api", n); !reflect.DeepEqual(asJSON(t, after.Landing), asJSON(t, before.Landing)) {
		t.Errorf("the landing is %+v, was %+v", after.Landing, before.Landing)
	}
	if got := w.count(t, "change_review_requests"); got != 0 {
		t.Errorf("%d requests are recorded after the failure, want none", got)
	}

	// A version whose landing cannot ask sec is not recorded.
	gate.fail.Store(false)
	w.putPolicy(t, secByDefault)
	if got := w.asked(t, 0, n, 1, "sec"); got != 1 {
		t.Fatalf("%d requests for sec and version 1 once the log takes them, want 1", got)
	}
	gate.fail.Store(true)
	head := commit(t, w.api, "work", "work", map[string]string{"work.txt": "edited\n"})
	ctx := context.Background()
	err := w.Store.Tx(ctx, func(tx *sql.Tx) error {
		_, err := w.changes.RecordVersion(ctx, tx, change.VersionInput{Workspace: "api", Branch: "work", Head: head,
			Kind: change.KindCommit, Caller: w.danaCaller()})
		return err
	})
	if err == nil {
		t.Error("a version was recorded although its review request could not be written")
	}
	versions, verr := w.changes.ReadVersions(ctx, nil, "api", n)
	if ch := w.readChange(t, "api", n); verr != nil || ch.Version != 1 || len(versions) != 1 || w.count(t, "change_review_requests") != 1 {
		t.Errorf("after the failure the change is at version %d with %d versions (%v) and %d requests recorded, want version 1 alone and 1",
			ch.Version, len(versions), verr, w.count(t, "change_review_requests"))
	}
}
