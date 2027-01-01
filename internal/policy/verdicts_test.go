package policy_test

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
)

// verdictsPath is the route of what the agents said in api.
const verdictsPath = "/api/v1/workspaces/api/verdicts"

// pagesOf are the items of every page of the list path with query, read
// with credential, and the size of each page.
func (w *world) pagesOf(t *testing.T, path, credential, query string) (items []map[string]any, sizes []int) {
	t.Helper()
	for cursor := ""; len(sizes) < 20; {
		r := w.get(t, path+"?"+query+cursor, credential)
		list, ok := r.json["items"].([]any)
		if r.status != http.StatusOK || !ok {
			t.Fatalf("GET %s?%s = %d %s, want a list", path, query, r.status, r.body)
		}
		for _, item := range list {
			items = append(items, item.(map[string]any))
		}
		sizes = append(sizes, len(list))
		next, more := r.json["next_cursor"].(string)
		if !more {
			break
		}
		cursor = "&cursor=" + url.QueryEscape(next)
	}
	return items, sizes
}

// statsPath is the route of the counts of what the agents said in api.
const statsPath = "/api/v1/workspaces/api/review-stats"

// verdictOn is the one entry of the list of verdicts on the change number.
func (w *world) verdictOn(t *testing.T, when string, number int64) map[string]any {
	t.Helper()
	items, _ := w.pagesOf(t, verdictsPath, w.danaKey, "")
	items = slices.DeleteFunc(items, func(v map[string]any) bool { return v["change"] != float64(number) })
	if len(items) != 1 {
		t.Fatalf("%s, the list has the verdicts %v on change %d, want one", when, items, number)
	}
	return items[0]
}

// mustLand lands the change number of api as dana, who owns it, with body.
func (w *world) mustLand(t *testing.T, number int64, body any) {
	t.Helper()
	w.checked(t, "api", number)
	if status, a := w.land(t, "api", number, w.danaKey, body); status != http.StatusOK || a["status"] != "landed" {
		t.Fatalf("land %s = %d %v, want it landed", change.Ref("api", number), status, a)
	}
}

// reverts opens the revert of the change number of api and returns its
// number.
func (w *world) reverts(t *testing.T, number int64) int64 {
	t.Helper()
	r := w.send(t, http.MethodPost, changePath("api", number)+"/revert", w.danaKey, map[string]any{}, nil)
	n, ok := r.json["number"].(float64)
	if r.status != http.StatusCreated || !ok {
		t.Fatalf("revert %s = %d %s, want the new change", change.Ref("api", number), r.status, r.body)
	}
	return int64(n)
}

func TestVerdicts_TellWhatBecameOfThem(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, deployNeedsSec)
	_, other := w.agent(t, w.dana, "other")
	dana := map[string]any{"actor_type": "api_key", "actor_id": w.dana, "username": "dana"}
	override := map[string]any{"override": map[string]any{"reason": "the key is a test key"}}
	byPolicy := map[string]any{"kind": "policy", "by": nil, "reason": nil}
	byDana := map[string]any{"kind": "rejection", "by": dana, "reason": "no tests"}
	rejectsIt := map[string]any{"verdict": "reject", "comment": "no tests"}

	// on is the change of a row: its number, its branch and the file that
	// its branch adds.
	type on struct {
		number       int64
		branch, path string
	}
	moved := func(o on) { // a version with the same content
		w.record(t, o.branch, w.rebased(t, o.branch, map[string]string{o.path: o.branch + "\n"}), change.KindRebase, w.danaCaller())
	}
	edited := func(o on) { w.edited(t, o.branch, o.path) }
	lands := func(o on) { w.mustLand(t, o.number, nil) }
	forced := func(o on) { w.mustLand(t, o.number, override) } // past what holds it back
	abandoned := func(o on) {
		w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
			return w.changes.Abandon(ctx, tx, "api", o.number, "", w.danaCaller())
		})
	}
	gives := func(credential string, body map[string]any) func(on) {
		return func(o on) { w.give(t, o.number, credential, body) }
	}
	yes := func(o on) { // dana's approval answers the question on the current version
		version := w.readChange(t, "api", o.number).Version
		for _, v := range w.verdicts(t, o.number, version) {
			if v["question"] != nil {
				w.give(t, o.number, w.danaKey, answering(approves, v["id"].(string)))
				return
			}
		}
		t.Errorf("%s has no question to answer", change.Ref("api", o.number))
	}
	reverted := func(land bool) func(on) {
		return func(o on) {
			if n := w.reverts(t, o.number); land {
				w.mustLand(t, n, nil)
			}
		}
	}

	rows := []struct {
		name string
		body map[string]any
		then []func(on)
		want string
		by   any
		// path is the file the change adds, one no rule selects for "".
		path string
	}{
		{"approved, landed and its revert landed", approves, []func(on){lands, reverted(true)}, "reverted", nil, ""},
		{"approved, landed and its revert open", approves, []func(on){lands, reverted(false)}, "upheld", nil, ""},
		{"approved and rejected by a person", approves, []func(on){gives(w.danaKey, rejectsIt)}, "overruled", byDana, ""},
		{"approved, moved and rejected by a person then", approves, []func(on){moved, gives(w.danaKey, rejectsIt)}, "overruled", byDana, ""},
		{"approved and rejected by another agent", approves, []func(on){gives(other, rejectsIt)}, "open", nil, ""},
		{"approved, rejected by a person and landed", approves, []func(on){gives(w.danaKey, rejectsIt), forced}, "overruled", byDana, ""},
		{"approved, rejected by a person, landed and its revert landed", approves, []func(on){gives(w.danaKey, rejectsIt), forced, reverted(true)}, "reverted", nil, ""},
		{"approved, rejected by a person who approves it after a move", approves, []func(on){gives(w.danaKey, rejectsIt), moved, gives(w.danaKey, approves), lands},
			"upheld", nil, ""},
		{"approved and landed after a move", approves, []func(on){moved, lands}, "upheld", nil, ""},
		{"approved, edited and landed", approves, []func(on){edited, lands}, "superseded", nil, ""},
		{"approved and abandoned", approves, []func(on){abandoned}, "superseded", nil, ""},
		{"approved and moved", approves, []func(on){moved}, "open", nil, ""},
		{"rejected and landed with an override", rejectsIt, []func(on){forced}, "overruled",
			map[string]any{"kind": "override", "by": dana, "reason": "the key is a test key"}, "deploy/key"},
		{"rejected by an agent no rule names and landed", rejectsIt, []func(on){lands}, "overruled", byPolicy, ""},
		{"rejected and edited", rejectsIt, []func(on){edited}, "upheld", nil, ""},
		{"rejected and abandoned", rejectsIt, []func(on){abandoned}, "upheld", nil, ""},
		{"rejected", rejectsIt, nil, "open", nil, ""},
		{"asked and answered by an approval", asks("May it?"), []func(on){yes}, "answered", nil, ""},
		{"asked, moved and answered then", asks("May it?"), []func(on){moved, yes}, "answered", nil, ""},
		{"asked and approved without an answer", asks("May it?"), []func(on){gives(w.danaKey, approves)}, "open", nil, ""},
		{"asked and rejected by a person", asks("May it?"), []func(on){gives(w.danaKey, rejectsIt)}, "upheld", nil, ""},
		{"asked, answered and landed", asks("May it?"), []func(on){yes, lands}, "answered", nil, ""},
		{"asked, rejected by a person and landed", asks("May it?"), []func(on){gives(w.danaKey, rejectsIt), forced}, "upheld", nil, ""},
		{"asked and landed without an answer", asks("May it?"), []func(on){lands}, "overruled", byPolicy, ""},
		{"asked and edited without an answer", asks("May it?"), []func(on){edited}, "superseded", nil, ""},
		{"asked", asks("May it?"), nil, "open", nil, ""},
	}
	numbers := make([]int64, len(rows))
	for i, tc := range rows {
		o := on{branch: fmt.Sprint("row-", i), path: tc.path}
		if o.path == "" {
			o.path = o.branch + ".txt"
		}
		o.number = w.openTouching(t, o.branch, o.path)
		numbers[i] = o.number
		w.give(t, o.number, sec, tc.body)
		for _, step := range tc.then {
			step(o)
		}
	}
	items, _ := w.pagesOf(t, verdictsPath, w.danaKey, "agent=sec")
	for i, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			at := slices.IndexFunc(items, func(v map[string]any) bool { return v["change"] == float64(numbers[i]) })
			if at < 0 {
				t.Fatalf("the list has no verdict on change %d", numbers[i])
			}
			if v := items[at]; v["outcome"] != tc.want || !reflect.DeepEqual(v["overruled_by"], tc.by) {
				t.Errorf("the verdict is %v, overruled by %v, want %s by %v", v["outcome"], v["overruled_by"], tc.want, tc.by)
			}
		})
	}
	if len(items) != len(rows) {
		t.Errorf("the list has %d verdicts of sec, want the %d it gave and no copy", len(items), len(rows))
	}
}

func TestVerdicts_AreToldByTheVersionOfTheirOwnChangeThatAStackLanded(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	one := w.openTouching(t, "one", "a")
	w.edited(t, "one", "a")
	commit(t, w.api, "two", w.readChange(t, "api", one).HeadSHA, map[string]string{"b": "two\n"})
	two := w.open(t, "api", "two", func(in *change.OpenInput) { in.DependsOn = &one }).Number
	w.give(t, one, sec, approves)
	w.give(t, two, sec, map[string]any{"verdict": "reject", "comment": "no tests"})
	w.checked(t, "api", one)
	w.mustLand(t, two, map[string]any{"stack": true})
	if v := w.verdictOn(t, "once the stack landed", one); v["version"] != 2.0 || v["outcome"] != "upheld" {
		t.Errorf("the approval below is %v, want the one of version 2 upheld", v)
	}
	if v := w.verdictOn(t, "once the stack landed", two); v["version"] != 1.0 || v["outcome"] != "overruled" {
		t.Errorf("the rejection on top is %v, want the one of version 1 overruled", v)
	}
}

func TestVerdicts_FollowTheChangeWithoutAWrite(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	n := w.openTouching(t, "work", "a.txt")
	w.give(t, n, sec, approves)
	want := func(when, outcome string) {
		t.Helper()
		if v := w.verdictOn(t, when, n); v["outcome"] != outcome {
			t.Errorf("%s, the outcome is %v, want %s", when, v["outcome"], outcome)
		}
	}
	want("while the change is open", "open")
	w.mustLand(t, n, nil)
	want("once it landed", "upheld")
	revert := w.reverts(t, n)
	want("while its revert is open", "upheld")
	w.mustLand(t, revert, nil)
	want("once its revert landed", "reverted")
}

// reviewedWorld is a world in which, a minute apart, sec approves change 1
// under one configuration, and again under another once it moved, as dana
// does; other rejects it; and sec asks about change 2 without saying what it
// is. It returns a token of sec too.
func reviewedWorld(t *testing.T) (w *world, sec string) {
	t.Helper()
	clock := hubtest.NewClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	w = newWorld(t, func(d *policy.Deps) { d.Now = clock.Now })
	_, sec = w.agent(t, w.dana, "sec")
	_, other := w.agent(t, w.dana, "other")
	one, two := w.openTouching(t, "one", "one.txt"), w.openTouching(t, "two", "two.txt")
	w.give(t, one, sec, saying(map[string]any{"config": "4f1c", "model": "m-1"}))
	clock.Advance(time.Minute)
	w.record(t, "one", w.rebased(t, "one", map[string]string{"one.txt": "one\n"}), change.KindRebase, w.danaCaller())
	w.give(t, one, w.danaKey, approves)
	w.give(t, one, sec, saying(map[string]any{"config": "9ab2", "url": "https://ci.example/9"}))
	clock.Advance(time.Minute)
	w.give(t, one, other, map[string]any{"verdict": "reject", "comment": "no tests", "reviewer": map[string]any{"config": "4f1c", "model": "m-2"}})
	clock.Advance(time.Minute)
	w.give(t, two, sec, map[string]any{"verdict": "needs_person", "question": "May it?", "comment": "see two.txt"})
	return w, sec
}

// short is a verdict of the list as "change.version agent verdict outcome".
func short(v map[string]any) string {
	return fmt.Sprintf("%v.%v %v %v %v", v["change"], v["version"], v["agent"], v["verdict"], v["outcome"])
}

func shorts(items []map[string]any) []string {
	out := []string{}
	for _, v := range items {
		out = append(out, short(v))
	}
	return out
}

func TestListVerdicts_ListsWhatTheAgentsSaidNewestFirst(t *testing.T) {
	t.Parallel()
	w, _ := reviewedWorld(t)
	items, sizes := w.pagesOf(t, verdictsPath, w.melKey, "limit=2")
	if got, want := shorts(items), []string{
		"2.1 sec needs_person open", "1.2 other reject open", "1.2 sec approve open", "1.1 sec approve open",
	}; !slices.Equal(got, want) || !slices.Equal(sizes, []int{2, 2}) {
		t.Fatalf("the pages hold %q in sizes %v, want %q in 2 and 2", got, sizes, want)
	}
	for i, want := range []map[string]any{
		{"id": w.verdicts(t, 2, 1)[0]["id"], "change": 2.0, "ref": "api#2", "version": 1.0, "agent": "sec", "verdict": "needs_person",
			"question": "May it?", "comment": "see two.txt", "reviewer": nil, "outcome": "open", "overruled_by": nil, "created_at": "2026-12-01T12:03:00Z"},
		{"id": items[1]["id"], "change": 1.0, "ref": "api#1", "version": 2.0, "agent": "other", "verdict": "reject",
			"question": nil, "comment": "no tests", "reviewer": map[string]any{"config": "4f1c", "model": "m-2", "url": nil},
			"outcome": "open", "overruled_by": nil, "created_at": "2026-12-01T12:02:00Z"},
	} {
		if !reflect.DeepEqual(items[i], want) {
			t.Errorf("entry %d is %v, want %v", i, items[i], want)
		}
	}
	for _, slug := range []string{"web", "api--f1"} {
		if items, _ := w.pagesOf(t, "/api/v1/workspaces/"+slug+"/verdicts", w.danaKey, ""); len(items) != 0 {
			t.Errorf("the verdicts of %s are %v, want none", slug, items)
		}
	}
}

func TestListVerdicts_KeepsWhatMatchesEveryFilter(t *testing.T) {
	t.Parallel()
	w, _ := reviewedWorld(t)
	w.edited(t, "two", "two.txt")
	asked, rejected, again, first := "2.1 sec needs_person superseded", "1.2 other reject open", "1.2 sec approve open", "1.1 sec approve open"
	for query, want := range map[string][]string{
		"agent=sec":                         {asked, again, first},
		"agent=nobody":                      {},
		"verdict=reject":                    {rejected},
		"verdict=reject&verdict=approve":    {rejected, again, first},
		"outcome=superseded":                {asked},
		"outcome=open&outcome=upheld":       {rejected, again, first},
		"config=4f1c":                       {rejected, first},
		"config=4f1":                        {},
		"model=m-1":                         {first},
		"since=2026-12-01T12:02:00Z":        {asked, rejected},
		"since=2026-12-01T13:03:00%2B01:00": {asked},
		"agent=sec&config=4f1c":             {first},
		"agent=sec&outcome=open&since=2026-12-01T12:01:00Z": {again},
	} {
		t.Run(query, func(t *testing.T) {
			items, _ := w.pagesOf(t, verdictsPath, w.danaKey, "limit=1&"+query)
			if got := shorts(items); !slices.Equal(got, want) {
				t.Errorf("= %q, want %q", got, want)
			}
		})
	}
	for _, query := range []string{"verdict=approved", "verdict=approve&verdict=", "outcome=landed", "outcome=", "since=yesterday", "since=2026-12-01"} {
		t.Run("refuses "+query, func(t *testing.T) {
			if r := w.get(t, verdictsPath+"?"+query, w.danaKey); r.status != http.StatusBadRequest || r.errorType() != "invalid_request" {
				t.Errorf("= %d %s, want 400 invalid_request", r.status, r.body)
			}
		})
	}
}

func TestListVerdicts_FillsAPageWithAnOutcomeThatIsRare(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	landed, open := w.openTouching(t, "landed", "a.txt"), w.openTouching(t, "open", "b.txt")
	w.give(t, landed, sec, approves)
	w.mustLand(t, landed, nil)
	// More verdicts than one read takes, all of them newer.
	w.inTx(t, func(ctx context.Context, tx *sql.Tx) error {
		for i := range 450 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO change_approvals (id, workspace_slug, number, version, user_id, username,
credential_type, credential_id, verdict, comment, created_at, user_kind) VALUES (?, 'api', ?, 1, ?, 'many', 'pat', 't', 'approve', '', ?, 'agent')`,
				fmt.Sprintf("many-%03d", i), open, fmt.Sprint("u-", i), time.Now().Add(time.Hour).UnixNano()); err != nil {
				return err
			}
		}
		return nil
	})
	items, sizes := w.pagesOf(t, verdictsPath, w.danaKey, "outcome=upheld&limit=1")
	if len(items) != 1 || items[0]["change"] != float64(landed) || len(sizes) != 1 {
		t.Errorf("the upheld verdicts are %v in pages of %v, want the one on change %d in one page", items, sizes, landed)
	}
	if items, _ := w.pagesOf(t, verdictsPath, w.danaKey, "outcome=open&limit=200"); len(items) != 450 {
		t.Errorf("%d open verdicts are listed, want 450", len(items))
	}
}

func TestVerdictReads_AnswerWhoReadsTheWorkspace(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	noScope := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:approve"}})
	_, unassigned := w.unassignedAgent(t, w.dana, "rev")
	missing := "/api/v1/workspaces/nosuch"
	for _, route := range []string{"/verdicts", "/review-stats"} {
		for _, tc := range []struct {
			name, path, credential string
			status                 int
			errorType              string
		}{
			{"a member", "/api/v1/workspaces/api", w.melKey, http.StatusOK, ""},
			{"the admin token", "/api/v1/workspaces/api", w.Token, http.StatusOK, ""},
			{"a fork's token on the fork", "/api/v1/workspaces/api--f1", w.danaF1, http.StatusOK, ""},
			{"a fork's token on the parent", "/api/v1/workspaces/api", w.danaF1, http.StatusForbidden, "token_bound"},
			{"a token without changes:read", "/api/v1/workspaces/api", noScope, http.StatusForbidden, "insufficient_scope"},
			{"who cannot read it", "/api/v1/workspaces/api", w.ozKey, http.StatusNotFound, "not_found"},
			{"an agent that is not assigned", "/api/v1/workspaces/api", unassigned, http.StatusNotFound, "not_found"},
			{"a workspace that is not there", missing, w.danaKey, http.StatusNotFound, "not_found"},
		} {
			t.Run(route+" for "+tc.name, func(t *testing.T) {
				r := w.get(t, tc.path+route, tc.credential)
				if r.status != tc.status || tc.errorType != "" && r.errorType() != tc.errorType {
					t.Errorf("= %d %s, want %d %s", r.status, r.body, tc.status, tc.errorType)
				}
			})
		}
	}
}

func TestVerdictReads_KeepTheVerdictsOfAnAgentThatIsGone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	n := w.openTouching(t, "work", "a.txt")
	w.give(t, n, sec, approves)
	for _, gone := range []struct{ when, path string }{
		{"unassigned", agentsPath("api", "sec")},
		{"deleted", "/api/v1/user/agents/sec"},
	} {
		w.remove(t, gone.path, w.danaKey)
		if v := w.verdictOn(t, "with the agent "+gone.when, n); short(v) != strconv.FormatInt(n, 10)+".1 sec approve open" {
			t.Errorf("with the agent %s, the verdict is %v, want it as sec gave it", gone.when, v)
		}
		if stats, _ := w.pagesOf(t, statsPath, w.danaKey, ""); len(stats) != 1 || stats[0]["agent"] != "sec" {
			t.Errorf("with the agent %s, the counts are %v, want those of sec", gone.when, stats)
		}
	}
	w.give(t, n, w.danaKey, rejects)
	if v := w.verdictOn(t, "rejected by dana", n); v["outcome"] != "overruled" {
		t.Errorf("with the agent gone and dana's rejection, the outcome is %v, want overruled", v["outcome"])
	}
}

func TestReviewStats_CountPerAgentConfigurationAndModel(t *testing.T) {
	t.Parallel()
	w, sec := reviewedWorld(t)
	w.mustLand(t, 1, nil)
	// counts is names with their counts, 0 for those not given.
	counts := func(names []string, given map[string]any) map[string]any {
		out := map[string]any{}
		for _, name := range names {
			out[name] = 0.0
		}
		maps.Copy(out, given)
		return out
	}
	verdicts, outcomes := []string{"approve", "reject", "needs_person"}, []string{"upheld", "overruled", "reverted", "answered", "superseded", "open"}
	entry := func(agent string, config, model any, verdict, outcome, at string) map[string]any {
		return map[string]any{"agent": agent, "config": config, "model": model, "first_at": at, "last_at": at,
			"verdicts": counts(verdicts, map[string]any{verdict: 1.0}), "outcomes": counts(outcomes, map[string]any{outcome: 1.0})}
	}
	want := []map[string]any{
		entry("other", "4f1c", "m-2", "reject", "overruled", "2026-12-01T12:02:00Z"),
		entry("sec", nil, nil, "needs_person", "open", "2026-12-01T12:03:00Z"),
		entry("sec", "9ab2", nil, "approve", "upheld", "2026-12-01T12:01:00Z"),
		entry("sec", "4f1c", "m-1", "approve", "upheld", "2026-12-01T12:00:00Z"),
	}
	got, sizes := w.pagesOf(t, statsPath, w.melKey, "limit=2")
	if !reflect.DeepEqual(got, want) || !slices.Equal(sizes, []int{2, 2}) {
		t.Errorf("the pages hold %v in sizes %v, want %v in 2 and 2", got, sizes, want)
	}

	// More of one reviewer are one entry, from its first to its last.
	three := w.openTouching(t, "three", "three.txt")
	w.give(t, three, sec, map[string]any{"verdict": "reject", "reviewer": map[string]any{"config": "4f1c", "model": "m-1"}})
	got, _ = w.pagesOf(t, statsPath, w.danaKey, "agent=sec")
	both := map[string]any{"agent": "sec", "config": "4f1c", "model": "m-1", "first_at": "2026-12-01T12:00:00Z", "last_at": "2026-12-01T12:03:00Z",
		"verdicts": counts(verdicts, map[string]any{"approve": 1.0, "reject": 1.0}), "outcomes": counts(outcomes, map[string]any{"upheld": 1.0, "open": 1.0})}
	if len(got) != 3 || !slices.ContainsFunc(got, func(s map[string]any) bool { return reflect.DeepEqual(s, both) }) {
		t.Errorf("after one more verdict of sec the counts are %v, want three entries with %v", got, both)
	}
	if r := w.get(t, statsPath+"?since=yesterday", w.danaKey); r.status != http.StatusBadRequest || r.errorType() != "invalid_request" {
		t.Errorf("since=yesterday = %d %s, want 400 invalid_request", r.status, r.body)
	}
}

func TestReviewStats_CountWhatTheListAnswers(t *testing.T) {
	t.Parallel()
	w, _ := reviewedWorld(t)
	w.mustLand(t, 1, nil)
	for query, number := range map[string]int{"": 4, "agent=sec": 3, "since=2026-12-01T12:01:00Z": 3, "agent=sec&since=2026-12-01T12:01:00Z": 2} {
		listed, _ := w.pagesOf(t, verdictsPath, w.danaKey, query)
		stats, _ := w.pagesOf(t, statsPath, w.danaKey, query)
		sums := map[string]int{}
		for _, s := range stats {
			for _, member := range []string{"verdicts", "outcomes"} {
				for _, n := range s[member].(map[string]any) {
					sums[member] += int(n.(float64))
				}
			}
		}
		if len(listed) != number || sums["verdicts"] != number || sums["outcomes"] != number {
			t.Errorf("with %q, %d verdicts are listed and %v counted, want %d", query, len(listed), sums, number)
		}
	}
}
