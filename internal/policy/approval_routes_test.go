package policy_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// The types of the events a verdict records.
const (
	eventApprove = "parley.change.approve"
	eventReject  = "parley.change.reject"
)

// wholeSecondsUTC is a time as the routes write it.
var wholeSecondsUTC = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)

// verdictEvents are the events of the verdicts after seq, by type.
func (w *world) verdictEvents(t *testing.T, seq int64) []event.Record {
	t.Helper()
	return slices.Concat(w.eventsAfter(t, seq, eventApprove), w.eventsAfter(t, seq, eventReject), w.eventsAfter(t, seq, eventNeedsPerson))
}

func TestPostApproval_StoresTheVerdictOnTheNamedOrCurrentVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	melPAT := w.IssuePAT(t, identity.PATSpec{UserID: w.mel, Permissions: []string{"changes:approve"}})
	secID, sec := w.agent(t, w.dana, "sec")
	changes := []struct {
		state  string
		number int64
	}{
		{"open", w.openPushed(t, "open").number},
		{"draft", w.openPushed(t, "draft", func(in *change.OpenInput) { in.Draft = true }).number},
	}
	callers := []struct {
		name, credential, actorType, id, username string
	}{
		{"dana's API key", w.danaKey, "api_key", w.dana, "dana"},
		{"mel's API key", w.melKey, "api_key", w.mel, "mel"},
		{"mel's PAT with changes:approve", melPAT, "pat", w.mel, "mel"},
	}
	long := strings.Repeat("é", 16000)
	bodies := []struct {
		name string
		body map[string]any
	}{
		{"approve", map[string]any{"verdict": "approve"}},
		{"reject with a comment", map[string]any{"verdict": "reject", "comment": "no tests"}},
		{"approve on version 1", map[string]any{"verdict": "approve", "version": 1}},
		{"approve with a comment of 16000 characters", map[string]any{"verdict": "approve", "comment": long}},
	}
	config, model, runURL := strings.Repeat("é", 200), strings.Repeat("é", 100), "https://ci.example/"+strings.Repeat("r", 2048-19)
	ofAgents := slices.Concat(bodies, []struct {
		name string
		body map[string]any
	}{
		{"approve of a reviewer with all it says", map[string]any{"verdict": "approve", "reviewer": map[string]any{"config": config, "model": model, "url": runURL}}},
		{"reject of a reviewer with its configuration", map[string]any{"verdict": "reject", "reviewer": map[string]any{"config": "4f1c"}}},
		{"question of a reviewer with its model and run", map[string]any{"verdict": "needs_person", "question": "May it?",
			"reviewer": map[string]any{"model": "m-1", "url": "http://ci.example/9"}}},
	})
	callers = append(callers, struct{ name, credential, actorType, id, username string }{"the agent sec", sec, "pat", secID, "sec"})
	for _, ch := range changes {
		for _, c := range callers {
			given := bodies
			if c.username == "sec" {
				given = ofAgents
			}
			for _, b := range given {
				t.Run(ch.state+", "+c.name+", "+b.name, func(t *testing.T) {
					w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `DELETE FROM change_approvals`)
						return err
					})
					r := w.postVerdict(t, ch.number, c.credential, b.body)
					if r.status != http.StatusCreated {
						t.Fatalf("= %d %s, want 201", r.status, r.body)
					}
					a := r.json
					id, _ := a["id"].(string)
					if _, err := uuid.Parse(id); err != nil {
						t.Errorf("id %q is not a UUID: %v", id, err)
					}
					comment, _ := b.body["comment"].(string)
					want := map[string]any{
						"change": float64(ch.number), "version": 1.0, "verdict": b.body["verdict"], "comment": comment,
						"by":           map[string]any{"actor_type": c.actorType, "actor_id": c.id, "username": c.username},
						"carried_from": nil, "question": b.body["question"], "answers": []any{}, "reviewer": nil,
					}
					if said, ok := b.body["reviewer"].(map[string]any); ok {
						want["reviewer"] = map[string]any{"config": said["config"], "model": said["model"], "url": said["url"]}
					}
					for k, v := range want {
						if !reflect.DeepEqual(a[k], v) {
							t.Errorf("%s = %v, want %v", k, a[k], v)
						}
					}
					if _, ok := a["counts_for"].([]any); !ok {
						t.Errorf("counts_for = %v, want an array", a["counts_for"])
					}
					if at, _ := a["created_at"].(string); !wholeSecondsUTC.MatchString(at) {
						t.Errorf("created_at = %v, want RFC 3339 in UTC with whole seconds", a["created_at"])
					}
					if listed := w.onVersion(t, ch.number, 1); len(listed) != 1 || !reflect.DeepEqual(listed[0]["reviewer"], want["reviewer"]) {
						t.Errorf("the list answers %v, want the verdict with the reviewer %v", listed, want["reviewer"])
					}
					if ids := w.verdictIDs(t, ch.number, 1, c.id); !reflect.DeepEqual(ids, []string{id}) {
						t.Errorf("verdicts of %s on version 1 = %v, want [%s]", c.username, ids, id)
					}
				})
			}
		}
	}
}

func TestPostApproval_ReplacesTheUsersVerdictOnTheVersion(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	w := newWorld(t, func(d *policy.Deps) { d.Now = clock.Now })
	n := w.openPushed(t, "work").number
	melPAT := w.IssuePAT(t, identity.PATSpec{UserID: w.mel, Permissions: []string{"changes:approve"}})
	first := w.postVerdict(t, n, w.melKey, map[string]any{"verdict": "approve"})
	if first.status != http.StatusCreated {
		t.Fatalf("first verdict = %d %s, want 201", first.status, first.body)
	}
	clock.Advance(time.Second)
	second := w.postVerdict(t, n, melPAT, map[string]any{"verdict": "reject", "comment": "broke the build"})
	if second.status != http.StatusOK {
		t.Fatalf("second verdict = %d %s, want 200", second.status, second.body)
	}
	if second.json["id"] == first.json["id"] || second.json["verdict"] != "reject" ||
		second.json["comment"] != "broke the build" || second.json["carried_from"] != nil {
		t.Errorf("second verdict = %s, want a new id, reject, its comment and carried_from null (first %s)", second.body, first.body)
	}
	firstAt, err1 := time.Parse(time.RFC3339, first.json["created_at"].(string))
	secondAt, err2 := time.Parse(time.RFC3339, second.json["created_at"].(string))
	if err1 != nil || err2 != nil || !secondAt.After(firstAt) {
		t.Errorf("second verdict created_at %v, want after the first's %v", second.json["created_at"], first.json["created_at"])
	}
	if ids := w.listedIDs(t, n, w.danaKey); !reflect.DeepEqual(ids, []string{second.json["id"].(string)}) {
		t.Errorf("listed verdicts = %v, want only %v", ids, second.json["id"])
	}
	if r := w.withdraw(t, n, first.json["id"].(string), w.melKey); r.status != http.StatusNotFound || r.errorType() != "not_found" {
		t.Errorf("withdraw the replaced verdict = %d %s, want 404 not_found", r.status, r.body)
	}
}

// saying is an approval whose reviewer is said.
func saying(said any) map[string]any {
	return map[string]any{"verdict": "approve", "reviewer": said}
}

func TestPostApproval_RefusesAndStoresNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	n := w.openPushed(t, "work").number
	forked := w.openTouching(t, "forked", "f.txt", func(in *change.OpenInput) { in.SourceWorkspace = "api--f1" })
	melNoScope := w.IssuePAT(t, identity.PATSpec{UserID: w.mel, Permissions: []string{"changes:read", "changes:write"}})
	boundToFork := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:approve"}, Workspace: "api--f1"})
	_, sec := w.agent(t, w.dana, "sec")
	rev, elsewhere := w.unassignedAgent(t, w.dana, "rev")
	w.AssignAgent(t, "web", rev, w.dana)
	approve := map[string]any{"verdict": "approve"}
	path := func(slug, number string) string {
		return "/api/v1/workspaces/" + slug + "/changes/" + number + "/approvals"
	}
	at1 := path("api", "1")
	cases := []struct {
		name, path, credential string
		body                   any
		status                 int
		errorType              string
	}{
		{"admin token, valid body", at1, w.Token, approve, http.StatusForbidden, "forbidden"},
		{"admin token, invalid body", at1, w.Token, map[string]any{"verdict": "nope"}, http.StatusForbidden, "forbidden"},

		{"PAT without changes:approve", at1, melNoScope, approve, http.StatusForbidden, "insufficient_scope"},
		{"PAT without changes:approve, unknown workspace", path("nosuch", "1"), melNoScope, approve, http.StatusForbidden, "insufficient_scope"},
		{"outsider", at1, w.ozKey, approve, http.StatusNotFound, "not_found"},
		{"outsider, unknown workspace", path("nosuch", "1"), w.ozKey, approve, http.StatusNotFound, "not_found"},
		{"token bound to a fork, on its parent, for the fork's change", approvalsPath(forked), boundToFork, approve, http.StatusForbidden, "token_bound"},

		{"no verdict", at1, w.danaKey, map[string]any{}, http.StatusBadRequest, "invalid_request"},
		{"unknown verdict", at1, w.danaKey, map[string]any{"verdict": "maybe"}, http.StatusBadRequest, "invalid_request"},
		{"comment of 16001 characters", at1, w.danaKey, map[string]any{"verdict": "approve", "comment": strings.Repeat("é", 16001)}, http.StatusBadRequest, "invalid_request"},
		{"comment not a string", at1, w.danaKey, map[string]any{"verdict": "approve", "comment": nil}, http.StatusBadRequest, "invalid_request"},
		{"version 0", at1, w.danaKey, map[string]any{"verdict": "approve", "version": 0}, http.StatusBadRequest, "invalid_request"},
		{"version -1", at1, w.danaKey, map[string]any{"verdict": "approve", "version": -1}, http.StatusBadRequest, "invalid_request"},
		{"version not a number", at1, w.danaKey, map[string]any{"verdict": "approve", "version": "two"}, http.StatusBadRequest, "invalid_request"},
		{"version null", at1, w.danaKey, map[string]any{"verdict": "approve", "version": nil}, http.StatusBadRequest, "invalid_request"},
		{"version not an integer", at1, w.danaKey, map[string]any{"verdict": "approve", "version": 1.5}, http.StatusBadRequest, "invalid_request"},
		{"unknown member", at1, w.danaKey, map[string]any{"verdict": "approve", "extra": 1}, http.StatusBadRequest, "invalid_request"},
		{"not an object", at1, w.danaKey, []any{"approve"}, http.StatusBadRequest, "invalid_request"},

		{"reviewer not an object", at1, sec, saying("sec"), http.StatusBadRequest, "invalid_request"},
		{"reviewer null", at1, sec, saying(nil), http.StatusBadRequest, "invalid_request"},
		{"reviewer empty", at1, sec, saying(map[string]any{}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.name", at1, sec, saying(map[string]any{"config": "c", "name": "n"}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.config empty", at1, sec, saying(map[string]any{"config": ""}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.config of 201 characters", at1, sec, saying(map[string]any{"config": strings.Repeat("é", 201)}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.config of two lines", at1, sec, saying(map[string]any{"config": "a\nb"}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.config null", at1, sec, saying(map[string]any{"config": nil, "model": "m"}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.model empty", at1, sec, saying(map[string]any{"model": ""}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.model of 101 characters", at1, sec, saying(map[string]any{"model": strings.Repeat("é", 101)}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.model of two lines", at1, sec, saying(map[string]any{"model": "a\u2028b"}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.model a number", at1, sec, saying(map[string]any{"model": 5}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.url of another scheme", at1, sec, saying(map[string]any{"url": "ftp://ci.example/9"}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.url that is relative", at1, sec, saying(map[string]any{"url": "/runs/9"}), http.StatusBadRequest, "invalid_request"},
		{"reviewer.url of 2049 characters", at1, sec, saying(map[string]any{"url": "https://ci.example/" + strings.Repeat("r", 2049-19)}), http.StatusBadRequest, "invalid_request"},
		{"reviewer of a person", at1, w.danaKey, saying(map[string]any{"config": "c"}), http.StatusBadRequest, "invalid_request"},

		{"unknown change", path("api", "99"), w.danaKey, approve, http.StatusNotFound, "change_not_found"},
		{"number not a number", path("api", "abc"), w.danaKey, approve, http.StatusNotFound, "change_not_found"},
		{"number 0", path("api", "0"), w.danaKey, approve, http.StatusNotFound, "change_not_found"},
		{"unknown change with an invalid body", path("api", "99"), w.danaKey, map[string]any{"verdict": "maybe"}, http.StatusNotFound, "change_not_found"},
		{"version the change does not have", at1, w.danaKey, map[string]any{"verdict": "approve", "version": 7}, http.StatusNotFound, "not_found"},

		{"question with the admin token", at1, w.Token, asks("May it?"), http.StatusForbidden, "forbidden"},
		{"question with a PAT without changes:approve", at1, melNoScope, asks("May it?"), http.StatusForbidden, "insufficient_scope"},
		{"question of an agent assigned to another workspace alone", at1, elsewhere, asks("May it?"), http.StatusNotFound, "not_found"},
		{"question with a token bound to a fork", at1, boundToFork, asks("May it?"), http.StatusForbidden, "token_bound"},
		{"question of an outsider", at1, w.ozKey, asks("May it?"), http.StatusNotFound, "not_found"},
		{"question on an unknown change", path("api", "99"), sec, asks("May it?"), http.StatusNotFound, "change_not_found"},
		{"question on a version the change does not have", at1, sec,
			map[string]any{"verdict": "needs_person", "question": "May it?", "version": 7}, http.StatusNotFound, "not_found"},
	}
	if n != 1 {
		t.Fatalf("the change is number %d, want 1", n)
	}
	seq := w.seq(t)
	bodies := map[string][]byte{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := w.send(t, http.MethodPost, tc.path, tc.credential, tc.body, nil)
			if r.status != tc.status || r.errorType() != tc.errorType {
				t.Errorf("= %d %s, want %d %s", r.status, r.body, tc.status, tc.errorType)
			}
			bodies[tc.name] = r.body
			if member, _, _ := strings.Cut(tc.name, " "); strings.HasPrefix(member, "reviewer") && !strings.Contains(string(r.body), member) {
				t.Errorf("the refusal %s does not name %s", r.body, member)
			}
			if got := w.count(t, "change_approvals"); got != 0 {
				t.Errorf("%d verdicts stored, want none", got)
			}
			if evs := w.verdictEvents(t, seq); len(evs) != 0 {
				t.Errorf("%d verdict events written, want none", len(evs))
			}
		})
	}
	if a, b := bodies["outsider"], bodies["outsider, unknown workspace"]; string(a) != string(b) {
		t.Errorf("the outsider's refusal %s differs from that of an unknown workspace %s", a, b)
	}
}

// txProbe passes the policy component's events on and records, for each
// verdict event, whether the verdict it names is visible through the
// transaction the event is written in, and for each check event the status
// and updated_at, in seconds, of the result it names as that transaction
// reads them.
type txProbe struct {
	policy.EventWriter
	mu      sync.Mutex
	visible map[string]bool
	results [][2]any
}

func (p *txProbe) Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error) {
	if in.Type == eventCheck {
		raw, err := json.Marshal(in.Metadata)
		if err != nil {
			return event.Record{}, err
		}
		var meta struct {
			Number, Version int64
			Name            string
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			return event.Record{}, err
		}
		var (
			status  string
			updated int64
		)
		if err := tx.QueryRowContext(ctx, `SELECT status, updated_at FROM change_checks
WHERE workspace_slug = ? AND number = ? AND version = ? AND name = ?`, *in.Workspace, meta.Number, meta.Version, meta.Name).
			Scan(&status, &updated); err != nil {
			return event.Record{}, err
		}
		p.mu.Lock()
		p.results = append(p.results, [2]any{status, updated / 1e9})
		p.mu.Unlock()
	}
	if in.Type == eventApprove || in.Type == eventReject || in.Type == eventNeedsPerson {
		raw, err := json.Marshal(in.Metadata)
		if err != nil {
			return event.Record{}, err
		}
		var meta struct {
			ApprovalID string `json:"approval_id"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			return event.Record{}, err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM change_approvals WHERE id = ?`, meta.ApprovalID).Scan(&n); err != nil {
			return event.Record{}, err
		}
		p.mu.Lock()
		p.visible[meta.ApprovalID] = n == 1
		p.mu.Unlock()
	}
	return p.EventWriter.Emit(ctx, tx, in)
}

func TestPostApproval_WritesOneEventInTheVerdictsTransaction(t *testing.T) {
	t.Parallel()
	probe := &txProbe{visible: map[string]bool{}}
	w := newWorld(t, func(d *policy.Deps) {
		probe.EventWriter = d.Events
		d.Events = probe
	})
	n := w.openPushed(t, "work").number
	melPAT := w.IssuePAT(t, identity.PATSpec{UserID: w.mel, Permissions: []string{"changes:approve"}})
	secID, sec := w.agent(t, w.dana, "sec")
	answers := map[string]any{"answers": []any{}}
	cases := []struct {
		name, credential string
		body             map[string]any
		eventType        string
		actorType        string
		actorID          string
		// more is the metadata besides that of every verdict.
		more map[string]any
	}{
		{"approve by dana's API key", w.danaKey, approves, eventApprove, "api_key", w.dana, answers},
		{"reject by mel's PAT", melPAT, rejects, eventReject, "pat", w.mel, answers},
		{"replacement by dana", w.danaKey, rejects, eventReject, "api_key", w.dana, answers},
		{"question of an agent", sec, asks("May it?"), eventNeedsPerson, "pat", secID, map[string]any{"agent": "sec", "question": "May it?"}},
		{"approve by an agent that says what it is", sec, saying(map[string]any{"config": "4f1c", "model": "m-1"}), eventApprove, "pat", secID,
			map[string]any{"answers": []any{}, "reviewer": map[string]any{"config": "4f1c", "model": "m-1", "url": nil}}},
		{"reject by an agent that says where it ran", sec, map[string]any{"verdict": "reject", "reviewer": map[string]any{"url": "https://ci.example/9"}}, eventReject, "pat", secID,
			map[string]any{"answers": []any{}, "reviewer": map[string]any{"config": nil, "model": nil, "url": "https://ci.example/9"}}},
		{"question of an agent that says what it is", sec,
			map[string]any{"verdict": "needs_person", "question": "May it?", "reviewer": map[string]any{"config": "4f1c"}}, eventNeedsPerson, "pat", secID,
			map[string]any{"agent": "sec", "question": "May it?", "reviewer": map[string]any{"config": "4f1c", "model": nil, "url": nil}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seq := w.seq(t)
			r := w.postVerdict(t, n, tc.credential, tc.body)
			if r.status != http.StatusCreated && r.status != http.StatusOK {
				t.Fatalf("= %d %s, want the approval", r.status, r.body)
			}
			evs := w.verdictEvents(t, seq)
			if len(evs) != 1 {
				t.Fatalf("%d verdict events, want 1", len(evs))
			}
			e := evs[0]
			if e.Type != tc.eventType || e.Workspace == nil || *e.Workspace != "api" || e.ResourceType != "change" ||
				e.ResourceID != "1" || e.Action != tc.body["verdict"] || e.ActorType != tc.actorType ||
				e.ActorID == nil || *e.ActorID != tc.actorID || e.SessionID != nil {
				t.Errorf("event = %+v, want %s of api change 1 by %s %s with no session", e, tc.eventType, tc.actorType, tc.actorID)
			}
			var meta map[string]any
			if err := json.Unmarshal(e.Metadata, &meta); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"version": 1.0, "approval_id": r.json["id"], "counts_for": r.json["counts_for"],
				"number": 1.0, "ref": change.Ref("api", 1), "reviewer": nil}
			maps.Copy(want, tc.more)
			if !reflect.DeepEqual(meta, want) {
				t.Errorf("metadata = %v, want %v", meta, want)
			}
			probe.mu.Lock()
			defer probe.mu.Unlock()
			if id, _ := r.json["id"].(string); !probe.visible[id] {
				t.Errorf("the event of %s was not written in the transaction that stored the verdict", id)
			}
		})
	}
}

func TestListApprovals_ListsTheVerdictsNewestFirst(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	w := newWorld(t, func(d *policy.Deps) { d.Now = clock.Now })
	n := w.openPushed(t, "work").number
	quiet := w.openPushed(t, "quiet").number
	melRead := w.IssuePAT(t, identity.PATSpec{UserID: w.mel, Permissions: []string{"changes:read"}})
	give := func(credential, verdict string) any {
		t.Helper()
		clock.Advance(time.Second)
		r := w.postVerdict(t, n, credential, map[string]any{"verdict": verdict})
		if r.status != http.StatusCreated {
			t.Fatalf("%s = %d %s, want 201", verdict, r.status, r.body)
		}
		return r.json
	}
	melOn1 := give(w.melKey, "approve")
	// Version 2 edits the file version 1 added, so it is not patch-equivalent.
	head := commit(t, w.api, "work", "work", map[string]string{"work.txt": "changed\n"})
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		_, err := w.changes.RecordVersion(ctx, tx, change.VersionInput{Workspace: "api", Branch: "work", Head: head,
			Kind: change.KindCommit, Caller: w.danaCaller()})
		return err
	})
	danaOn2 := give(w.danaKey, "reject")
	melOn2 := give(w.melKey, "approve")
	if cf := danaOn2.(map[string]any)["counts_for"]; !reflect.DeepEqual(cf, []any{"default"}) {
		t.Fatalf("dana's verdict counts for %v, want [default]", cf)
	}

	r := w.get(t, approvalsPath(n), melRead)
	items, _ := r.json["items"].([]any)
	if r.status != http.StatusOK || !reflect.DeepEqual(items, []any{melOn2, danaOn2, melOn1}) || r.json["next_cursor"] != nil {
		t.Fatalf("list = %d %s, want mel's verdict on 2, dana's on 2, mel's on 1 as recorded, no next cursor", r.status, r.body)
	}
	for _, item := range items {
		if len(item.(map[string]any)) != 12 {
			t.Errorf("item %v has %d members, want the 12 of an approval", item, len(item.(map[string]any)))
		}
	}
	for _, tc := range []struct {
		name, query string
		want        []any
		more        bool
	}{
		{"version 1", "?version=1", []any{melOn1}, false},
		{"version 2", "?version=2", []any{melOn2, danaOn2}, false},
		{"a page of one", "?limit=1", []any{melOn2}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := w.get(t, approvalsPath(n)+tc.query, melRead)
			if r.status != http.StatusOK || !reflect.DeepEqual(r.json["items"], tc.want) || (r.json["next_cursor"] != nil) != tc.more {
				t.Errorf("= %d %s, want %v with a next cursor %v", r.status, r.body, tc.want, tc.more)
			}
		})
	}
	first := w.get(t, approvalsPath(n)+"?limit=1", melRead)
	cursor, _ := first.json["next_cursor"].(string)
	next := w.get(t, approvalsPath(n)+"?limit=1&cursor="+url.QueryEscape(cursor), melRead)
	if items, _ := next.json["items"].([]any); next.status != http.StatusOK || len(items) != 1 || !reflect.DeepEqual(items[0], danaOn2) {
		t.Errorf("second page of one = %d %s, want dana's verdict", next.status, next.body)
	}
	if r := w.get(t, approvalsPath(quiet), melRead); r.status != http.StatusOK || !reflect.DeepEqual(r.json["items"], []any{}) {
		t.Errorf("list of a change with no verdict = %d %s, want items []", r.status, r.body)
	}
}

func TestDeleteApproval_WithdrawsOnlyThatVerdict(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	n := w.openPushed(t, "work").number
	melApprove := w.IssuePAT(t, identity.PATSpec{UserID: w.mel, Permissions: []string{"changes:approve"}})
	dana := w.postVerdict(t, n, w.danaKey, map[string]any{"verdict": "approve"})
	if dana.status != http.StatusCreated {
		t.Fatalf("dana's verdict = %d %s, want 201", dana.status, dana.body)
	}
	for _, tc := range []struct{ name, credential string }{
		{"mel's API key, which gave it", w.melKey},
		{"mel's PAT, which did not give it", melApprove},
		{"dana's API key, the owner's", w.danaKey},
		{"the admin token", w.Token},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := w.postVerdict(t, n, w.melKey, map[string]any{"verdict": "approve"})
			if v.status != http.StatusCreated {
				t.Fatalf("mel's verdict = %d %s, want 201", v.status, v.body)
			}
			id, seq := v.json["id"].(string), w.seq(t)
			if r := w.withdraw(t, n, id, tc.credential); r.status != http.StatusNoContent || len(r.body) != 0 {
				t.Fatalf("withdraw = %d %q, want 204 with no body", r.status, r.body)
			}
			if ids := w.listedIDs(t, n, w.danaKey); !reflect.DeepEqual(ids, []string{dana.json["id"].(string)}) {
				t.Errorf("listed verdicts = %v, want dana's %v alone", ids, dana.json["id"])
			}
			if evs := w.verdictEvents(t, seq); len(evs) != 0 {
				t.Errorf("%d verdict events written, want none", len(evs))
			}
			if r := w.withdraw(t, n, id, tc.credential); r.status != http.StatusNotFound || r.errorType() != "not_found" {
				t.Errorf("withdraw again = %d %s, want 404 not_found", r.status, r.body)
			}
		})
	}

	// A pure rebase carries dana's and mel's verdicts on version 1 to
	// version 2; withdrawing one copy of a verdict leaves the other.
	if v := w.postVerdict(t, n, w.melKey, map[string]any{"verdict": "approve"}); v.status != http.StatusCreated {
		t.Fatalf("mel's verdict = %d %s, want 201", v.status, v.body)
	}
	w.record(t, "work", w.rebased(t, "work", map[string]string{"work.txt": "work\n"}), change.KindRebase, w.danaCaller())
	onOne, onTwo := byUsername(w.onVersion(t, n, 1)), byUsername(w.onVersion(t, n, 2))
	if len(onOne) != 2 || len(onTwo) != 2 {
		t.Fatalf("verdicts on version 1 %v and on version 2 %v, want dana's and mel's on each", onOne, onTwo)
	}
	for _, tc := range []struct {
		name string
		// withdrawn is the verdict withdrawn, kept the copy that stays.
		withdrawn, kept map[string]any
	}{
		{"dana's verdict on version 1 leaves its copy on version 2", onOne["dana"], onTwo["dana"]},
		{"mel's copy on version 2 leaves the verdict on version 1", onTwo["mel"], onOne["mel"]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r := w.withdraw(t, n, tc.withdrawn["id"].(string), w.danaKey); r.status != http.StatusNoContent {
				t.Fatalf("withdraw = %d %s, want 204", r.status, r.body)
			}
			withdrawn := byUsername(w.onVersion(t, n, int64(tc.withdrawn["version"].(float64))))[tc.withdrawn["by"].(map[string]any)["username"].(string)]
			if withdrawn != nil {
				t.Errorf("after the withdrawal the withdrawn verdict is still listed: %v", withdrawn)
			}
			kept := byUsername(w.onVersion(t, n, int64(tc.kept["version"].(float64))))[tc.kept["by"].(map[string]any)["username"].(string)]
			if kept == nil || kept["id"] != tc.kept["id"] {
				t.Errorf("after the withdrawal the kept verdict = %v, want %v", kept, tc.kept)
			}
		})
	}
}

func TestDeleteApproval_RefusesACallerWhoMayNotWithdraw(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	n := w.openPushed(t, "work").number
	dave := w.CreateUser(t, "dave")
	w.AddMember(t, w.org, dave)
	v := w.postVerdict(t, n, w.danaKey, map[string]any{"verdict": "approve"})
	if v.status != http.StatusCreated {
		t.Fatalf("dana's verdict = %d %s, want 201", v.status, v.body)
	}
	id := v.json["id"].(string)
	for _, tc := range []struct {
		name, credential string
		status           int
		errorType        string
	}{
		{"mel, a member", w.melKey, http.StatusForbidden, "forbidden"},
		{"dave, another member", w.IssueKey(t, dave), http.StatusForbidden, "forbidden"},
		{"dana's PAT without changes:approve", w.IssuePAT(t, identity.PATSpec{UserID: w.dana,
			Permissions: []string{"changes:read", "changes:write"}}), http.StatusForbidden, "insufficient_scope"},
		{"oz, an outsider", w.ozKey, http.StatusNotFound, "not_found"},
		{"dana's PAT bound to her fork", w.IssuePAT(t, identity.PATSpec{UserID: w.dana,
			Permissions: []string{"changes:approve"}, Workspace: "api--f1"}), http.StatusForbidden, "token_bound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r := w.withdraw(t, n, id, tc.credential); r.status != tc.status || r.errorType() != tc.errorType {
				t.Errorf("= %d %s, want %d %s", r.status, r.body, tc.status, tc.errorType)
			}
			if ids := w.listedIDs(t, n, w.danaKey); !slices.Contains(ids, id) {
				t.Errorf("listed verdicts = %v, want dana's %s still among them", ids, id)
			}
		})
	}
}

func TestDeleteApproval_RefusesAndRemovesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ids := map[int64]string{}
	numbers := map[string]int64{}
	for _, b := range []string{"one", "two"} {
		numbers[b] = w.openPushed(t, b).number
		r := w.postVerdict(t, numbers[b], w.melKey, map[string]any{"verdict": "approve"})
		if r.status != http.StatusCreated {
			t.Fatalf("mel's verdict on %s = %d %s, want 201", b, r.status, r.body)
		}
		ids[numbers[b]] = r.json["id"].(string)
	}
	one := numbers["one"]
	cases := []struct {
		name      string
		number    int64
		id        string
		status    int
		errorType string
	}{
		{"a random UUID", one, uuid.NewV4().String(), http.StatusNotFound, "not_found"},
		{"not a UUID", one, "not-a-uuid", http.StatusNotFound, "not_found"},
		{"a verdict of another change", one, ids[numbers["two"]], http.StatusNotFound, "not_found"},
		{"an unknown change", 99, ids[one], http.StatusNotFound, "change_not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r := w.withdraw(t, tc.number, tc.id, w.danaKey); r.status != tc.status || r.errorType() != tc.errorType {
				t.Errorf("= %d %s, want %d %s", r.status, r.body, tc.status, tc.errorType)
			}
			if got := w.count(t, "change_approvals"); got != len(ids) {
				t.Errorf("%d verdicts stored, want the %d as before", got, len(ids))
			}
		})
	}
}

func TestEvidenceWrites_RefuseAClosedChangeOrAnArchivedWorkspace(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	landed, abandoned, open := w.openPushed(t, "landed").number, w.openPushed(t, "abandoned").number, w.openPushed(t, "open").number
	verdicts := map[int64]string{}
	for _, n := range []int64{landed, abandoned, open} {
		v := w.postVerdict(t, n, w.melKey, map[string]any{"verdict": "approve"})
		if v.status != http.StatusCreated {
			t.Fatalf("mel's verdict on %d = %d %s, want 201", n, v.status, v.body)
		}
		verdicts[n] = v.json["id"].(string)
		if r := w.putCheck(t, n, "test", w.danaKey, map[string]any{"status": "pending"}); r.status != http.StatusOK {
			t.Fatalf("pending report on %d = %d %s, want 200", n, r.status, r.body)
		}
	}
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		if err := w.changes.SetLanded(ctx, tx, "api", landed, change.Landed{SHA: w.base, At: time.Now(),
			By: change.Actor{ActorType: change.CredentialAPIKey, ActorID: new(w.dana), Username: new("dana")}, LandID: "l1"}); err != nil {
			return err
		}
		return w.changes.Abandon(ctx, tx, "api", abandoned, "undone", w.danaCaller())
	})
	stored := map[int64]map[string]any{}
	for _, n := range []int64{landed, abandoned, open} {
		stored[n] = w.storedResult(t, n, 1, "test")
	}
	// Each write route is sent, as dana, a valid body or, when invalid is
	// set, one it refuses; the withdrawal has no body and names mel's
	// verdict on the change.
	routes := []struct {
		name string
		send func(number int64, invalid bool) answer
		// hasBody is false for a route whose request has no body.
		hasBody bool
	}{
		{"POST approvals", func(number int64, invalid bool) answer {
			body := map[string]any{"verdict": "approve"}
			if invalid {
				body["verdict"] = "maybe"
			}
			return w.postVerdict(t, number, w.danaKey, body)
		}, true},
		{"POST approvals with a question", func(number int64, invalid bool) answer {
			if invalid {
				return w.postVerdict(t, number, sec, asks("It may."))
			}
			return w.postVerdict(t, number, sec, asks("May it?"))
		}, true},
		{"PUT checks", func(number int64, invalid bool) answer {
			body := map[string]any{"status": "passed"}
			if invalid {
				body["status"] = "ok"
			}
			return w.putCheck(t, number, "test", w.danaKey, body)
		}, true},
		{"DELETE approvals", func(number int64, _ bool) answer {
			return w.withdraw(t, number, verdicts[number], w.danaKey)
		}, false},
	}
	cases := []struct {
		name string
		// archived is whether the workspace is archived first; the cases
		// that archive it come last.
		archived, invalid bool
		number            int64
		status            int
		errorType         string
	}{
		{"landed change", false, false, landed, http.StatusConflict, "change_closed"},
		{"abandoned change", false, false, abandoned, http.StatusConflict, "change_closed"},
		{"landed change with an invalid body", false, true, landed, http.StatusBadRequest, "invalid_request"},
		{"open change in an archived workspace", true, false, open, http.StatusConflict, "workspace_archived"},
		{"landed change in an archived workspace", true, false, landed, http.StatusConflict, "workspace_archived"},
	}
	seq := w.seq(t)
	for _, tc := range cases {
		if tc.archived {
			w.setStatus(t, "api", workspace.StatusArchived)
		}
		for _, route := range routes {
			if tc.invalid && !route.hasBody {
				continue
			}
			t.Run(route.name+", "+tc.name, func(t *testing.T) {
				if r := route.send(tc.number, tc.invalid); r.status != tc.status || r.errorType() != tc.errorType {
					t.Errorf("= %d %s, want %d %s", r.status, r.body, tc.status, tc.errorType)
				}
				if got := w.count(t, "change_approvals"); got != len(verdicts) {
					t.Errorf("%d verdicts stored, want mel's %d as before", got, len(verdicts))
				}
				for n, id := range verdicts {
					if ids := w.verdictIDs(t, n, 1, w.mel); !reflect.DeepEqual(ids, []string{id}) {
						t.Errorf("mel's verdicts on %d = %v, want [%s] as before", n, ids, id)
					}
				}
				for n, want := range stored {
					if got := w.storedResult(t, n, 1, "test"); !reflect.DeepEqual(got, want) || got["status"] != "pending" {
						t.Errorf("stored result of %d = %v, want it pending as before (%v)", n, got, want)
					}
				}
				if evs := w.verdictEvents(t, seq); len(evs) != 0 {
					t.Errorf("%d verdict events written, want none", len(evs))
				}
				if evs := w.eventsAfter(t, seq, eventCheck); len(evs) != 0 {
					t.Errorf("%d check events written, want none", len(evs))
				}
			})
		}
	}
}

// evidenceLists are the routes that list the evidence on a change: its
// verdicts and its check results.
var evidenceLists = []string{"approvals", "checks"}

// listPath is the path of the list route of the change number of api.
func listPath(number, route string) string {
	return "/api/v1/workspaces/api/changes/" + number + "/" + route
}

func TestEvidenceLists_RefuseABadVersionAnUnknownChangeAndACallerWithoutAccess(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if n := w.openPushed(t, "work").number; n != 1 {
		t.Fatalf("the change is number %d, want 1", n)
	}
	noRead := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:approve", "checks:write"}})
	for _, route := range evidenceLists {
		for _, tc := range []struct {
			name, number, query, credential string
			status                          int
			errorType                       string
		}{
			{"version 0", "1", "?version=0", w.melKey, http.StatusBadRequest, "invalid_request"},
			{"version not a number", "1", "?version=abc", w.melKey, http.StatusBadRequest, "invalid_request"},
			{"version the change does not have", "1", "?version=9", w.melKey, http.StatusNotFound, "not_found"},
			{"unknown change", "99", "", w.melKey, http.StatusNotFound, "change_not_found"},
			{"PAT without changes:read", "1", "", noRead, http.StatusForbidden, "insufficient_scope"},
			{"outsider", "1", "", w.ozKey, http.StatusNotFound, "not_found"},
		} {
			t.Run(route+", "+tc.name, func(t *testing.T) {
				if r := w.get(t, listPath(tc.number, route)+tc.query, tc.credential); r.status != tc.status || r.errorType() != tc.errorType {
					t.Errorf("= %d %s, want %d %s", r.status, r.body, tc.status, tc.errorType)
				}
			})
		}
	}
}

func TestEvidenceLists_ShowATokenBoundToAForkOnlyTheChangesFromTheFork(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	own := w.openPushed(t, "work").number
	fromFork := w.openTouching(t, "forked", "f.txt", func(in *change.OpenInput) { in.SourceWorkspace = "api--m1" })
	if own != 1 || fromFork != 2 {
		t.Fatalf("the changes are numbers %d and %d, want 1 and 2", own, fromFork)
	}
	w.give(t, fromFork, w.danaKey, approves)
	w.report(t, fromFork, "test", map[string]any{"status": "passed"})
	for _, route := range evidenceLists {
		t.Run(route, func(t *testing.T) {
			want := w.get(t, listPath("2", route), w.danaKey).json["items"]
			if items, _ := want.([]any); len(items) != 1 {
				t.Fatalf("dana's list of change 2 = %v, want one item", want)
			}
			if r := w.get(t, listPath("2", route), w.melM1); r.status != http.StatusOK || !reflect.DeepEqual(r.json["items"], want) {
				t.Errorf("change from the fork = %d %s, want 200 with %v", r.status, r.body, want)
			}
			hidden, unknown := w.get(t, listPath("1", route), w.melM1), w.get(t, listPath("99", route), w.melM1)
			if hidden.status != http.StatusNotFound || hidden.errorType() != "change_not_found" {
				t.Errorf("change from api = %d %s, want 404 change_not_found", hidden.status, hidden.body)
			}
			if string(hidden.body) != string(unknown.body) {
				t.Errorf("change from api answers %s, an unknown change %s; want the same body", hidden.body, unknown.body)
			}
		})
	}
}
