package policy_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/identity"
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
		return access.DeleteAssignment(ctx, tx, "api", revID)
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
	// Each case breaks one of the two writes of a review request and counts
	// what the other one left behind.
	cases := []struct {
		name string
		// start starts the world and returns breaks, which makes the write
		// fail or work again, and written, which counts the requests the
		// other write stored.
		start func(t *testing.T) (w *world, breaks func(t *testing.T, broken bool), written func(t *testing.T) int)
	}{
		{"the event", func(t *testing.T) (*world, func(*testing.T, bool), func(*testing.T) int) {
			gate := &requestGate{}
			w := newWorld(t, func(d *policy.Deps) {
				gate.EventWriter = d.Events
				d.Events = gate
			})
			return w, func(_ *testing.T, broken bool) { gate.fail.Store(broken) },
				func(t *testing.T) int { return w.count(t, "change_review_requests") }
		}},
		{"the record", func(t *testing.T) (*world, func(*testing.T, bool), func(*testing.T) int) {
			w := newWorld(t)
			// The table of the records is moved away, so that none can be
			// written, or back.
			breaks := func(t *testing.T, broken bool) {
				t.Helper()
				from, to := "change_review_requests", "change_review_requests_away"
				if !broken {
					from, to = to, from
				}
				w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `ALTER TABLE `+from+` RENAME TO `+to)
					return err
				})
			}
			return w, breaks, func(t *testing.T) int { return len(w.requests(t, 0)) }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w, breaks, written := tc.start(t)
			w.agent(t, w.dana, "sec")
			const secByDefault = `{"default": {"agents": ["sec"]}}`
			n := w.openPushed(t, "work").number
			before, revision := w.readChange(t, "api", n), w.revisionOf(t, policyPath)

			// A policy replacement whose pass cannot ask sec stores nothing.
			breaks(t, true)
			if r := w.put(t, policyPath, w.danaKey, secByDefault, ""); r.status != http.StatusInternalServerError || r.errorType() != "internal" {
				t.Fatalf("PUT a policy that newly names sec = %d %s, want 500 internal", r.status, r.body)
			}
			if got := w.revisionOf(t, policyPath); got != revision {
				t.Errorf("the policy is at revision %v, was %v", got, revision)
			}
			if after := w.readChange(t, "api", n); !reflect.DeepEqual(asJSON(t, after.Landing), asJSON(t, before.Landing)) {
				t.Errorf("the landing is %+v, was %+v", after.Landing, before.Landing)
			}
			if got := written(t); got != 0 {
				t.Errorf("%d requests are stored after the failure, want none", got)
			}

			// A version whose landing cannot ask sec is not recorded.
			breaks(t, false)
			w.putPolicy(t, secByDefault)
			if got := w.asked(t, 0, n, 1, "sec"); got != 1 {
				t.Fatalf("%d requests for sec and version 1 once both writes work, want 1", got)
			}
			breaks(t, true)
			head := commit(t, w.api, "work", "work", map[string]string{"work.txt": "edited\n"})
			ctx := context.Background()
			err := w.Store.Tx(ctx, func(tx *sql.Tx) error {
				_, err := w.changes.RecordVersion(ctx, tx, change.VersionInput{Workspace: "api", Branch: "work", Head: head,
					Kind: change.KindCommit, Caller: w.danaCaller()})
				return err
			})
			if err == nil {
				t.Error("a version was recorded although its review request could not be stored")
			}
			versions, verr := w.changes.ReadVersions(ctx, nil, "api", n)
			if ch := w.readChange(t, "api", n); verr != nil || ch.Version != 1 || len(versions) != 1 || written(t) != 1 {
				t.Errorf("after the failure the change is at version %d with %d versions (%v) and %d requests stored, want version 1 alone and 1",
					ch.Version, len(versions), verr, written(t))
			}
		})
	}
}

func TestReviewRequests_AskAnAgentCreatedAgainUnderADeletedAgentsUsername(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	first, _ := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"default": {"agents": ["sec"]}}`)
	n := w.openPushed(t, "work").number
	if got := w.asked(t, 0, n, 1, "sec"); got != 1 {
		t.Fatalf("%d requests for sec and version 1 once the change is opened, want 1", got)
	}
	w.remove(t, "/api/v1/user/agents/sec", w.danaKey)
	seq := w.seq(t)

	// The world stores the assignment without its observers, so the
	// landing is stored again by a re-evaluation.
	second, _ := w.agent(t, w.dana, "sec")
	w.reevaluated(t, n)

	got := w.requests(t, seq)
	if second == first || len(got) != 1 || got[0].meta["agent"] != "sec" || got[0].meta["agent_id"] != second ||
		got[0].meta["number"] != float64(n) || got[0].meta["version"] != 1.0 {
		t.Errorf("the requests once another agent sec (%s, the first was %s) is assigned are %+v, want one that asks it for version 1 of the change %d",
			second, first, got, n)
	}
}

func TestReviewRequests_AskOnlyForTheVersionAnOperationLeavesTheChangeAt(t *testing.T) {
	t.Parallel()
	const secByDefault = `{"default": {"agents": ["sec"]}}`
	// abandoned opens a change of api from work before any policy names
	// sec, abandons it and then puts the policy, which leaves an abandoned
	// change alone: sec was asked for none of its versions.
	abandoned := func(t *testing.T, w *world) int64 {
		n := w.openPushed(t, "work").number
		w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
			return w.changes.Abandon(ctx, tx, "api", n, "undone", w.danaCaller())
		})
		w.putPolicy(t, secByDefault)
		return n
	}
	restore := func(t *testing.T, w *world, n int64) {
		path := "/api/v1/workspaces/api/changes/" + strconv.FormatInt(n, 10) + "/restore"
		if r := w.send(t, http.MethodPost, path, w.danaKey, nil, nil); r.status != http.StatusOK {
			t.Fatalf("POST %s = %d %s, want 200", path, r.status, r.body)
		}
	}
	for _, tc := range []struct {
		name string
		// does runs the operation and returns the change's number.
		does func(t *testing.T, w *world) int64
		// version is the version the operation leaves the change at.
		version int64
	}{
		{name: "an open whose source branch moved again", version: 2, does: func(t *testing.T, w *world) int64 {
			w.putPolicy(t, secByDefault)
			first := commit(t, w.api, "work", w.base, map[string]string{"work.txt": "work\n"})
			commit(t, w.api, "work", "work", map[string]string{"work.txt": "moved\n"})
			return w.open(t, "api", "work", func(in *change.OpenInput) { in.Head, in.AfterMove = first, true }).Number
		}},
		{name: "a restore at the head the change had", version: 1, does: func(t *testing.T, w *world) int64 {
			n := abandoned(t, w)
			restore(t, w, n)
			return n
		}},
		{name: "a restore that records the head its source branch moved to", version: 2, does: func(t *testing.T, w *world) int64 {
			n := abandoned(t, w)
			commit(t, w.api, "work", "work", map[string]string{"work.txt": "moved\n"})
			restore(t, w, n)
			return n
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.agent(t, w.dana, "sec")

			n := tc.does(t, w)

			ch := w.readChange(t, "api", n)
			if ch.Version != tc.version || ch.State != change.StateOpen || ch.Landing.Status != change.LandingPending {
				t.Fatalf("the change is %s at version %d with a %s landing, want open at %d and pending", ch.State, ch.Version, ch.Landing.Status, tc.version)
			}
			got := w.requests(t, 0)
			if len(got) != 1 || w.asked(t, 0, n, tc.version, "sec") != 1 {
				t.Errorf("the review requests are %+v, want one, for sec and version %d", got, tc.version)
			}
			if rows := w.count(t, "change_review_requests"); rows != 1 {
				t.Errorf("%d requests are recorded, want 1", rows)
			}
		})
	}
}

// vanishing passes the policy's reads of the changes on and, while gone is
// set, runs it once the numbers of a workspace's changes are read, as a
// writer that commits while a list is being answered.
type vanishing struct {
	policy.Changes
	gone atomic.Pointer[func(context.Context) error]
}

func (v *vanishing) DraftAndOpen(ctx context.Context, q change.Querier, workspace string) ([]int64, error) {
	numbers, err := v.Changes.DraftAndOpen(ctx, q, workspace)
	if gone := v.gone.Load(); err == nil && gone != nil {
		err = (*gone)(ctx)
	}
	return numbers, err
}

func TestReviewRequests_AreListedFromOneStateOfTheStore(t *testing.T) {
	t.Parallel()
	changes := &vanishing{}
	w := newWorld(t, func(d *policy.Deps) {
		changes.Changes = d.Changes
		d.Changes = changes
	})
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"default": {"agents": ["sec"]}}`)
	n := w.openPushed(t, "work").number
	const path = "/api/v1/user/review-requests"
	listed := func() answer {
		r := w.get(t, path, sec)
		if r.status != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", path, r.status, r.body)
		}
		return r
	}
	want := listed().json["items"]
	if items, _ := want.([]any); len(items) != 1 || items[0].(map[string]any)["number"] != float64(n) {
		t.Fatalf("the list is %v, want the change %d alone", want, n)
	}

	// The changes of api are deleted while the list is read: it answers
	// the state it began with, and the next one the state after.
	gone := func(ctx context.Context) error {
		return w.Store.Tx(ctx, func(tx *sql.Tx) error { return w.changes.WorkspaceDeleted(ctx, tx, "api") })
	}
	changes.gone.Store(&gone)
	if got := listed().json["items"]; !reflect.DeepEqual(got, want) {
		t.Errorf("the list read while the changes were deleted is %v, want %v", got, want)
	}
	changes.gone.Store(nil)
	if got := listed().json["items"]; !reflect.DeepEqual(got, []any{}) {
		t.Errorf("the list once the changes are deleted is %v, want none", got)
	}
}

// reviewRequest is an entry of GET /user/review-requests.
type reviewRequest struct {
	Workspace string   `json:"workspace"`
	Number    int64    `json:"number"`
	Ref       string   `json:"ref"`
	Version   int64    `json:"version"`
	HeadSHA   string   `json:"head_sha"`
	Rules     []string `json:"rules"`
}

// reviewRequestsPath is the route of what waits for the caller.
const reviewRequestsPath = "/api/v1/user/review-requests"

// reviewRequests reads, with credential, the page of what waits for the
// caller that query ("" for none) selects, and returns its entries and
// its next cursor, "" for none. It fails the test unless the answer is
// 200 with a page whose items are a list.
func (w *world) reviewRequests(t *testing.T, credential, query string) ([]reviewRequest, string) {
	t.Helper()
	path := reviewRequestsPath
	if query != "" {
		path += "?" + query
	}
	status, body := w.Call(t, http.MethodGet, path, credential, nil)
	var page struct {
		Items      []reviewRequest `json:"items"`
		NextCursor *string         `json:"next_cursor"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &page) != nil || page.Items == nil {
		t.Fatalf("GET %s = %d %s, want 200 with a page", path, status, body)
	}
	if page.NextCursor == nil {
		return page.Items, ""
	}
	return page.Items, *page.NextCursor
}

// waitingFor is the entry GET /user/review-requests owes the agent
// username for the change number of the workspace slug, from the change as
// GET answers it to dana: its current version and head, and the rules of
// the requirements in which the agent's entry is pending, in the landing's
// order.
func (w *world) waitingFor(t *testing.T, slug string, number int64, username string) reviewRequest {
	t.Helper()
	ch := w.answered(t, slug, number)
	want := reviewRequest{Workspace: slug, Number: number, Rules: []string{}}
	want.Ref, _ = ch["ref"].(string)
	want.HeadSHA, _ = ch["head_sha"].(string)
	version, _ := ch["version"].(float64)
	want.Version = int64(version)
	l, _ := ch["landing"].(map[string]any)
	reqs, _ := l["requirements"].([]any)
	for _, r := range reqs {
		req, _ := r.(map[string]any)
		agents, _ := req["agents"].([]any)
		if slices.ContainsFunc(agents, func(a any) bool {
			return reflect.DeepEqual(a, map[string]any{"username": username, "status": "pending"})
		}) {
			want.Rules = append(want.Rules, req["rule"].(string))
		}
	}
	return want
}

// newVersion commits files on top of branch of api, records the move as
// the next version of the change number of api, by the hub, waits until
// its mergeable is computed, and returns the new head.
func (w *world) newVersion(t *testing.T, branch string, number int64, files map[string]string) string {
	t.Helper()
	head := commit(t, w.api, branch, branch, files)
	w.record(t, branch, head, change.KindRef, change.Caller{})
	w.checked(t, "api", number)
	return head
}

// deployAndAuditNeedAgents is a policy whose rule deploy needs the agent
// sec and whose rule audit needs sec and the agent rev.
const deployAndAuditNeedAgents = `{"rules": [
	{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["sec"]}},
	{"name": "audit", "paths": ["audit/**"], "require": {"agents": ["sec", "rev"]}}]}`

func TestReviewRequests_ListWhatWaitsForTheAgentOldestCurrentVersionFirst(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	_, rev := w.agent(t, w.dana, "rev")
	w.assigned(t, "web", "sec")
	w.putPolicy(t, deployAndAuditNeedAgents)
	w.putPolicyIn(t, "web", deployNeedsSec)
	// listed reports an error unless the entries got are those owed to the
	// agent username for the changes of keys, pairs of a workspace and a
	// number, in that order.
	type key struct {
		slug   string
		number int64
	}
	listed := func(t *testing.T, when, username string, got []reviewRequest, keys ...key) {
		t.Helper()
		want := []reviewRequest{}
		for _, k := range keys {
			want = append(want, w.waitingFor(t, k.slug, k.number, username))
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s, the list is\n%+v, want\n%+v", when, got, want)
		}
	}

	if got, next := w.reviewRequests(t, sec, ""); len(got) != 0 || next != "" {
		t.Fatalf("before any change waits, the list is %+v with the cursor %q, want no entry and no cursor", got, next)
	}
	first := key{"api", w.openIn(t, "api", "api", "one", map[string]string{"deploy/one": "one\n", "audit/one": "one\n"})}
	w.checked(t, first.slug, first.number)
	second := key{"web", w.openIn(t, "web", "web", "two", map[string]string{"deploy/two": "two\n"})}
	w.checked(t, second.slug, second.number)
	third := key{"api", w.openIn(t, "api", "api--f1", "three", map[string]string{"deploy/three": "three\n"})}
	w.checked(t, third.slug, third.number)

	all, next := w.reviewRequests(t, sec, "")
	listed(t, "for sec", "sec", all, first, second, third)
	if len(all) == 3 && !slices.Equal(all[0].Rules, []string{"deploy", "audit"}) {
		t.Errorf("the rules of the change that touches both are %v, want deploy and audit", all[0].Rules)
	}
	if next != "" {
		t.Errorf("the whole list has the cursor %q, want none", next)
	}

	page, next := w.reviewRequests(t, sec, "limit=2")
	listed(t, "on the first page of two", "sec", page, first, second)
	if next == "" {
		t.Fatalf("the first page of two has no cursor, want one")
	}
	page, next = w.reviewRequests(t, sec, "limit=2&cursor="+next)
	listed(t, "on the second page of two", "sec", page, third)
	if next != "" {
		t.Errorf("the last page has the cursor %q, want none", next)
	}

	only, _ := w.reviewRequests(t, rev, "")
	listed(t, "for rev", "rev", only, first)
	if len(only) == 1 && !slices.Equal(only[0].Rules, []string{"audit"}) {
		t.Errorf("the rules that wait for rev are %v, want audit alone", only[0].Rules)
	}

	head := w.newVersion(t, "one", first.number, map[string]string{"deploy/one": "one again\n"})
	all, _ = w.reviewRequests(t, sec, "")
	listed(t, "after a new version of the first change", "sec", all, second, third, first)
	if len(all) == 3 && (all[2].Version != 2 || all[2].HeadSHA != head) {
		t.Errorf("the change with a new version is listed with version %d at %s, want 2 at %s", all[2].Version, all[2].HeadSHA, head)
	}
}

func TestReviewRequests_ListAChangeExactlyWhileItWaitsForTheAgent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, deployNeedsSec)
	n := w.openIn(t, "api", "api", "work", map[string]string{"deploy/work": "work\n"})
	w.checked(t, "api", n)
	// listed reports an error unless the list of sec holds the change n,
	// as the change is then, exactly when present.
	listed := func(t *testing.T, when string, present bool) {
		t.Helper()
		want := []reviewRequest{}
		if present {
			want = append(want, w.waitingFor(t, "api", n, "sec"))
		}
		if got, _ := w.reviewRequests(t, sec, ""); !reflect.DeepEqual(got, want) {
			t.Errorf("%s, the list of sec is %+v, want %+v", when, got, want)
		}
	}
	// sent sends a request as dana and fails the test unless it is
	// answered with the status want.
	sent := func(t *testing.T, method, path string, body any, want int) {
		t.Helper()
		if status, answer := w.Call(t, method, path, w.danaKey, body); status != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, status, answer, want)
		}
	}
	// given gives the verdict of sec on the change and returns its id.
	given := func(t *testing.T, verdict string) string {
		t.Helper()
		r := w.postVerdict(t, n, sec, map[string]any{"verdict": verdict})
		id, _ := r.json["id"].(string)
		if r.status != http.StatusCreated || id == "" {
			t.Fatalf("%s of %s = %d %s, want 201 with the verdict", verdict, change.Ref("api", n), r.status, r.body)
		}
		return id
	}

	listed(t, "while the change waits for sec", true)
	id := given(t, "approve")
	listed(t, "once sec approved", false)

	if r := w.withdraw(t, n, id, sec); r.status != http.StatusNoContent {
		t.Fatalf("DELETE the verdict of sec = %d %s, want 204", r.status, r.body)
	}
	listed(t, "once sec withdrew its verdict", true)
	if got := len(w.requests(t, 0)); got != 1 {
		t.Errorf("%d review requests after the withdrawal, want the 1 of the open", got)
	}

	given(t, "reject")
	listed(t, "once sec rejected", false)
	w.ask(t, n, sec, "May it?")
	listed(t, "once sec asked a person", false)
	if got := len(w.requests(t, 0)); got != 1 {
		t.Errorf("%d review requests after the question, want the 1 of the open", got)
	}

	w.newVersion(t, "work", n, map[string]string{"deploy/work": "work again\n"})
	listed(t, "after a new version", true)

	sent(t, http.MethodPatch, changePath("api", n), map[string]any{"state": "draft"}, http.StatusOK)
	listed(t, "while the change is a draft", false)
	sent(t, http.MethodPatch, changePath("api", n), map[string]any{"state": "open"}, http.StatusOK)
	listed(t, "once the draft is opened", true)

	w.putPolicy(t, `{"rules": [{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["sec"], "block": true}}]}`)
	listed(t, "while the rule blocks", false)
	w.putPolicy(t, deployNeedsSec)
	listed(t, "once the block is removed", true)

	sent(t, http.MethodDelete, agentsPath("api", "sec"), nil, http.StatusNoContent)
	listed(t, "while sec is not assigned", false)
	w.assigned(t, "api", "sec")
	listed(t, "once sec is assigned again", true)

	sent(t, http.MethodPost, changePath("api", n)+"/abandon", nil, http.StatusOK)
	listed(t, "once the change is abandoned", false)

	// A change that lands while it waits, by an override, leaves the list
	// as well.
	n = w.openIn(t, "api", "api", "hot", map[string]string{"deploy/hot": "hot\n"})
	w.checked(t, "api", n)
	listed(t, "while the second change waits for sec", true)
	if status, a := w.land(t, "api", n, w.danaKey, map[string]any{"override": map[string]any{"reason": "hotfix"}}); status != http.StatusOK || a["status"] != "landed" {
		t.Fatalf("land with an override = %d %v, want 200 landed", status, a)
	}
	listed(t, "once the second change landed", false)
}

func TestReviewRequests_LeaveOutAnArchivedWorkspaceWhereNoVerdictIsTaken(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.assigned(t, "web", "sec")
	numbers := map[string]int64{}
	for _, slug := range []string{"api", "web"} {
		w.putPolicyIn(t, slug, deployNeedsSec)
		numbers[slug] = w.openIn(t, slug, slug, "work", map[string]string{"deploy/work": "work\n"})
		w.checked(t, slug, numbers[slug])
	}
	want := []reviewRequest{w.waitingFor(t, "api", numbers["api"], "sec"), w.waitingFor(t, "web", numbers["web"], "sec")}
	if got, _ := w.reviewRequests(t, sec, ""); !reflect.DeepEqual(got, want) {
		t.Fatalf("the list of sec is %+v, want %+v", got, want)
	}

	if status, body := w.Call(t, http.MethodPost, "/api/v1/workspaces/api/archive", w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("POST the archive of api = %d %s, want 200", status, body)
	}

	w.wantLanding(t, "in the archived workspace", "api", numbers["api"], change.LandingPending, "deploy", "sec", "pending")
	if r := w.postVerdict(t, numbers["api"], sec, approves); r.status != http.StatusConflict || r.errorType() != "workspace_archived" {
		t.Fatalf("a verdict of sec in the archived api = %d %s, want 409 workspace_archived", r.status, r.body)
	}
	if got, _ := w.reviewRequests(t, sec, ""); !reflect.DeepEqual(got, want[1:]) {
		t.Errorf("once api is archived, the list of sec is %+v, want %+v", got, want[1:])
	}
}

func TestReviewRequests_AnswerEachCallerWhatItsCredentialCovers(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	changes := map[string]int64{}
	secID, _ := w.agent(t, w.dana, "sec")
	w.assigned(t, "web", "sec")
	for _, slug := range []string{"api", "web"} {
		w.putPolicyIn(t, slug, deployNeedsSec)
		changes[slug] = w.openIn(t, slug, slug, "work", map[string]string{"deploy/work": "work\n"})
		w.checked(t, slug, changes[slug])
	}
	pat := func(user, bound string, permissions ...string) string {
		return w.IssuePAT(t, identity.PATSpec{UserID: user, Permissions: permissions, Workspace: bound})
	}
	for _, tc := range []struct {
		name, credential string
		// status and errorType are the answer's, errorType "" for a page;
		// slugs are the workspaces of the page's entries, in order.
		status    int
		errorType string
		slugs     []string
	}{
		{"a person's API key", w.danaKey, http.StatusOK, "", nil},
		{"a person's token that reads changes", pat(w.dana, "", "changes:read"), http.StatusOK, "", nil},
		{"an agent's token that does not read changes", pat(secID, "", "git:read"), http.StatusForbidden, "insufficient_scope", nil},
		{"the admin token", w.Token, http.StatusForbidden, "forbidden", nil},
		{"an agent's token bound to a workspace", pat(secID, "api", "changes:read"), http.StatusOK, "", []string{"api"}},
		{"an agent's token bound to none", pat(secID, "", "changes:read"), http.StatusOK, "", []string{"api", "web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := w.Call(t, http.MethodGet, reviewRequestsPath, tc.credential, nil)
			var a struct {
				Items []reviewRequest `json:"items"`
				Error struct {
					ErrorType string `json:"error_type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(body, &a); err != nil || status != tc.status || a.Error.ErrorType != tc.errorType {
				t.Fatalf("GET %s = %d %s, want %d %s", reviewRequestsPath, status, body, tc.status, tc.errorType)
			}
			if tc.errorType != "" {
				return
			}
			want := []reviewRequest{}
			for _, slug := range tc.slugs {
				want = append(want, w.waitingFor(t, slug, changes[slug], "sec"))
			}
			// An empty page holds a list, never null.
			if !reflect.DeepEqual(a.Items, want) {
				t.Errorf("the list is %s, want the entries %+v", body, want)
			}
		})
	}
}

// loggedEvent is a hub event as the event log and the stream show it.
type loggedEvent struct {
	Type      string  `json:"type"`
	Workspace *string `json:"workspace"`
	Metadata  struct {
		Number int64  `json:"number"`
		Agent  string `json:"agent"`
	} `json:"metadata"`
}

// logged reads, with credential, the events of the log that the types
// filter selects.
func (w *world) logged(t *testing.T, credential, types string) []loggedEvent {
	t.Helper()
	path := "/api/v1/events/log?after=0&types=" + types
	status, body := w.Call(t, http.MethodGet, path, credential, nil)
	var page struct {
		Items []loggedEvent `json:"items"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
		t.Fatalf("GET %s = %d %s, want 200 with a page", path, status, body)
	}
	return page.Items
}

// streamed opens, with credential, the event stream from the start of the
// log with the types filter, and returns the first want events it sends,
// which come in the order of the log. A stream never says that it sent
// everything, so a test that must know what a caller is not shown reads up
// to an event written later that the caller is shown.
func (w *world) streamed(t *testing.T, credential, types string, want int) []loggedEvent {
	t.Helper()
	path := "/api/v1/events?after=0&types=" + types
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.URL(path), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("GET %s = %d %s, want 200 with an event stream", path, res.StatusCode, res.Header.Get("Content-Type"))
	}
	// frames takes the kind and the data of each frame; the reader ends
	// with the connection, which the deferred cancel closes.
	type frame struct{ event, data string }
	frames := make(chan frame, 64)
	go func() {
		defer close(frames)
		var f frame
		for sc := bufio.NewScanner(res.Body); sc.Scan(); {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				f.event = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				f.data = v
			} else if line == "" {
				select {
				case frames <- f:
				case <-ctx.Done():
					return
				}
				f = frame{}
			}
		}
	}()
	var events []loggedEvent
	limit := time.After(30 * time.Second)
	for len(events) < want {
		select {
		case f, ok := <-frames:
			switch {
			case !ok:
				t.Fatalf("the stream of %s ended after %d events, want %d", path, len(events), want)
			case f.event == "hub_event":
				var e loggedEvent
				if err := json.Unmarshal([]byte(f.data), &e); err != nil {
					t.Fatalf("decode the frame %s: %v", f.data, err)
				}
				events = append(events, e)
			}
		case <-limit:
			t.Fatalf("the stream of %s sent %d events in 30 s, want %d", path, len(events), want)
		}
	}
	return events
}

func TestReviewRequests_AreShownToTheReadersOfTheWorkspaceAndToNobodyElse(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	secID, _ := w.agent(t, w.dana, "sec")
	w.putPolicy(t, deployNeedsSec)
	n := w.openIn(t, "api", "api", "work", map[string]string{"deploy/work": "work\n"})
	w.checked(t, "api", n)
	auditor := func(agent string) string {
		return w.IssuePAT(t, identity.PATSpec{UserID: agent, Permissions: []string{"changes:read", "audit:read"}})
	}

	// aside is the outsider oz's repository in another org, which waits
	// for oz's agent other. Its request is written after the one of api,
	// so a caller who reads aside and not api has been shown everything
	// before it once that request arrives: a request of api that leaked
	// would have come first.
	ext := w.CreateOrg(t, "ext")
	w.AddMember(t, ext, w.oz)
	w.addRepository(t, "aside", w.oz, ext)
	otherID, _ := w.unassignedAgent(t, w.oz, "other")
	for _, put := range []struct{ path, doc string }{
		{agentsPath("aside", "other"), ""},
		{"/api/v1/workspaces/aside/policy", `{"default": {"agents": ["other"]}}`},
	} {
		var body any
		if put.doc != "" {
			body = put.doc
		}
		if status, answer := w.Call(t, http.MethodPut, put.path, w.ozKey, body); status != http.StatusOK && status != http.StatusCreated {
			t.Fatalf("PUT %s = %d %s, want it stored", put.path, status, answer)
		}
	}
	aside := w.openIn(t, "aside", "aside", "work", map[string]string{"work": "work\n"}, func(in *change.OpenInput) {
		in.Caller.UserID, in.Caller.Username = w.oz, "oz"
	})
	w.checked(t, "aside", aside)
	// A second change of api waits for nobody: its open is the event the
	// owner is shown after the request.
	w.checked(t, "api", w.openIn(t, "api", "api", "plain", map[string]string{"plain": "plain\n"}))

	// wantRequest reports an error unless events are the one request that
	// asks agent for the change number of the workspace slug.
	wantRequest := func(t *testing.T, how string, events []loggedEvent, slug string, number int64, agent string) {
		t.Helper()
		if len(events) != 1 || events[0].Type != reviewRequested || events[0].Workspace == nil || *events[0].Workspace != slug ||
			events[0].Metadata.Number != number || events[0].Metadata.Agent != agent {
			t.Errorf("%s shows %+v, want the one request that asks %s for %s", how, events, agent, change.Ref(slug, number))
		}
	}
	for _, tc := range []struct {
		name, credential string
		// sees says that the caller is shown the request of api; one who
		// is not is shown the request of aside alone.
		sees bool
	}{
		{"the owner of the workspace", w.danaKey, true},
		{"a member of its org", w.melKey, true},
		{"the agent it names", auditor(secID), true},
		{"an agent that is not assigned", auditor(otherID), false},
		{"a user outside the org", w.ozKey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			slug, number, agent := "api", n, "sec"
			if !tc.sees {
				slug, number, agent = "aside", aside, "other"
			}
			wantRequest(t, "the log", w.logged(t, tc.credential, reviewRequested), slug, number, agent)
			wantRequest(t, "the stream", w.streamed(t, tc.credential, reviewRequested, 1), slug, number, agent)
		})
	}
	t.Run("the types filter selects it as every other type", func(t *testing.T) {
		t.Parallel()
		of := func(events []loggedEvent) (got int) {
			for _, e := range events {
				if e.Type == reviewRequested {
					got++
				}
			}
			return got
		}
		every := w.logged(t, w.danaKey, "parley.change.*")
		if got := of(every); got != 1 {
			t.Errorf("types=parley.change.* selects %d review requests, want 1", got)
		}
		if got := w.streamed(t, w.danaKey, "parley.change.*", len(every)); !reflect.DeepEqual(got, every) {
			t.Errorf("the stream with types=parley.change.* sends %+v, want the events of the log %+v", got, every)
		}
		opens := w.logged(t, w.danaKey, "parley.change.open")
		if len(opens) != 2 || of(opens) != 0 {
			t.Errorf("types=parley.change.open selects %+v, want the opens of the two changes and no review request", opens)
		}
		// The second open was written after the request, so a stream that
		// sent both opens has passed it.
		if got := w.streamed(t, w.danaKey, "parley.change.open", 2); !reflect.DeepEqual(got, opens) {
			t.Errorf("the stream with types=parley.change.open sends %+v, want the two opens %+v", got, opens)
		}
	})
}
