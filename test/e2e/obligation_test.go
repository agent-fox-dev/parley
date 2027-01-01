package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/land"
	"github.com/agent-fox-dev/parley/internal/obligation"
)

// startObligationHub starts a hub whose policy has every obligation
// confirmed before a change lands. It returns the token of the review agent
// sec-review, the number of the developer's change, which renames a setting,
// and a function that runs git in the clone of the member's task fork.
func startObligationHub(t *testing.T) (h *lifecycleHub, rev, rename string, fork func(...string) string) {
	t.Helper()
	h = startLifecycleHub(t)
	rev = h.addReviewer(t)
	h.setPolicy(t, map[string]any{"default": map[string]any{"obligations": "confirmed"}})
	rename = h.opened(t, "config.txt", map[string]any{})
	return h, rev, rename, cloneAs(t, h.forkHub, h.agent, "demo--t1")
}

// outstanding is what the landing of the change number shows: its status
// and the keys outstanding, in one line.
func (h *lifecycleHub) outstanding(t *testing.T, number string) string {
	t.Helper()
	l := h.read(t, h.key, number)["landing"].(map[string]any)
	line := []string{str(l, "status")}
	for _, r := range l["requirements"].([]any) {
		for _, o := range r.(map[string]any)["obligations"].(map[string]any)["outstanding"].([]any) {
			line = append(line, str(o.(map[string]any), "key"))
		}
	}
	return strings.Join(line, " ")
}

// A review agent sees that two open changes meet: one renames a setting, the
// other, from a task fork, uses the old name. Whichever lands first, the
// other one owes what follows from it. The first lands although it holds an
// obligation too; the second is held until its agent has followed and the
// reviewer has agreed.
func TestObligation_TheChangeThatLandsSecondFollowsTheFirst(t *testing.T) {
	parallel(t)
	h, rev, rename, fork := startObligationHub(t)
	fork("checkout", "--quiet", "-b", "feat", "origin/main")
	commitFile(t, fork, "use.txt", "old_name\n", "Use the setting")
	fork("push", "--quiet", "origin", "feat")
	use := h.open(t, h.agent, "demo--t1", "feat", map[string]any{"intent": "why"})
	h.until(t, use, "computed", computed)

	h.mustAs(t, rev, "obligation", "report", "demo", use, "new-name", "--instruction", "read new_name instead of old_name", "--from", rename, "--path", "use.txt")
	h.mustAs(t, rev, "obligation", "report", "demo", rename, "one-more-use", "--instruction", "rename it in use.txt too", "--from", use)
	for _, n := range []string{rename, use} {
		if got := h.outstanding(t, n); got != change.LandingReady {
			t.Errorf("before a land the landing of %s is %q, want it ready: its obligation is not due", n, got)
		}
	}

	if r := h.mustAs(t, h.key, "change", "land", "demo", rename, "--wait").json(t); r["status"] != land.StatusLanded {
		t.Fatalf("change land of the rename prints %v, want it landed", r)
	}
	h.until(t, use, "held by its obligation", func(map[string]any) bool { return h.outstanding(t, use) == "pending new-name" })
	h.wantInbox(t, "after the land", h.agent, nil, use+" now=true obligation")
	h.wantInbox(t, "after the land", rev, nil)

	commitFile(t, fork, "use.txt", "new_name\n", "Follow the rename")
	fork("push", "--quiet", "origin", "feat")
	h.until(t, use, "at version 2", func(c map[string]any) bool { return c["version"] == 2.0 && computed(c) })
	h.mustAs(t, h.agent, "obligation", "answer", "demo", use, "new-name", "--comment", "reads new_name now")
	h.wantInbox(t, "after the answer", h.agent, nil)
	h.wantInbox(t, "after the answer", rev, []string{"--as", "reporter"}, use+" now=true obligation_confirm")

	if o := h.mustAs(t, rev, "obligation", "confirm", "demo", use, "new-name").json(t); o["state"] != "confirmed" || str(o, "answer", "comment") != "reads new_name now" {
		t.Errorf("obligation confirm prints %v, want the obligation confirmed with its answer", o)
	}
	if got := h.outstanding(t, use); got != change.LandingReady {
		t.Errorf("once it is confirmed the landing is %q, want it ready", got)
	}
	h.wantInbox(t, "once it is confirmed", rev, nil)
	// Nothing is left to do but the land, which is its author's.
	h.wantInbox(t, "once it is confirmed", h.agent, nil, use+" now=true land")

	var moves []string
	events := h.changeEvents(t, use, 0, obligation.EventObligation, change.EventReady)
	for _, e := range events {
		if e.typ == obligation.EventObligation {
			moves = append(moves, fmt.Sprint(e.meta["state"], " due=", e.meta["due"]))
		}
	}
	if want := []string{"open due=false", "open due=true", "answered due=true", "confirmed due=true"}; !slices.Equal(moves, want) {
		t.Errorf("the log holds %q for the change, want %q", moves, want)
	}
	if last := events[len(events)-1]; last.typ != change.EventReady {
		t.Errorf("the last event of the change is %s, want it ready once it is confirmed", last.typ)
	}
}

func TestObligation_TheOwnerDismissesWhatDoesNotApply(t *testing.T) {
	parallel(t)
	h, rev, rename, _ := startObligationHub(t)
	h.mustAs(t, rev, "obligation", "report", "demo", rename, "docs", "--instruction", "describe the new name")
	if got := h.outstanding(t, rename); got != "pending docs" {
		t.Errorf("after the report the landing is %q, want it pending for docs", got)
	}

	// The key that opened the change does not decide what it owes.
	h.mustAs(t, h.IssueKey(t, h.user), "obligation", "dismiss", "demo", rename, "docs", "--reason", "nobody sets it")
	if got := h.outstanding(t, rename); got != change.LandingReady {
		t.Errorf("after the dismissal the landing is %q, want it ready", got)
	}
	items := h.mustAs(t, h.key, "obligation", "list", "demo", rename, "--state", "dismissed").json(t)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("obligation list prints %v, want the one dismissed", items)
	}
	o := items[0].(map[string]any)
	by := o["decision"].(map[string]any)["by"].(map[string]any)
	if str(o, "key") != "docs" || str(o, "decision", "reason") != "nobody sets it" || by["actor_id"] != h.user {
		t.Errorf("obligation list prints %v, want docs dismissed by the owner with the reason", o)
	}
}
