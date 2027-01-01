package policy_test

import (
	"net/http"
	"reflect"
	"slices"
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
