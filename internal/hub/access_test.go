package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
)

func TestAccess_ConfinesABoundTokenAndReportsItsRefusalsOnTheServedHub(t *testing.T) {
	t.Parallel()
	var events *event.Component
	h := hubtest.Start(t, func(c *hub.Composition) { events = c.Events() })
	alice := h.CreateUser(t, "alice")
	acme := h.CreateOrg(t, "acme")
	for _, slug := range []string{"w1", "w5"} {
		h.AddWorkspace(t, access.Record{Slug: slug, OwnerID: alice, OrgID: acme, Kind: access.KindRepository, Status: access.StatusReady})
		if _, err := events.EmitNow(context.Background(), event.Input{Type: "parley.change.open", Workspace: &slug,
			ActorType: "api_key", ActorID: &alice, ResourceType: "change", ResourceID: "1"}); err != nil {
			t.Fatal(err)
		}
	}
	bound := h.IssuePAT(t, identity.PATSpec{UserID: alice, Permissions: []string{"users:read", "audit:read"}, Workspace: "w1"})

	// The second refusal comes within the minute of the first one's event.
	for range 2 {
		status, body := h.Call(t, http.MethodGet, "/api/v1/user", bound, nil)
		var refused struct {
			Error struct {
				ErrorType string `json:"error_type"`
			} `json:"error"`
		}
		if status != http.StatusForbidden || json.Unmarshal(body, &refused) != nil || refused.Error.ErrorType != "token_bound" {
			t.Errorf("GET /user with a bound PAT = %d %s, want 403 token_bound", status, body)
		}
	}

	const refusedType = "parley.token.bound_refused"
	for _, tc := range []struct {
		name, credential string
		want             []string
	}{
		{"a bound PAT", bound, []string{"w1 parley.change.open", "w1 " + refusedType}},
		{"its user's API key", h.IssueKey(t, alice), []string{"w1 parley.change.open", "w5 parley.change.open", "w1 " + refusedType}},
	} {
		status, body := h.Call(t, http.MethodGet, "/api/v1/events/log", tc.credential, nil)
		var page struct {
			Items []struct {
				Workspace string         `json:"workspace"`
				Type      string         `json:"type"`
				ActorType string         `json:"actor_type"`
				Metadata  map[string]any `json:"metadata"`
			} `json:"items"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
			t.Errorf("GET /events/log with %s = %d %s, want 200 with a page", tc.name, status, body)
			continue
		}
		var got []string
		for _, it := range page.Items {
			got = append(got, it.Workspace+" "+it.Type)
			if it.Type == refusedType && (it.ActorType != "pat" || it.Metadata["route"] != "/api/v1/user" || it.Metadata["suppressed"] != 0.0) {
				t.Errorf("GET /events/log with %s: refusal event %+v, want the PAT's GET /api/v1/user with suppressed 0", tc.name, it)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("GET /events/log with %s: events %v, want %v", tc.name, got, tc.want)
		}
	}
}

// assignedSlugs returns the workspaces the store of h holds an assignment
// to for the user userID, in order.
func assignedSlugs(t *testing.T, h *hubtest.Hub, userID string) []string {
	t.Helper()
	slugs, err := access.StoreAssignments(h.Store.Main()).AssignedSlugs(context.Background(), userID)
	if err != nil {
		t.Fatalf("read the assignments of %s: %v", userID, err)
	}
	return slugs
}

// unassignEvent is an event of a removed assignment as the event log
// answers it.
type unassignEvent struct {
	Workspace string  `json:"workspace"`
	ActorType string  `json:"actor_type"`
	ActorID   *string `json:"actor_id"`
	Metadata  struct {
		Agent   string `json:"agent"`
		AgentID string `json:"agent_id"`
	} `json:"metadata"`
}

// unassignEvents reads, with credential, the events of removed assignments
// from the event log of h.
func unassignEvents(t *testing.T, h *hubtest.Hub, credential string) []unassignEvent {
	t.Helper()
	status, body := h.Call(t, http.MethodGet, "/api/v1/events/log?after=0&types="+access.UnassignEventType, credential, nil)
	var page struct {
		Items []unassignEvent `json:"items"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
		t.Fatalf("GET /events/log of the removed assignments = %d %s, want 200 with a page", status, body)
	}
	return page.Items
}

// assignedUsernames reads, with credential, the usernames of the agents
// assigned to the workspace slug from its list on h.
func assignedUsernames(t *testing.T, h *hubtest.Hub, credential, slug string) []string {
	t.Helper()
	status, body := h.Call(t, http.MethodGet, "/api/v1/workspaces/"+slug+"/agents", credential, nil)
	var page struct {
		Items []struct {
			Username string `json:"username"`
		} `json:"items"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
		t.Fatalf("GET the agents of %s = %d %s, want 200 with a page", slug, status, body)
	}
	names := []string{}
	for _, it := range page.Items {
		names = append(names, it.Username)
	}
	return names
}

func TestAccess_RemovesTheAssignmentsOfADeletedWorkspaceAndWritesNoEventForThem(t *testing.T) {
	t.Parallel()
	h := hubtest.Start(t, nil)
	alice := h.CreateUser(t, "alice")
	team := h.CreateOrg(t, "team")
	// A repository is deleted only once it is archived.
	acme := access.Record{Slug: "acme", OwnerID: alice, OrgID: team, Kind: access.KindRepository, Status: access.StatusArchived}
	h.AddWorkspace(t, acme)
	h.AddWorkspace(t, access.Record{Slug: "beta", OwnerID: alice, OrgID: team, Kind: access.KindRepository, Status: access.StatusReady})
	rev := h.CreateAgent(t, alice, "rev")
	h.AssignAgent(t, "acme", rev, alice)
	h.AssignAgent(t, "beta", rev, alice)
	key := h.IssueKey(t, alice)
	token := h.IssuePAT(t, identity.PATSpec{UserID: rev, Permissions: []string{"workspaces:read", "audit:read"}})

	if status, body := h.Call(t, http.MethodDelete, "/api/v1/workspaces/acme", key, nil); status != http.StatusNoContent {
		t.Fatalf("DELETE the archived acme by its owner = %d %s, want 204", status, body)
	}
	if got := assignedSlugs(t, h, rev); !slices.Equal(got, []string{"beta"}) {
		t.Errorf("after the delete of acme the agent is assigned to %v, want beta alone", got)
	}
	for slug, want := range map[string]int{"beta": http.StatusOK, "acme": http.StatusNotFound} {
		if status, body := h.Call(t, http.MethodGet, "/api/v1/workspaces/"+slug, token, nil); status != want {
			t.Errorf("GET %s with the agent's token = %d %s, want %d", slug, status, body, want)
		}
	}

	// A workspace registered again with the slug starts with nobody assigned.
	acme.Status = access.StatusReady
	h.AddWorkspace(t, acme)
	if got := assignedUsernames(t, h, key, "acme"); len(got) != 0 {
		t.Errorf("the acme registered again lists the agents %v, want none", got)
	}
	if status, body := h.Call(t, http.MethodGet, "/api/v1/workspaces/acme", token, nil); status != http.StatusNotFound {
		t.Errorf("GET the acme registered again with the agent's token = %d %s, want 404", status, body)
	}
	if got := unassignEvents(t, h, key); len(got) != 0 {
		t.Errorf("the delete of the workspace wrote the events %+v, want none: its own event says what happened", got)
	}
}

func TestAccess_RemovesTheAssignmentsOfADeletedAgentAndTellsEachWorkspace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		// byManager sends the delete with the manager's API key, and
		// otherwise with the admin token.
		byManager bool
		// gone are the agents the delete takes; the others are kept.
		gone []string
	}{
		{"by its manager", "/api/v1/user/agents/rev", true, []string{"rev"}},
		{"by an admin", "/api/v1/users/rev", false, []string{"rev"}},
		{"with its manager", "/api/v1/users/alice", false, []string{"rev", "rev2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.Start(t, nil)
			// The workspaces belong to a user who outlives every delete, and
			// reads their events afterwards.
			owner := h.CreateUser(t, "owner")
			team := h.CreateOrg(t, "team")
			for _, slug := range []string{"acme", "beta"} {
				h.AddWorkspace(t, access.Record{Slug: slug, OwnerID: owner, OrgID: team, Kind: access.KindRepository, Status: access.StatusReady})
			}
			alice := h.CreateUser(t, "alice")
			assigned := map[string][]string{"rev": {"acme", "beta"}, "rev2": {"acme"}}
			ids := map[string]string{}
			for _, name := range []string{"rev", "rev2"} {
				ids[name] = h.CreateAgent(t, alice, name)
				for _, slug := range assigned[name] {
					h.AssignAgent(t, slug, ids[name], owner)
				}
			}
			ownerKey, credential := h.IssueKey(t, owner), h.Token
			if tc.byManager {
				credential = h.IssueKey(t, alice)
			}

			if status, body := h.Call(t, http.MethodDelete, tc.path, credential, nil); status != http.StatusNoContent {
				t.Fatalf("DELETE %s = %d %s, want 204", tc.path, status, body)
			}

			var wantEvents, wantOnAcme []string
			for _, name := range []string{"rev", "rev2"} {
				if !slices.Contains(tc.gone, name) {
					if got := assignedSlugs(t, h, ids[name]); !slices.Equal(got, assigned[name]) {
						t.Errorf("the kept agent %s is assigned to %v, want %v", name, got, assigned[name])
					}
					wantOnAcme = append(wantOnAcme, name)
					continue
				}
				if got := assignedSlugs(t, h, ids[name]); len(got) != 0 {
					t.Errorf("the deleted agent %s is still assigned to %v", name, got)
				}
				for _, slug := range assigned[name] {
					wantEvents = append(wantEvents, strings.Join([]string{slug, name, ids[name]}, " "))
				}
			}
			var events []string
			for _, ev := range unassignEvents(t, h, ownerKey) {
				events = append(events, strings.Join([]string{ev.Workspace, ev.Metadata.Agent, ev.Metadata.AgentID}, " "))
				if ev.ActorType != "system" || ev.ActorID != nil {
					t.Errorf("the event of %s on %s has the actor %s %v, want system without an id", ev.Metadata.Agent, ev.Workspace, ev.ActorType, ev.ActorID)
				}
			}
			slices.Sort(events)
			slices.Sort(wantEvents)
			if !slices.Equal(events, wantEvents) {
				t.Errorf("the events of removed assignments are %v, want one for each workspace of each deleted agent: %v", events, wantEvents)
			}
			if got := assignedUsernames(t, h, ownerKey, "acme"); !slices.Equal(got, wantOnAcme) && len(got)+len(wantOnAcme) != 0 {
				t.Errorf("acme lists the agents %v, want %v", got, wantOnAcme)
			}
		})
	}
}
