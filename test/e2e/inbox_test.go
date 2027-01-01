package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/identity"
)

// inbox is what parley inbox prints with credential and flags: a line for
// each entry, with the change's number, whether it is the reader's move
// now, and the kinds of its reasons.
func (h *lifecycleHub) inbox(t *testing.T, credential string, flags ...string) []string {
	t.Helper()
	items, isList := h.mustAs(t, credential, slices.Concat([]string{"inbox"}, flags)...).json(t)["items"].([]any)
	if !isList {
		t.Fatalf("parley inbox %v printed no list", flags)
	}
	lines := []string{}
	for _, it := range items {
		item := it.(map[string]any)
		var kinds []string
		for _, r := range item["reasons"].([]any) {
			reason := r.(map[string]any)
			kinds = append(kinds, strings.TrimSuffix(fmt.Sprint(reason["kind"], ":", str(reason, "name")), ":"))
		}
		lines = append(lines, fmt.Sprintf("%v now=%v %s", item["number"], item["now"], strings.Join(kinds, ",")))
	}
	return lines
}

// wantInbox reports an error unless parley inbox prints the lines want.
func (h *lifecycleHub) wantInbox(t *testing.T, when, credential string, flags []string, want ...string) {
	t.Helper()
	if got := h.inbox(t, credential, flags...); !slices.Equal(got, want) {
		t.Errorf("%s, parley inbox %v prints %q, want %q", when, flags, got, want)
	}
}

// reportTest reports the check test of the change number of demo with a
// token that can only report checks.
func (h *lifecycleHub) reportTest(t *testing.T, number, status string) {
	t.Helper()
	ci := h.IssuePAT(t, identity.PATSpec{UserID: h.user, Permissions: []string{"checks:write"}, CreatedAt: time.Now()})
	h.mustAs(t, ci, "change", "check", "demo", number, "test", "--status", status)
}

// An agent returns to its task fork: of its two changes it is shown the one
// whose check failed, and not the one that waits for the owner. Once it has
// pushed a fix that passes, nothing waits for it and both for the owner.
func TestInbox_AnAgentIsShownOnlyWhatNeedsItAndTheOwnerTheRest(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	h.setReviewPolicy(t)
	agent := cloneAs(t, h.forkHub, h.agent, "demo--t1")
	var numbers []string
	for _, branch := range []string{"first", "second"} {
		agent("checkout", "--quiet", "-b", branch, "origin/main")
		commitFile(t, agent, branch+".txt", branch+"\n", "Add "+branch)
		agent("push", "--quiet", "origin", branch)
		n := h.open(t, h.agent, "demo--t1", branch, map[string]any{"intent": "why"})
		h.until(t, n, "computed", computed)
		numbers = append(numbers, n)
	}
	h.reportTest(t, numbers[0], "failed")
	h.reportTest(t, numbers[1], "passed")

	h.wantInbox(t, "after the check failed", h.agent, nil, numbers[0]+" now=true check_failed:test")

	agent("checkout", "--quiet", "first")
	commitFile(t, agent, "first.txt", "fixed\n", "Fix first")
	agent("push", "--quiet", "origin", "first")
	h.until(t, numbers[0], "at version 2", func(ch map[string]any) bool { return ch["version"] == 2.0 && computed(ch) })
	h.reportTest(t, numbers[0], "passed")

	h.wantInbox(t, "after the fix", h.agent, nil)
	// The first change has the newer version.
	h.wantInbox(t, "after the fix", h.key, []string{"--now"}, numbers[1]+" now=true approval", numbers[0]+" now=true approval")
}

// The owner starts the day with what is theirs to do now: a change whose
// check has not reported is not there until it passes, and one they approve
// leaves the list.
func TestInbox_AnApprovalTakesTheChangeOutOfTheInbox(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	h.setReviewPolicy(t)
	agent := cloneAs(t, h.forkHub, h.agent, "demo--t1")
	agent("checkout", "--quiet", "-b", "feat")
	commitFile(t, agent, "b.txt", "b\n", "Add b")
	agent("push", "--quiet", "origin", "feat")
	n := h.open(t, h.agent, "demo--t1", "feat", map[string]any{"intent": "why"})
	h.until(t, n, "computed", computed)

	now := []string{"--now"}
	h.wantInbox(t, "before the check reported", h.key, now)
	h.wantInbox(t, "before the check reported", h.key, nil, n+" now=false approval")
	h.reportTest(t, n, "passed")
	h.wantInbox(t, "once the check passed", h.key, now, n+" now=true approval")

	h.mustAs(t, h.key, "change", "approve", "demo", n)
	h.wantInbox(t, "once the owner approved", h.key, now)
	h.wantInbox(t, "once the owner approved", h.agent, nil, n+" now=true land")

	listed, _ := h.mustAs(t, h.key, "change", "list", "demo", "--next", "ready").json(t)["items"].([]any)
	if len(listed) != 1 || fmt.Sprint(listed[0].(map[string]any)["number"]) != n {
		t.Errorf("change list --next ready prints %v, want demo#%s alone", listed, n)
	}
	h.mustAs(t, h.key, "change", "land", "demo", n)
	if ch := h.read(t, h.key, n); ch["state"] != "landed" || ch["next"] != nil {
		t.Errorf("after the land the change is %v with next %v, want landed and null", ch["state"], ch["next"])
	}
	h.wantInbox(t, "once it landed", h.key, nil)
	h.wantInbox(t, "once it landed", h.agent, nil)
}
