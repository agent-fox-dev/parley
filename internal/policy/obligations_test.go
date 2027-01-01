package policy_test

import (
	"fmt"
	"net/http"
	"testing"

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
