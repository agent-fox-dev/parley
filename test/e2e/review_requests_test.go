package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
)

// reviewRequested is the type of the event that tells an agent that a
// version of a change waits for its verdict.
const reviewRequested = "parley.change.review_requested"

// waiting are the changes that wait for the verdict of the agent whose
// token is given, as parley change review-requests prints them: the items
// of the one page.
func (h *lifecycleHub) waiting(t *testing.T, token string) []map[string]any {
	t.Helper()
	r := h.mustAs(t, token, "change", "review-requests")
	if r.stderr != "" {
		t.Errorf("change review-requests wrote %q to stderr, want nothing", r.stderr)
	}
	page := r.json(t)
	raw, isList := page["items"].([]any)
	if next, has := page["next_cursor"]; !isList || !has || next != nil {
		t.Fatalf("change review-requests printed %s, want one page with its items and a null next_cursor", r.stdout)
	}
	items := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		item, _ := it.(map[string]any)
		items = append(items, item)
	}
	return items
}

// wantWaiting fails the test unless the agent's list is one item: version
// of the change number of demo, at that version's head, for rules.
func (h *lifecycleHub) wantWaiting(t *testing.T, when, token, number string, version float64, rules ...any) {
	t.Helper()
	items := h.waiting(t, token)
	if len(items) != 1 {
		t.Fatalf("%s change review-requests printed %v, want demo#%s alone", when, items, number)
	}
	head := h.version(t, number, strconv.Itoa(int(version)))["head_sha"]
	if it := items[0]; it["workspace"] != "demo" || fmt.Sprint(it["number"]) != number || it["version"] != version ||
		it["head_sha"] != head || !reflect.DeepEqual(it["rules"], rules) {
		t.Errorf("%s change review-requests printed %v, want demo#%s at version %v with the head %v and the rules %v", when, items[0], number, version, head, rules)
	}
}

// A developer subscribes a receiver to the review requests of demo and names
// a review agent for a part of the repository. A change that touches it is
// announced to the agent once, signed, at the receiver; the agent reads what
// waits for it from the shell, reads the diff and approves, and then nothing
// waits for it and it is not asked again.
func TestReviewRequests_AnAgentIsToldOfAChangeReviewsItAndHasNothingLeft(t *testing.T) {
	parallel(t)
	h := startLifecycleHubExtra(t, hubExtra{TOML: "[webhooks]\nallow_insecure = true\n"})
	f := &webhookFlow{identityHub: &identityHub{h.Hub}, key: h.key}
	rcv := newReceiver(t, http.StatusOK)
	sub := f.webhook(t, "create", "demo", "--url", rcv.URL+"/hook", "--types", reviewRequested).json(t)
	id, _ := sub["id"].(string)
	secretValue, _ := sub["secret"].(string)
	if id == "" || secretValue == "" {
		t.Fatalf("webhook create printed %v, want an id and a secret", sub)
	}
	// A second subscription selects another type of the change's events: it
	// shows that a review request goes only where it was asked for.
	others := newReceiver(t, http.StatusOK)
	f.webhook(t, "create", "demo", "--url", others.URL+"/hook", "--types", change.EventReady)

	reviewer, _, n := h.openDeployChange(t)

	requests := ofType(f.eventLog(t), reviewRequested, n)
	if len(requests) != 1 {
		t.Fatalf("the event log holds %d review requests for demo#%s, want one", len(requests), n)
	}
	var record struct {
		Workspace *string        `json:"workspace"`
		SessionID *string        `json:"session_id"`
		Metadata  map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(requests[0].raw, &record); err != nil {
		t.Fatal(err)
	}
	head := h.version(t, n, "1")["head_sha"]
	agentID, _ := h.get(t, "/user/agents/sec-review")["id"].(string)
	meta := record.Metadata
	if record.Workspace == nil || *record.Workspace != "demo" || record.SessionID != nil || requests[0].ActorType != "system" ||
		fmt.Sprint(meta["number"]) != n || meta["version"] != float64(1) || meta["head_sha"] != head || head == nil ||
		meta["agent"] != "sec-review" || agentID == "" || meta["agent_id"] != agentID || !reflect.DeepEqual(meta["rules"], []any{"deploy"}) {
		t.Errorf("the review request is %s, want the hub's own in demo, without a session, for version 1 at %v, the agent sec-review with its id %q and the rules [deploy]", requests[0].raw, head, agentID)
	}

	seq := strconv.FormatInt(requests[0].Seq, 10)
	f.waitDelivered(t, id, seq)
	got := rcv.requests()
	if len(got) != 1 {
		t.Fatalf("the receiver holds %d requests, want the review request alone", len(got))
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, requests[0].raw); err != nil || !bytes.Equal(compact.Bytes(), got[0].body) {
		t.Errorf("the receiver got the body %s, want the event log's record of seq %s: %s", got[0].body, seq, requests[0].raw)
	}
	if got[0].header.Get("Parley-Event") != reviewRequested || got[0].seq() != seq || !verifies(got[0], secretValue) {
		t.Errorf("the receiver got %s with seq %s and the signature %q, want the review request of seq %s signed with the secret create printed",
			got[0].header.Get("Parley-Event"), got[0].seq(), got[0].header.Get("Parley-Signature"), seq)
	}

	h.wantWaiting(t, "before the verdict", reviewer, n, 1, "deploy")
	if diff := h.runAs(t, reviewer, "change", "diff", "demo", n); diff.code != 0 || !strings.Contains(diff.stdout, "deploy/x") {
		t.Errorf("change diff with the agent's token exited %d with %s %s, want 0 and the diff of deploy/x", diff.code, diff.stdout, diff.stderr)
	}
	h.mustAs(t, reviewer, "change", "approve", "demo", n)

	if status, _, agent := h.reviewed(t, n, "deploy"); status != "ready" || agent != "approved" {
		t.Errorf("after the agent approved the landing is %s with the agent %q, want ready and approved", status, agent)
	}
	if items := h.waiting(t, reviewer); len(items) != 0 {
		t.Errorf("after the agent approved change review-requests printed %v, want no item", items)
	}
	// The ready event is written after the review request, so once the other
	// receiver holds it the hub has passed every event the change had for
	// the first one.
	waitForRequests(t, others, 1)
	for _, req := range others.requests() {
		if event := req.header.Get("Parley-Event"); event != change.EventReady {
			t.Errorf("the receiver subscribed to %s got %s", change.EventReady, event)
		}
	}
	if again := ofType(f.eventLog(t), reviewRequested, n); len(again) != 1 {
		t.Errorf("after the approval the event log holds %d review requests for demo#%s, want still one", len(again), n)
	}
	if ds := f.deliveries(t, id); len(ds) != 1 || ds[0].Type != reviewRequested || ds[0].Status != "succeeded" || ds[0].Attempts != 1 {
		t.Errorf("the deliveries of the subscription are %+v, want the review request alone, succeeded after 1 attempt", ds)
	}
	if got := rcv.requests(); len(got) != 1 {
		t.Errorf("the receiver holds %d requests after the approval, want still one", len(got))
	}
}

// A review agent approved a change, and a rebase that keeps the content
// carries its verdict: nothing asks it again. Once the policy wants a
// verdict on the version itself the agent is asked for the rebased version,
// once, and still finds the change waiting after the hub restarted.
func TestReviewRequests_ARebaseAsksAgainOnlyForAFreshVerdict(t *testing.T) {
	parallel(t)
	h := startLifecycleHub(t)
	reviewer := h.addReviewer(t)
	policy := func(fresh bool) map[string]any {
		return map[string]any{"default": map[string]any{"agents": []string{"sec-review"}, "fresh_agents": fresh}}
	}
	h.setPolicy(t, policy(false))
	agentpat := h.IssuePAT(t, identity.PATSpec{UserID: h.user, CreatedAt: time.Now(),
		Permissions: []string{"changes:read", "changes:write", "git:write"}})
	commits := "/api/v1/workspaces/demo/scm/commits"
	work := scmWrite(t, h.workspaceHub, http.MethodPost, commits, agentpat, map[string]any{
		"branch": "work", "base_ref": "main", "message": "Add work",
		"operations": []map[string]any{{"op": "put", "path": "work.txt", "content": "work\n"}},
	})
	if work.status != http.StatusCreated {
		t.Fatalf("the commit creating work = %d %s, want 201", work.status, work.body)
	}
	n := h.open(t, agentpat, "demo", "work", map[string]any{"intent": "why"})
	// asked are the version and head each review request of the change names,
	// oldest first.
	asked := func() [][2]any {
		t.Helper()
		pairs := [][2]any{}
		for _, ev := range h.changeEvents(t, n, 0, reviewRequested) {
			if ev.meta["agent"] != "sec-review" {
				t.Errorf("the review request of seq %d names %v, want sec-review", ev.seq, ev.meta["agent"])
			}
			pairs = append(pairs, [2]any{ev.meta["version"], ev.meta["head_sha"]})
		}
		return pairs
	}
	headOf := func(v string) any { return h.version(t, n, v)["head_sha"] }
	first := [2]any{float64(1), headOf("1")}
	if got := asked(); !reflect.DeepEqual(got, [][2]any{first}) {
		t.Fatalf("the change opened with the review requests %v, want one for version 1 at its head, %v", got, first)
	}
	h.mustAs(t, reviewer, "change", "approve", "demo", n)

	main := scmWrite(t, h.workspaceHub, http.MethodPost, commits, h.key, map[string]any{
		"branch": "main", "expected_head_sha": refHead(t, h.workspaceHub, "demo", "main", h.key), "message": "Elsewhere",
		"operations": []map[string]any{{"op": "put", "path": "other.txt", "content": "other\n"}},
	})
	if main.status != http.StatusCreated {
		t.Fatalf("the owner's commit on main = %d %s, want 201", main.status, main.body)
	}
	if rb := scmWrite(t, h.workspaceHub, http.MethodPost, "/api/v1/workspaces/demo/scm/rebase", agentpat,
		map[string]any{"branch": "work", "onto": "main"}); rb.status != http.StatusOK || rb.json["status"] != "rebased" {
		t.Fatalf("the rebase of work = %d %s, want 200 rebased", rb.status, rb.body)
	}
	h.until(t, n, "reached version 2 with its mergeability computed", func(c map[string]any) bool { return c["version"] == float64(2) && computed(c) })
	if pe := h.version(t, n, "2")["patch_equivalent_to"]; pe != float64(1) {
		t.Fatalf("version 2 is patch-equivalent to %v, want 1", pe)
	}
	if status, _, agent := h.reviewed(t, n, "default"); status != "ready" || agent != "approved" {
		t.Fatalf("after the pure rebase the landing is %s with the agent %q, want ready and approved", status, agent)
	}
	if got := asked(); !reflect.DeepEqual(got, [][2]any{first}) {
		t.Errorf("after the pure rebase the review requests are %v, want the one for version 1 alone", got)
	}
	if items := h.waiting(t, reviewer); len(items) != 0 {
		t.Errorf("after the pure rebase change review-requests printed %v, want no item", items)
	}

	h.setPolicy(t, policy(true))
	second := [2]any{float64(2), headOf("2")}
	if second[1] == first[1] {
		t.Fatalf("version 2 has the head of version 1, %v", second[1])
	}
	if got := asked(); !reflect.DeepEqual(got, [][2]any{first, second}) {
		t.Fatalf("once the policy wants a fresh verdict the review requests are %v, want a second one for version 2 at its head, %v", got, second)
	}
	h.wantWaiting(t, "once the policy wants a fresh verdict", reviewer, n, 2, "default")

	h.Restart(t)
	h.until(t, n, "computed after the restart", computed)
	h.wantWaiting(t, "after the restart", reviewer, n, 2, "default")
	if got := asked(); !reflect.DeepEqual(got, [][2]any{first, second}) {
		t.Errorf("after the restart the review requests are %v, want the same two", got)
	}
}
