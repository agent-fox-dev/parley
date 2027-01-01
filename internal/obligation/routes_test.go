package obligation_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/obligation"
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

func TestAnswer_RecordsWhatWasDone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.report(t, 1, "due", w.rev, map[string]any{})
	w.report(t, 1, "not-due", w.rev, map[string]any{"from": 2})
	author := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:write"}})
	for _, tc := range []struct {
		key, comment string
		version      int64
	}{{"due", "renamed", 1}, {"not-due", "will do", 1}, {"due", "renamed it all", 2}} {
		if tc.version > w.version(t) {
			w.pushed(t, "one", change.Credential{Type: change.CredentialPAT, ID: "another"})
		}
		status, got := w.send(t, http.MethodPost, 1, "/"+tc.key+"/answer", author, map[string]any{"comment": tc.comment})
		if status != http.StatusOK || got["state"] != "answered" || got["decision"] != nil {
			t.Fatalf("answer %s = %d %v, want 200 and answered", tc.key, status, got)
		}
		a := got["answer"].(map[string]any)
		if a["comment"] != tc.comment || a["version"] != float64(tc.version) || a["by"].(map[string]any)["username"] != "dana" || a["at"] != got["updated_at"] {
			t.Errorf("the answer of %s is %v, want %q on version %d by dana", tc.key, a, tc.comment, tc.version)
		}
	}
}

func TestDecide_IsForTheReporterAndTheOwner(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	wrote, wroteID := w.IssuePATID(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:read", "changes:approve"}})
	w.pushed(t, "two", change.Credential{Type: change.CredentialPAT, ID: wroteID})
	w.pushed(t, "two", change.Credential{Type: change.CredentialPAT, ID: "another"})
	w.report(t, 2, "k", w.rev, map[string]any{})
	w.answered(t, 2, "k")
	before := w.obligation(t, 2, "k")
	for _, action := range []string{"confirm", "dismiss"} {
		for name, credential := range map[string]string{
			"another assigned agent": w.sec, "a member": w.melKey, "the admin token": w.Token,
			"the owner's token that pushed an earlier version": wrote,
		} {
			status, answer := w.send(t, http.MethodPost, 2, "/k/"+action, credential, map[string]any{"reason": "no"})
			if action == "confirm" {
				status, answer = w.send(t, http.MethodPost, 2, "/k/confirm", credential, nil)
			}
			wantRefusal(t, action+" by "+name, status, answer, "403 forbidden")
		}
	}
	if got := w.obligation(t, 2, "k"); !reflect.DeepEqual(got, before) {
		t.Errorf("the refused decisions left %v, want %v", got, before)
	}

	for i, tc := range []struct{ action, credential, by string }{
		{"confirm", w.rev, "rev"}, {"confirm", w.danaKey, "dana"}, {"dismiss", w.rev, "rev"}, {"dismiss", w.danaKey, "dana"},
	} {
		key := fmt.Sprint("decided", i)
		w.report(t, 2, key, w.rev, map[string]any{})
		w.answered(t, 2, key)
		var body, reason any
		state := "confirmed"
		if tc.action == "dismiss" {
			body, reason, state = map[string]any{"reason": "it does not apply"}, "it does not apply", "dismissed"
		}
		status, got := w.send(t, http.MethodPost, 2, "/"+key+"/"+tc.action, tc.credential, body)
		d, _ := got["decision"].(map[string]any)
		if status != http.StatusOK || got["state"] != state || got["answer"] == nil || d["reason"] != reason || d["at"] != got["updated_at"] {
			t.Fatalf("%s by %s = %d %v, want it %s with the reason %v", tc.action, tc.by, status, got, state, reason)
		}
		if by := d["by"].(map[string]any)["username"]; by != tc.by {
			t.Errorf("the decision is by %v, want %s", by, tc.by)
		}
	}
}

func TestMove_RefusesAStateItDoesNotStartFrom(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	body := map[string]any{"answer": map[string]any{"comment": "x"}, "dismiss": map[string]any{"reason": "x"}}
	for _, tc := range []struct{ state, action, want string }{
		{"open", "confirm", "obligation_not_answered"},
		{"confirmed", "confirm", "obligation_not_answered"},
		{"dismissed", "confirm", "obligation_not_answered"},
		{"confirmed", "answer", "obligation_decided"},
		{"dismissed", "answer", "obligation_decided"},
		{"confirmed", "dismiss", "obligation_decided"},
		{"dismissed", "dismiss", "obligation_decided"},
	} {
		key := tc.state + "-" + tc.action
		w.report(t, 1, key, w.danaKey, map[string]any{})
		w.inState(t, key, tc.state)
		before := w.obligation(t, 1, key)
		status, answer := w.send(t, http.MethodPost, 1, "/"+key+"/"+tc.action, w.danaKey, body[tc.action])
		wantRefusal(t, tc.action+" of one that is "+tc.state, status, answer, "409 "+tc.want)
		if got := w.obligation(t, 1, key); !reflect.DeepEqual(got, before) {
			t.Errorf("the refused %s left %v, want %v", tc.action, got, before)
		}
	}
}

func TestMove_RefusesWhatIsNotValid(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for number := range int64(2) {
		w.report(t, number+1, "k", w.danaKey, map[string]any{})
	}
	w.landed(t, 2)
	long := strings.Repeat("x", 2001)
	for _, tc := range []struct {
		number int64
		path   string
		body   any
		want   string
	}{
		{1, "/none/answer", map[string]any{"comment": "x"}, "404 obligation_not_found"},
		{1, "/none/confirm", nil, "404 obligation_not_found"},
		{1, "/none/dismiss", map[string]any{"reason": "x"}, "404 obligation_not_found"},
		{1, "/k/answer", map[string]any{}, "400 invalid_request"},
		{1, "/k/answer", map[string]any{"comment": ""}, "400 invalid_request"},
		{1, "/k/answer", map[string]any{"comment": long}, "400 invalid_request"},
		{1, "/k/dismiss", map[string]any{}, "400 invalid_request"},
		{1, "/k/dismiss", map[string]any{"reason": ""}, "400 invalid_request"},
		{1, "/k/dismiss", map[string]any{"reason": long}, "400 invalid_request"},
		{1, "/k/dismiss", map[string]any{"comment": "x"}, "400 invalid_request"},
		{2, "/k/answer", map[string]any{"comment": "x"}, "409 change_closed"},
		{2, "/k/confirm", nil, "409 change_closed"},
		{2, "/k/dismiss", map[string]any{"reason": "x"}, "409 change_closed"},
		{99, "/k/confirm", nil, "404 change_not_found"},
	} {
		status, answer := w.send(t, http.MethodPost, tc.number, tc.path, w.danaKey, tc.body)
		wantRefusal(t, fmt.Sprintf("POST %s on %d with %.40v", tc.path, tc.number, tc.body), status, answer, tc.want)
	}
	if status, answer := w.send(t, http.MethodPost, 1, "/k/answer", w.melKey, map[string]any{"comment": "x"}); status != http.StatusForbidden {
		t.Errorf("an answer of a member who may not edit the change = %d %v, want 403", status, answer)
	}
	if got := w.obligation(t, 1, "k"); got["state"] != "open" {
		t.Errorf("the refused requests left %v, want it open", got)
	}
	for _, move := range []struct{ path, member string }{{"/k/answer", "comment"}, {"/k/dismiss", "reason"}} {
		if status, answer := w.send(t, http.MethodPost, 1, move.path, w.danaKey, map[string]any{move.member: long[1:]}); status != http.StatusOK {
			t.Errorf("POST %s with a %s of 2000 characters = %d %v, want 200", move.path, move.member, status, answer)
		}
	}
}

func TestObligation_WritesOneEventPerMove(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	const secret = "the text stays in the hub"
	said := map[string]any{"comment": secret}
	w.report(t, 1, "k", w.rev, map[string]any{"instruction": secret, "from": 2})
	w.report(t, 1, "k", w.rev, map[string]any{"instruction": secret, "from": 2})
	w.moved(t, 1, "k/answer", w.danaKey, said)
	w.moved(t, 1, "k/confirm", w.rev, nil)
	w.report(t, 1, "k", w.rev, map[string]any{"instruction": secret})
	w.moved(t, 1, "k/dismiss", w.rev, map[string]any{"reason": secret})
	want := []string{
		"1 k open false 2 by pat", "1 k answered false 2 by api_key", "1 k confirmed false 2 by pat",
		"1 k open true <nil> by pat", "1 k dismissed true <nil> by pat",
	}
	if got := w.written(t); !reflect.DeepEqual(got, want) {
		t.Errorf("the events are %q, want %q", got, want)
	}
	recs, _, err := w.events.ReadAfter(context.Background(), 0, 100000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Type == obligation.EventObligation && strings.Contains(string(r.Metadata), secret) {
			t.Errorf("the event %s has the text", r.Metadata)
		}
	}

	w.gate.fail.Store(true)
	before := w.obligation(t, 1, "k")
	if status, answer := w.send(t, http.MethodPut, 1, "/k", w.rev, map[string]any{"instruction": "other"}); status != http.StatusInternalServerError {
		t.Errorf("a report whose event is not written = %d %v, want 500", status, answer)
	}
	if got := w.obligation(t, 1, "k"); !reflect.DeepEqual(got, before) {
		t.Errorf("the report whose event was not written left %v, want %v", got, before)
	}
}

func TestObligation_AForkTokenListsAndAnswersItsOwnChange(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.report(t, 1, "k", w.danaKey, map[string]any{})
	w.report(t, 3, "k", w.danaKey, map[string]any{})
	token := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Workspace: "api--f1",
		Permissions: []string{"changes:read", "changes:write", "changes:approve"}})
	for _, tc := range []struct {
		method string
		number int64
		path   string
		body   any
		want   string
	}{
		{http.MethodGet, 3, "", nil, "200"},
		{http.MethodPost, 3, "/k/answer", map[string]any{"comment": "x"}, "200"},
		{http.MethodGet, 1, "", nil, "404 change_not_found"},
		{http.MethodPost, 1, "/k/answer", map[string]any{"comment": "x"}, "404 change_not_found"},
		{http.MethodPut, 3, "/other", map[string]any{"instruction": "x"}, "403 token_bound"},
		{http.MethodPost, 3, "/k/confirm", nil, "403 token_bound"},
		{http.MethodPost, 3, "/k/dismiss", map[string]any{"reason": "x"}, "403 token_bound"},
	} {
		status, answer := w.send(t, tc.method, tc.number, tc.path, token, tc.body)
		if tc.want != "200" {
			wantRefusal(t, fmt.Sprint(tc.method, " ", tc.number, tc.path), status, answer, tc.want)
		} else if status != http.StatusOK {
			t.Errorf("%s %d%s = %d %v, want 200", tc.method, tc.number, tc.path, status, answer)
		}
	}
	if got := w.obligation(t, 3, "k"); got["state"] != "answered" {
		t.Errorf("the obligation of the fork's change is %v, want it answered", got)
	}
}
