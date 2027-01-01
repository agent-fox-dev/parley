package obligation_test

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/parley/internal/identity"
)

func TestReport_StoresAnOpenObligation(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for _, tc := range []struct {
		key, credential, by string
		body                map[string]any
		from                any
		paths               []any
		due                 bool
	}{
		{"by-the-owner", w.danaKey, "dana", map[string]any{"instruction": "rename it"}, nil, []any{}, true},
		{"by-an-agent", w.rev, "rev", map[string]any{"instruction": "rename it", "from": 2, "paths": []string{"cmd/**", "a"}}, 2.0, []any{"cmd/**", "a"}, false},
	} {
		status, got := w.send(t, http.MethodPut, 1, "/"+tc.key, tc.credential, tc.body)
		by, _ := got["reported_by"].(map[string]any)
		if status != http.StatusCreated || by["username"] != tc.by || got["created_at"] == nil || got["created_at"] != got["updated_at"] {
			t.Errorf("report %s = %d %v, want 201 by %s", tc.key, status, got, tc.by)
		}
		for _, m := range []string{"reported_by", "created_at", "updated_at"} {
			delete(got, m)
		}
		want := map[string]any{"change": 1.0, "key": tc.key, "instruction": "rename it", "from": tc.from, "paths": tc.paths,
			"state": "open", "due": tc.due, "answer": nil, "decision": nil}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("report %s answers %v, want %v", tc.key, got, want)
		}
	}
}

func TestReport_AgainByItsReporter(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	first := map[string]any{"instruction": "rename it", "from": 2, "paths": []string{"a"}}
	for i, state := range []string{"open", "answered", "confirmed", "dismissed"} {
		for _, tc := range []struct {
			name   string
			edit   map[string]any
			opened bool
		}{
			{"same", nil, false},
			{"not reopened", map[string]any{"reopen": false}, false},
			{"reopened", map[string]any{"reopen": true}, true},
			{"other instruction", map[string]any{"instruction": "rename that"}, true},
			{"other paths", map[string]any{"paths": []string{"a", "b"}}, true},
			{"no source", map[string]any{"from": nil}, true},
		} {
			key := fmt.Sprint(strings.ReplaceAll(tc.name, " ", "-"), i)
			w.report(t, 1, key, w.rev, maps.Clone(first))
			w.inState(t, key, state)
			before, seq := w.obligation(t, 1, key), w.lastEvent(t)
			body := maps.Clone(first)
			maps.Copy(body, tc.edit)
			status, got := w.send(t, http.MethodPut, 1, "/"+key, w.rev, body)
			if status != http.StatusOK {
				t.Fatalf("%s, %s = %d %v, want 200", state, tc.name, status, got)
			}
			if !tc.opened {
				if !reflect.DeepEqual(got, before) || w.lastEvent(t) != seq {
					t.Errorf("%s, %s answers %v, want %v and no event", state, tc.name, got, before)
				}
				continue
			}
			if got["state"] != "open" || got["answer"] != nil || got["decision"] != nil || got["created_at"] != before["created_at"] || got["updated_at"] == before["updated_at"] {
				t.Errorf("%s, %s answers %v, want it open again without answer and decision, updated", state, tc.name, got)
			}
		}
	}
}

func TestReport_LeavesTheKeyOfAnotherReporter(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.report(t, 1, "k", w.rev, map[string]any{})
	before := w.obligation(t, 1, "k")
	for name, credential := range map[string]string{"another agent": w.sec, "the owner": w.danaKey} {
		status, answer := w.send(t, http.MethodPut, 1, "/k", credential, map[string]any{"instruction": "other"})
		wantRefusal(t, "a report of rev's key by "+name, status, answer, "409 obligation_exists")
	}
	if got := w.obligation(t, 1, "k"); !reflect.DeepEqual(got, before) {
		t.Errorf("the obligation is %v, want %v", got, before)
	}
}

func TestReport_LimitsWhatAChangeTakes(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for i := range 49 {
		w.report(t, 1, fmt.Sprint("k", i), w.rev, map[string]any{})
	}
	var wg sync.WaitGroup
	got := make([]int, 2)
	for i := range got {
		wg.Go(func() {
			got[i], _ = w.Call(t, http.MethodPut, fmt.Sprint("/api/v1/workspaces/api/changes/1/obligations/last", i), w.rev, map[string]any{"instruction": "x"})
		})
	}
	wg.Wait()
	if got[0]+got[1] != http.StatusCreated+http.StatusConflict || len(w.list(t, 1, "?limit=100")) != 50 {
		t.Errorf("two reports at once at 49 = %v, want one stored", got)
	}
	status, answer := w.send(t, http.MethodPut, 1, "/more", w.danaKey, map[string]any{"instruction": "x"})
	wantRefusal(t, "a report past the limit", status, answer, "409 too_many_obligations")
	if got := w.report(t, 1, "k0", w.rev, map[string]any{"instruction": "other"}); got["instruction"] != "other" {
		t.Errorf("a report of a known key at the limit answers %v, want it stored", got)
	}
}

func TestReport_RefusesWhatIsNotValid(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.abandoned(t, 2)
	long, globs := strings.Repeat("é", 2000), make([]string, 50)
	for i := range globs {
		globs[i] = "a"
	}
	w.report(t, 1, "at-the-limits", w.rev, map[string]any{"instruction": long, "paths": globs})
	for _, tc := range []struct {
		key, member string
		body        any
	}{
		{"No", "key", map[string]any{"instruction": "x"}},
		{"parley.x", "key", map[string]any{"instruction": "x"}},
		{"k", "instruction", map[string]any{}},
		{"k", "instruction", map[string]any{"instruction": ""}},
		{"k", "instruction", map[string]any{"instruction": long + "x"}},
		{"k", "instruction", map[string]any{"instruction": 7}},
		{"k", "paths", map[string]any{"instruction": "x", "paths": append(globs, "a")}},
		{"k", "paths", map[string]any{"instruction": "x", "paths": nil}},
		{"k", "paths[1]", map[string]any{"instruction": "x", "paths": []string{"a", "/b"}}},
		{"k", "from", map[string]any{"instruction": "x", "from": 1}},
		{"k", "from", map[string]any{"instruction": "x", "from": 99}},
		{"k", "from", map[string]any{"instruction": "x", "from": 2}},
		{"k", "from", map[string]any{"instruction": "x", "from": -1}},
		{"k", "from", map[string]any{"instruction": "x", "from": "3"}},
		{"k", "reopen", map[string]any{"instruction": "x", "reopen": "yes"}},
		{"k", "form", map[string]any{"instruction": "x", "form": 3}},
	} {
		status, answer := w.send(t, http.MethodPut, 1, "/"+tc.key, w.rev, tc.body)
		what := fmt.Sprintf("report %s with a wrong %s", tc.key, tc.member)
		wantRefusal(t, what, status, answer, "400 invalid_request")
		if message := fmt.Sprint(answer["error"]); !strings.Contains(message, tc.member) {
			t.Errorf("%s says %s, want the member named", what, message)
		}
	}
	if got := w.list(t, 1, ""); len(got) != 1 {
		t.Errorf("the refused reports left %v, want the one before them", got)
	}
}

func TestReport_IsForTheOwnerAndTheAssignedAgents(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	stranger := w.CreateAgent(t, w.dana, "stranger")
	elsewhere := w.IssueKey(t, w.CreateUser(t, "oz"))
	for _, tc := range []struct{ name, credential, want string }{
		{"a member", w.melKey, "403 forbidden"},
		{"the admin token", w.Token, "403 forbidden"},
		{"an agent of the owner that is not assigned", w.IssuePAT(t, identity.PATSpec{UserID: stranger, Permissions: []string{"changes:read", "changes:approve"}}), "404 not_found"},
		{"a token without the scope", w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:read"}}), "403 insufficient_scope"},
		{"a caller who cannot read the workspace", elsewhere, "404 not_found"},
	} {
		status, answer := w.send(t, http.MethodPut, 1, "/k", tc.credential, map[string]any{"instruction": "x"})
		wantRefusal(t, "a report by "+tc.name, status, answer, tc.want)
	}
	if got := w.list(t, 1, ""); len(got) != 0 {
		t.Errorf("the refused reports left %v, want none", got)
	}
}

func TestReport_NeedsAChangeThatTakesIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.landed(t, 1)
	w.abandoned(t, 2)
	report := func(number int64, want string) {
		t.Helper()
		status, answer := w.send(t, http.MethodPut, number, "/k", w.rev, map[string]any{"instruction": "x"})
		wantRefusal(t, fmt.Sprint("a report on change ", number), status, answer, want)
	}
	report(1, "409 change_closed")
	report(2, "409 change_closed")
	report(99, "404 change_not_found")
	if _, err := w.Store.Main().Exec(`UPDATE workspaces SET status = 'archived' WHERE slug = 'api'`); err != nil {
		t.Fatal(err)
	}
	report(3, "409 workspace_archived")
}

func TestReport_IsDueOnceItsSourceLanded(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	due := func(when string, answer map[string]any, want bool) {
		t.Helper()
		if answer["due"] != want {
			t.Errorf("an obligation %s is %v, want due %v", when, answer, want)
		}
	}
	due("without a source", w.report(t, 1, "none", w.rev, map[string]any{}), true)
	due("from an open change", w.report(t, 1, "before", w.rev, map[string]any{"from": 2}), false)
	w.landed(t, 2)
	due("whose source landed since", w.obligation(t, 1, "before"), true)
	due("reported after its source landed", w.report(t, 1, "after", w.rev, map[string]any{"from": 2}), true)
}

func TestList_ShowsTheObligationsByKey(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for _, key := range []string{"e", "c", "a", "d", "b"} {
		from := map[string]any{}
		if key > "c" {
			from["from"] = 2
		}
		w.report(t, 1, key, w.rev, from)
	}
	if _, err := w.Store.Main().Exec(`UPDATE change_obligations SET state = CASE key WHEN 'a' THEN 'answered' ELSE 'dismissed' END WHERE key IN ('a', 'e')`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, want string }{
		{"?limit=10", "a b c d e"},
		{"?state=open", "b c d"},
		{"?state=answered&state=dismissed", "a e"},
		{"?state=confirmed", ""},
		{"?due=true", "a b c"},
		{"?due=false&state=open", "d"},
	} {
		if got := keysOf(w.list(t, 1, tc.query)); got != tc.want {
			t.Errorf("the list with %s is %q, want %q", tc.query, got, tc.want)
		}
	}
	var pages []string
	for cursor := ""; ; {
		_, answer := w.send(t, http.MethodGet, 1, "?limit=2"+cursor, w.melKey, nil)
		var page []map[string]any
		for _, item := range answer["items"].([]any) {
			page = append(page, item.(map[string]any))
		}
		pages = append(pages, keysOf(page))
		next, ok := answer["next_cursor"].(string)
		if !ok || next == "" {
			break
		}
		cursor = "&cursor=" + next
	}
	if want := []string{"a b", "c d", "e"}; !reflect.DeepEqual(pages, want) {
		t.Errorf("the pages of two are %q, want %q", pages, want)
	}
	for _, query := range []string{"?state=closed", "?due=maybe"} {
		status, answer := w.send(t, http.MethodGet, 1, query, w.danaKey, nil)
		wantRefusal(t, "the list with "+query, status, answer, "400 invalid_request")
	}
}

// keysOf are the keys of the obligations, with spaces between them.
func keysOf(items []map[string]any) string {
	var keys []string
	for _, o := range items {
		keys = append(keys, o["key"].(string))
	}
	return strings.Join(keys, " ")
}
