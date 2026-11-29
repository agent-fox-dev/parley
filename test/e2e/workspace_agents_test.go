package e2e

import (
	"reflect"
	"slices"
	"testing"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/hubtest"
)

// The two events of an agent's assignment to a workspace.
const (
	agentAssigned   = "parley.workspace.agent_assign"
	agentUnassigned = "parley.workspace.agent_unassign"
)

// demoFork is the task fork of the workspace demo.
const demoFork = "demo--t1"

// startHubWithDemo starts a hub with the person alice, her ready workspace
// demo and a task fork of it. It returns the hub, alice's id and an API key
// of hers.
func startHubWithDemo(t *testing.T) (h *identityHub, alice, key string) {
	t.Helper()
	hub := startBoundTokensHub(t, hubtest.Config{})
	alice = hub.CreateUser(t, "alice")
	org := hub.CreateOrg(t, "acme")
	hub.AddWorkspace(t, access.Record{Slug: "demo", OwnerID: alice, OrgID: org, Kind: access.KindRepository, Status: access.StatusReady})
	hub.AddWorkspace(t, access.Record{Slug: demoFork, OwnerID: alice, OrgID: org, Kind: access.KindFork, ParentSlug: "demo", Status: access.StatusReady})
	return &identityHub{hub}, alice, hub.IssueKey(t, alice)
}

// eventsOf is what parley events list prints of the events of types for
// credential: for each, its type, workspace, actor type and the agent its
// metadata names.
func (h *identityHub) eventsOf(t *testing.T, credential, types string) [][4]any {
	t.Helper()
	items, _ := h.must(t, credential, "events", "list", "--types", types).json(t)["items"].([]any)
	events := [][4]any{}
	for _, it := range items {
		ev, _ := it.(map[string]any)
		metadata, _ := ev["metadata"].(map[string]any)
		events = append(events, [4]any{ev["type"], ev["workspace"], ev["actor_type"], metadata["agent"]})
	}
	return events
}

// readableSlugs is what parley workspace list prints for credential, forks
// included, in order of slug.
func (h *identityHub) readableSlugs(t *testing.T, credential string) []string {
	t.Helper()
	slugs := []string{}
	for _, v := range itemValues(t, h.must(t, credential, "workspace", "list", "--include-forks"), "slug") {
		slug, _ := v.(string)
		slugs = append(slugs, slug)
	}
	slices.Sort(slugs)
	return slugs
}

func TestWorkspaceAgents_ADeveloperLetsAReviewerReadAWorkspaceAndShutsItOut(t *testing.T) {
	parallel(t)
	h, alice, key := startHubWithDemo(t)
	h.must(t, key, "agent", "create", "sec-review")
	token, _ := h.must(t, key, "agent", "token", "create", "sec-review", "--name", "ci", "--permissions", reviewerScopes).json(t)["token"].(string)
	if token == "" {
		t.Fatal("agent token create printed no token value")
	}
	if got := h.readableSlugs(t, token); len(got) != 0 {
		t.Fatalf("before the assignment the agent reads %v, want no workspace", got)
	}

	added := h.must(t, key, "workspace", "agent", "add", "demo", "sec-review").json(t)
	if added["username"] != "sec-review" || added["assigned_by"] != alice {
		t.Errorf("workspace agent add printed %v, want sec-review assigned by alice, %s", added, alice)
	}
	listed, _ := h.must(t, key, "workspace", "agent", "list", "demo").json(t)["items"].([]any)
	if len(listed) != 1 || !reflect.DeepEqual(listed[0], any(added)) {
		t.Errorf("workspace agent list printed %v, want the one assignment %v", listed, added)
	}

	for _, slug := range []string{"demo", demoFork} {
		if got := h.must(t, token, "workspace", "get", slug).json(t)["slug"]; got != slug {
			t.Errorf("workspace get %s with the agent's token printed the slug %v", slug, got)
		}
	}
	if got, want := h.readableSlugs(t, token), []string{"demo", demoFork}; !slices.Equal(got, want) {
		t.Errorf("the agent reads %v, want %v", got, want)
	}
	assigned := [4]any{agentAssigned, "demo", "api_key", "sec-review"}
	if got := h.eventsOf(t, token, agentAssigned); !slices.Equal(got, [][4]any{assigned}) {
		t.Errorf("the agent's events of its assignment = %v, want %v", got, assigned)
	}
	if r := h.cli(t, token, "workspace", "update", "demo", "--description", "x"); r.code != 1 || r.stdout != "" || r.errorType(t) != "insufficient_scope" {
		t.Errorf("workspace update with the agent's token = %+v, want exit 1 with insufficient_scope", r)
	}

	removed := h.must(t, key, "workspace", "agent", "remove", "demo", "sec-review").json(t)
	if want := map[string]any{"status": "removed", "slug": "demo", "username": "sec-review"}; !reflect.DeepEqual(removed, want) {
		t.Errorf("workspace agent remove printed %v, want %v", removed, want)
	}
	// A workspace the agent is shut out of is answered as a slug nobody has.
	gone := h.cli(t, token, "workspace", "get", "demo")
	never := h.cli(t, token, "workspace", "get", "nope")
	if gone.code != 1 || gone.stdout != "" || gone.errorType(t) != "not_found" {
		t.Errorf("workspace get demo after the removal = %+v, want exit 1 with not_found", gone)
	}
	if never.code != 1 || never.errorType(t) != "not_found" {
		t.Errorf("workspace get of a slug nobody has = %+v, want exit 1 with not_found", never)
	}
	if got := h.readableSlugs(t, token); len(got) != 0 {
		t.Errorf("after the removal the agent reads %v, want no workspace", got)
	}
	if got := h.eventsOf(t, token, agentAssigned+","+agentUnassigned); len(got) != 0 {
		t.Errorf("after the removal the agent reads the events %v, want none", got)
	}

	want := [][4]any{assigned, {agentUnassigned, "demo", "api_key", "sec-review"}}
	if got := h.eventsOf(t, key, agentAssigned+","+agentUnassigned); !slices.Equal(got, want) {
		t.Errorf("alice's events of the assignment = %v, want %v", got, want)
	}
}

func TestWorkspaceAgents_ADeletedReviewerLeavesTheWorkspace(t *testing.T) {
	parallel(t)
	h, _, key := startHubWithDemo(t)
	bobKey := h.IssueKey(t, h.CreateUser(t, "bob"))
	h.must(t, bobKey, "agent", "create", "sec-review")
	h.must(t, key, "workspace", "agent", "add", "demo", "sec-review")
	if got := itemValues(t, h.must(t, key, "workspace", "agent", "list", "demo"), "username"); !slices.Equal(got, []any{"sec-review"}) {
		t.Fatalf("workspace agent list before the delete = %v, want sec-review", got)
	}

	h.must(t, bobKey, "agent", "delete", "sec-review")

	if got := itemValues(t, h.must(t, key, "workspace", "agent", "list", "demo"), "username"); len(got) != 0 {
		t.Errorf("workspace agent list after the agent's delete = %v, want none", got)
	}
	want := [][4]any{{agentUnassigned, "demo", "system", "sec-review"}}
	if got := h.eventsOf(t, key, agentUnassigned); !slices.Equal(got, want) {
		t.Errorf("alice's events of a removed assignment = %v, want %v", got, want)
	}
}
