package policy_test

import (
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
)

// nextOf is who the decoded change object asks, "" for a next of null, and
// the kinds of its reasons; it fails the test when next is missing.
func nextOf(t *testing.T, ch map[string]any) (who string, kinds []string) {
	t.Helper()
	next, ok := ch["next"]
	if !ok {
		t.Fatalf("the change %v has no next", ch["ref"])
	}
	m, _ := next.(map[string]any)
	who, _ = m["who"].(string)
	reasons, _ := m["reasons"].([]any)
	for _, r := range reasons {
		kinds = append(kinds, r.(map[string]any)["kind"].(string))
	}
	return who, kinds
}

// wantNextOf reports an error unless GET answers the change number of api
// with a next of who and kinds.
func (w *world) wantNextOf(t *testing.T, number int64, who string, kinds ...string) {
	t.Helper()
	if gotWho, got := nextOf(t, w.answered(t, "api", number)); gotWho != who || !slices.Equal(got, kinds) {
		t.Errorf("next of %s = %q %v, want %q %v", change.Ref("api", number), gotWho, got, who, kinds)
	}
}

func TestNext_NamesTheLowestChangeBelowThatCannotLand(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"rules": [{"name": "one", "paths": ["one/**"], "require": {"approvals": 1}}]}`)
	var stack []int64
	from := w.base
	for _, name := range []string{"one", "two", "three"} {
		from = commit(t, w.api, name, from, map[string]string{name + "/a.txt": name + "\n"})
		stack = append(stack, w.open(t, "api", name).Number)
	}
	for _, n := range stack {
		w.checked(t, "api", n)
	}
	w.wantNextOf(t, stack[0], "person", "approval")
	w.wantNextOf(t, stack[2], "hub", "below")
	next := w.answered(t, "api", stack[2])["next"]
	want := map[string]any{"who": "hub", "reasons": []any{map[string]any{"kind": "below", "who": "hub", "number": float64(stack[0])}}}
	if !reflect.DeepEqual(next, want) {
		t.Errorf("next of the top of the stack = %v, want %v", next, want)
	}

	w.give(t, stack[0], w.danaKey, approves)
	w.wantNextOf(t, stack[2], "ready", "land")
	// A change that left the stack for good holds nothing above it.
	if status, body := w.land(t, "api", stack[0], w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("land the bottom = %d %v, want 200", status, body)
	}
	w.checked(t, "api", stack[2])
	w.wantNextOf(t, stack[2], "ready", "land")
}

func TestNext_AsksTheAuthorOfAChangeOnAnAbandonedOneToMoveIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	first := commit(t, w.api, "one", w.base, map[string]string{"one/a.txt": "one\n"})
	one := w.open(t, "api", "one").Number
	commit(t, w.api, "two", first, map[string]string{"two/a.txt": "two\n"})
	two := w.open(t, "api", "two").Number
	for _, n := range []int64{one, two} {
		w.checked(t, "api", n)
	}
	send := func(path string, body any) {
		t.Helper()
		if r := w.send(t, http.MethodPost, path, w.danaKey, body, nil); r.status != http.StatusOK {
			t.Fatalf("POST %s = %d %s, want 200", path, r.status, r.body)
		}
	}
	send(changePath("api", one)+"/abandon", map[string]any{"dependants": "abandon"})
	send(changePath("api", two)+"/restore", nil)
	w.checked(t, "api", two)

	if status, body := w.land(t, "api", two, w.danaKey, nil); status != http.StatusConflict {
		t.Fatalf("land on an abandoned change = %d %v, want 409", status, body)
	}
	want := map[string]any{"who": "author", "reasons": []any{
		map[string]any{"kind": "cannot_land", "who": "author", "cause": "below_abandoned", "number": float64(one)}}}
	if next := w.answered(t, "api", two)["next"]; !reflect.DeepEqual(next, want) {
		t.Errorf("next of the change on it = %v, want %v", next, want)
	}
}

func TestNext_TellsATokenBoundToAForkNoNumberOfAnotherSource(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"rules": [{"name": "one", "paths": ["one/**"], "require": {"approvals": 1}}]}`)
	first := commit(t, w.api, "one", w.base, map[string]string{"one/a.txt": "one\n"})
	one := w.open(t, "api", "one").Number
	two := w.openOn(t, "two", first, one)
	w.checked(t, "api", two)
	for credential, number := range map[string]any{w.melKey: float64(one), w.melM1: nil} {
		r := w.get(t, changePath("api", two), credential)
		next, _ := r.json["next"].(map[string]any)
		reasons, _ := next["reasons"].([]any)
		if r.status != http.StatusOK || len(reasons) != 1 {
			t.Fatalf("GET = %d %s, want the change with one reason", r.status, r.body)
		}
		if reason := reasons[0].(map[string]any); reason["kind"] != "below" || reason["number"] != number {
			t.Errorf("the reason is %v, want below with the number %v", reason, number)
		}
	}
}

func TestNext_IsNullOfAClosedChange(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	landed, abandoned := w.openTouching(t, "landed", "a/l.txt"), w.openTouching(t, "abandoned", "a/b.txt")
	w.checked(t, "api", landed)
	if status, body := w.land(t, "api", landed, w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("land = %d %v, want 200", status, body)
	}
	if r := w.send(t, http.MethodPost, changePath("api", abandoned)+"/abandon", w.danaKey, nil, nil); r.status != http.StatusOK {
		t.Fatalf("abandon = %d %s, want 200", r.status, r.body)
	}
	w.wantNextOf(t, landed, "")
	w.wantNextOf(t, abandoned, "")
}

func TestNext_IsAnsweredWithTheChangeOnEveryRoute(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	reverted := w.openTouching(t, "reverted", "a/r.txt")
	w.checked(t, "api", reverted)
	if status, body := w.land(t, "api", reverted, w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("land = %d %v, want 200", status, body)
	}
	w.putPolicy(t, `{"default": {"checks": ["ci"]}}`)
	n := w.openTouching(t, "work", "a/w.txt")
	head := w.checked(t, "api", n).HeadSHA
	commit(t, w.api, "opened", w.base, map[string]string{"a/o.txt": "o\n"})

	const changes = "/api/v1/workspaces/api/changes"
	whole := func(a answer) any { return a.json }
	member := func(a answer) any { return a.json["change"] }
	for _, tc := range []struct {
		name, method, path string
		body               any
		change             func(answer) any
	}{
		{"the read", http.MethodGet, changePath("api", n), nil, whole},
		{"the list", http.MethodGet, changes + "?sort=number", nil, func(a answer) any {
			items, _ := a.json["items"].([]any)
			if len(items) == 0 {
				return nil
			}
			return items[0]
		}},
		{"the lookup of a commit", http.MethodGet, changes + "/by-commit/" + head, nil, member},
		{"the open", http.MethodPost, changes, map[string]any{"source": map[string]any{"branch": "opened"}, "intent": "why"}, whole},
		{"the edit", http.MethodPatch, changePath("api", n), map[string]any{"title": "Another"}, whole},
		{"the restack", http.MethodPost, changePath("api", n) + "/restack", nil, member},
		{"the revert", http.MethodPost, changePath("api", reverted) + "/revert", map[string]any{}, whole},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := w.send(t, tc.method, tc.path, w.danaKey, tc.body, nil)
			ch, _ := tc.change(r).(map[string]any)
			if r.status >= http.StatusBadRequest || ch == nil {
				t.Fatalf("%s %s = %d %s, want a change", tc.method, tc.path, r.status, r.body)
			}
			// The mergeability of a change just opened may not be known yet.
			if who, kinds := nextOf(t, ch); who != "runner" || len(kinds) == 0 || kinds[0] != "check_pending" {
				t.Errorf("next = %q %v, want the runner asked for the pending check", who, kinds)
			}
		})
	}
}

func TestChangeList_KeepsTheChangesThatWaitForAParty(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, `{"rules": [{"name": "asked", "paths": ["asked/**"], "require": {"approvals": 1}}]}`)
	draft := func(in *change.OpenInput) { in.Draft = true }
	// The author and a person are asked in turn, so that no page of the
	// store's rows is a page of the answer.
	var author, person []float64
	for i, name := range []string{"p1", "a1", "p2", "a2", "p3"} {
		if i%2 == 1 {
			author = append(author, float64(w.openTouching(t, name, "own/"+name, draft)))
			continue
		}
		person = append(person, float64(w.openTouching(t, name, "asked/"+name)))
	}
	all := slices.Concat(author, person)
	slices.Sort(all)
	// A landed change waits for nobody.
	landed := w.openTouching(t, "landed", "own/landed")
	w.checked(t, "api", landed)
	if status, body := w.land(t, "api", landed, w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("land = %d %v, want 200", status, body)
	}
	// Two changes on top of one another, both of their author.
	head := commit(t, w.api, "s1", w.base, map[string]string{"own/s1": "1\n"})
	s1 := w.open(t, "api", "s1", draft).Number
	commit(t, w.api, "s2", head, map[string]string{"asked/s2": "2\n"})
	s2 := w.open(t, "api", "s2").Number
	stack := "stack_of=" + strconv.FormatInt(s1, 10)

	for _, tc := range []struct {
		query string
		pages [][]float64
	}{
		{"target_branch=main&next=author&limit=1", [][]float64{{author[0]}, {author[1]}, {float64(s1)}}},
		{"next=author&next=person", [][]float64{slices.Concat(all, []float64{float64(s1), float64(s2)})}},
		{"next=person&limit=2", [][]float64{person[:2], {person[2], float64(s2)}}},
		{"next=person&path=asked/p*&limit=2", [][]float64{person[:2], person[2:]}},
		{"next=author&state=landed", [][]float64{{}}},
		{"next=ready", [][]float64{{}}},
		{stack + "&next=person", [][]float64{{float64(s2)}}},
		{stack + "&next=author&next=person&limit=1", [][]float64{{float64(s1)}, {float64(s2)}}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			var pages [][]float64
			for cursor := ""; len(pages) <= len(tc.pages); {
				r := w.get(t, "/api/v1/workspaces/api/changes?sort=number&"+tc.query+cursor, w.danaKey)
				if r.status != http.StatusOK {
					t.Fatalf("list = %d %s, want 200", r.status, r.body)
				}
				page := []float64{}
				for _, item := range r.json["items"].([]any) {
					page = append(page, item.(map[string]any)["number"].(float64))
				}
				pages = append(pages, page)
				next, _ := r.json["next_cursor"].(string)
				if next == "" {
					break
				}
				cursor = "&cursor=" + url.QueryEscape(next)
			}
			if !reflect.DeepEqual(pages, tc.pages) {
				t.Errorf("pages = %v, want %v", pages, tc.pages)
			}
		})
	}

	// Without sort the change updated last comes first, and a page goes on
	// where the one before it ended.
	var updated []float64
	for cursor := ""; len(updated) <= len(person); {
		r := w.get(t, "/api/v1/workspaces/api/changes?next=person&limit=1"+cursor, w.danaKey)
		items, _ := r.json["items"].([]any)
		if r.status != http.StatusOK || len(items) != 1 {
			t.Fatalf("list = %d %s, want a page of one change", r.status, r.body)
		}
		updated = append(updated, items[0].(map[string]any)["number"].(float64))
		next, _ := r.json["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = "&cursor=" + url.QueryEscape(next)
	}
	got := slices.Sorted(slices.Values(updated))
	if want := append(slices.Clone(person), float64(s2)); !slices.Equal(got, want) {
		t.Errorf("the pages by update hold %v, want %v each once", updated, want)
	}

	r := w.get(t, "/api/v1/workspaces/api/changes?next=author&next=nobody", w.danaKey)
	e, _ := r.json["error"].(map[string]any)
	if message, _ := e["message"].(string); r.status != http.StatusBadRequest || r.errorType() != "invalid_request" ||
		!strings.Contains(message, "author, runner, reviewer, person, hub, ready") {
		t.Errorf("next=nobody = %d %s, want 400 invalid_request with the values taken", r.status, r.body)
	}
}
