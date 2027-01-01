package e2e

import (
	"fmt"
	"reflect"
	"testing"
)

// listed are the items that parley prints for args, run with credential: a
// list of one page.
func (h *lifecycleHub) listed(t *testing.T, credential string, args ...string) []map[string]any {
	t.Helper()
	page := h.mustAs(t, credential, args...).json(t)
	raw, isList := page["items"].([]any)
	if next := page["next_cursor"]; !isList || next != nil {
		t.Fatalf("parley %v printed %v, want one page of items", args, page)
	}
	items := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		items = append(items, item.(map[string]any))
	}
	return items
}

// lands has the developer land the change number with flags, from the shell.
func (h *lifecycleHub) lands(t *testing.T, number string, flags ...string) {
	t.Helper()
	h.until(t, number, "computed", computed)
	a := h.mustAs(t, h.key, append([]string{"change", "land", "demo", number, "--wait"}, flags...)...).json(t)
	if a["status"] != "landed" {
		t.Fatalf("change land of demo#%s printed %v, want a landed attempt", number, a)
	}
}

// A review agent approves a change under one configuration, which lands and
// is reverted, and another change under the next configuration, which lands:
// the counts tell the two configurations apart.
func TestReviewerProvenance_TheCountsTellTwoConfigurationsApart(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer := h.addReviewer(t)
	first := h.opened(t, "first.txt", map[string]any{})
	h.mustAs(t, reviewer, "change", "approve", "demo", first, "--reviewer-config", "4f1c")
	h.lands(t, first)
	h.lands(t, fmt.Sprint(h.mustAs(t, h.key, "change", "revert", "demo", first).json(t)["number"]))
	second := h.opened(t, "second.txt", map[string]any{})
	h.mustAs(t, reviewer, "change", "approve", "demo", second, "--reviewer-config", "9ab2")
	h.lands(t, second)

	stats := h.listed(t, h.key, "change", "review-stats", "demo", "--agent", "sec-review")
	got := map[any]map[string]any{}
	for _, s := range stats {
		got[s["config"]] = s
	}
	if len(stats) != 2 || got["4f1c"] == nil || got["9ab2"] == nil {
		t.Fatalf("change review-stats printed %v, want an entry for 4f1c and one for 9ab2", stats)
	}
	for config, outcome := range map[string]string{"4f1c": "reverted", "9ab2": "upheld"} {
		want := map[string]any{"upheld": 0.0, "overruled": 0.0, "reverted": 0.0, "answered": 0.0, "superseded": 0.0, "open": 0.0}
		want[outcome] = 1.0
		if s := got[config]; !reflect.DeepEqual(s["outcomes"], want) || s["agent"] != "sec-review" {
			t.Errorf("under %s the counts are %v, want one %s of sec-review", config, s, outcome)
		}
	}
	approvals := h.listed(t, h.key, "change", "approvals", "demo", first)
	if want := map[string]any{"config": "4f1c", "model": nil, "url": nil}; len(approvals) != 1 || !reflect.DeepEqual(approvals[0]["reviewer"], want) {
		t.Errorf("change approvals of demo#%s printed %v, want the one of the reviewer %v", first, approvals, want)
	}
}

// A review agent rejects a change a rule needs its approval for, the owner
// lands it with an override, and the agent reads with its own token what it
// said and why the owner overruled it.
func TestReviewerProvenance_AnAgentReadsWhyItWasOverruled(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer, _, n := h.openDeployChange(t)
	h.mustAs(t, reviewer, "change", "reject", "demo", n, "--comment", "deploy/x holds a key")
	h.lands(t, n, "--override", "the key is a test key")

	overruled := h.listed(t, reviewer, "change", "verdicts", "demo", "--agent", "sec-review", "--outcome", "overruled")
	if len(overruled) != 1 {
		t.Fatalf("change verdicts printed %v, want the one overruled verdict", overruled)
	}
	v := overruled[0]
	if fmt.Sprint(v["change"]) != n || v["verdict"] != "reject" || v["comment"] != "deploy/x holds a key" || v["outcome"] != "overruled" {
		t.Errorf("change verdicts printed %v, want the agent's own rejection of demo#%s, overruled", v, n)
	}
	if str(v, "overruled_by", "kind") != "override" || str(v, "overruled_by", "by", "username") != "dev" || str(v, "overruled_by", "reason") != "the key is a test key" {
		t.Errorf("the verdict was overruled by %v, want the override of dev with its reason", v["overruled_by"])
	}
}
