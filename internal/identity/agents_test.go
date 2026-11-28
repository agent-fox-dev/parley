package identity_test

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/agent-fox-dev/parley/internal/config"
	"github.com/agent-fox-dev/parley/internal/identity"
)

// createAgent sends body to POST /api/v1/user/agents with authorization as
// the Authorization header.
func (h *testHub) createAgent(authorization string, body any) response {
	h.t.Helper()
	return h.call(http.MethodPost, "/api/v1/user/agents", authorization, body)
}

// agentCount counts the agents the user managerID manages, blocked ones
// included.
func (h *testHub) agentCount(managerID string) int {
	h.t.Helper()
	return h.count(`SELECT count(*) FROM users WHERE managed_by = ?`, managerID)
}

func TestCreateAgent_CreatesAnActiveAgentManagedByTheCaller(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	now := h.now().Format(time.RFC3339)
	for _, c := range []struct {
		name     string
		body     map[string]any
		fullName string
	}{
		{"with a full name", map[string]any{"username": "sec-review", "full_name": "Security review"}, "Security review"},
		// A second agent has no e-mail and no provider identity either.
		{"without a full name", map[string]any{"username": "lint-review"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := wantStatus(t, "POST /user/agents", h.createAgent(h.ku, c.body), http.StatusCreated)
			id, _ := r.json["id"].(string)
			if _, err := uuid.Parse(id); err != nil || len(id) != 36 {
				t.Errorf("id = %q, want a new UUID", id)
			}
			want := map[string]any{
				"id": id, "kind": "agent", "managed_by": h.alice.ID, "username": c.body["username"], "full_name": c.fullName,
				"role": "user", "status": "active", "email": "", "provider": "", "provider_id": "",
				"created_at": now, "updated_at": now,
			}
			if !reflect.DeepEqual(r.json, want) {
				t.Errorf("agent = %v, want %v", r.json, want)
			}
			if stored := asJSON(t, h.storedUser(id)); !reflect.DeepEqual(stored, any(r.json)) {
				t.Errorf("stored agent = %v, want the answer %v", stored, r.json)
			}
			for _, table := range []string{"api_keys", "pats", "memberships"} {
				if n := h.count(`SELECT count(*) FROM `+table+` WHERE user_id = ?`, id); n != 0 {
					t.Errorf("the agent has %d rows in %s, want none", n, table)
				}
			}
			if n := h.count(`SELECT count(*) FROM orgs WHERE name = ? OR owner_id = ?`, c.body["username"], id); n != 0 {
				t.Errorf("%d orgs are named after the agent or owned by it, want none", n)
			}
		})
	}
	if n := h.agentCount(h.alice.ID); n != 2 {
		t.Errorf("alice manages %d agents, want 2", n)
	}
}

func TestCreateAgent_TheAdminTokenNamesTheManagerByASelector(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	for i, c := range []struct{ name, selector string }{
		{"id", h.alice.ID}, {"e-mail", h.alice.Email}, {"username", h.alice.Username},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := map[string]any{"username": fmt.Sprintf("rev%d", i), "managed_by": c.selector}
			r := wantStatus(t, "POST /user/agents", h.createAgent(h.admin, body), http.StatusCreated)
			if r.json["kind"] != "agent" || r.json["managed_by"] != h.alice.ID {
				t.Errorf("agent = %s, want an agent managed by %s", r.body, h.alice.ID)
			}
			if stored := asJSON(t, h.storedUser(fmt.Sprint(r.json["id"]))); !reflect.DeepEqual(stored, any(r.json)) {
				t.Errorf("stored agent = %v, want the answer %v", stored, r.json)
			}
		})
	}
}

func TestCreateAgent_ReplaysTheFirstAnswerAndCreatesNoSecondAgent(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	header := http.Header{"Authorization": {h.ku}, "Idempotency-Key": {"k1"}}
	body := map[string]any{"username": "rev"}
	first := h.do(http.MethodPost, "/api/v1/user/agents", body, header)
	second := h.do(http.MethodPost, "/api/v1/user/agents", body, header)
	// The pipeline answers every replay 200, whatever the first status was.
	if first.status != http.StatusCreated || second.status != http.StatusOK {
		t.Fatalf("answers = %d %s, %d %s, want 201, 200", first.status, first.body, second.status, second.body)
	}
	if !reflect.DeepEqual(second.json, first.json) {
		t.Errorf("replay = %v, want the first answer %v", second.json, first.json)
	}
	if n := h.count(`SELECT count(*) FROM users WHERE kind = 'agent'`); n != 1 {
		t.Errorf("the hub has %d agents, want 1", n)
	}
}

func TestCreateAgent_RefusesABadBodyOrManager(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	h.seedAgent(h.alice, "rev")
	for _, c := range []struct {
		name, caller string
		body         any
		message      string // "" where the pipeline words the refusal
	}{
		{"not JSON", h.ku, "not json", ""},
		{"not an object", h.ku, `["rev2"]`, ""},
		{"no username", h.ku, map[string]any{}, "username is required"},
		{"an empty username", h.ku, map[string]any{"username": ""}, "username is required"},
		{"a username that is not a string", h.ku, map[string]any{"username": 7}, "username must be a string"},
		{"a full name that is not a string", h.ku, map[string]any{"username": "a", "full_name": 7}, "full_name must be a string"},
		{"a null full name", h.ku, map[string]any{"username": "a", "full_name": nil}, "full_name must be a string"},
		{"an API key naming a manager", h.ku, map[string]any{"username": "a", "managed_by": "alice"},
			"managed_by is the admin token's to give"},
		{"an API key with a null manager", h.ku, map[string]any{"username": "a", "managed_by": nil},
			"managed_by is the admin token's to give"},
		{"the admin token without a manager", h.admin, map[string]any{"username": "a"}, "managed_by is required"},
		{"the admin token with an empty manager", h.admin, map[string]any{"username": "a", "managed_by": ""},
			"managed_by is required"},
		{"a manager that is not a string", h.admin, map[string]any{"username": "a", "managed_by": 7},
			"managed_by must be a string"},
		{"a manager that is no user", h.admin, map[string]any{"username": "a", "managed_by": "nobody"},
			"managed_by must name a person"},
		{"a manager that is an agent", h.admin, map[string]any{"username": "a", "managed_by": "rev"},
			"managed_by must name a person"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := h.callUnchanged(t, http.MethodPost, "/api/v1/user/agents", c.caller, c.body)
			if r.status != http.StatusBadRequest || r.errorField("error_type") != "invalid_request" {
				t.Fatalf("answer = %d %s, want 400 invalid_request", r.status, r.body)
			}
			if c.message != "" && r.errorField("message") != c.message {
				t.Errorf("message = %v, want %q", r.errorField("message"), c.message)
			}
		})
	}
}

func TestCreateAgent_RefusesAPAT(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	for name, body := range map[string]any{"a valid body": map[string]any{"username": "rev"}, "a body that is not JSON": "not json"} {
		t.Run(name, func(t *testing.T) {
			r := h.callUnchanged(t, http.MethodPost, "/api/v1/user/agents", h.pu, body)
			checkRefusal(t, "POST /user/agents with a PAT", r, http.StatusForbidden, "forbidden",
				"this route needs an API key or the admin token")
		})
	}
}

func TestCreateAgent_RefusesATakenUsername(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	h.seedAgent(h.createUser("bob", identity.RoleUser), "rev")
	h.seedOrg("platform", "platform")
	for _, c := range []struct{ username, taken, message string }{
		{"bob", "a person", "the username is taken"},
		{"rev", "another manager's agent", "the username is taken"},
		{"platform", "the name of an org", "an org has the username as its name"},
		{"alice", "the caller", "the username is taken"},
	} {
		t.Run(c.taken, func(t *testing.T) {
			r := h.callUnchanged(t, http.MethodPost, "/api/v1/user/agents", h.ku, map[string]any{"username": c.username})
			checkRefusal(t, "POST /user/agents", r, http.StatusConflict, "conflict", c.message)
		})
	}
}

func TestCreateAgent_RefusesASixthAgentOfOneManager(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	for i := 1; i <= 5; i++ {
		body := map[string]any{"username": fmt.Sprintf("a%d", i)}
		wantStatus(t, "POST /user/agents", h.createAgent(h.ku, body), http.StatusCreated)
	}
	// A blocked agent still takes one of the five.
	wantStatus(t, "block a3", h.call(http.MethodPost, "/api/v1/users/a3/block", h.admin, nil), http.StatusOK)
	for name, c := range map[string]struct {
		caller string
		body   map[string]any
	}{
		"the manager's key": {h.ku, map[string]any{"username": "a6"}},
		"the admin token":   {h.admin, map[string]any{"username": "a6", "managed_by": "alice"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := h.callUnchanged(t, http.MethodPost, "/api/v1/user/agents", c.caller, c.body)
			if r.status != http.StatusConflict || r.errorField("error_type") != "conflict" {
				t.Fatalf("answer = %d %s, want 409 conflict", r.status, r.body)
			}
			if msg, _ := r.errorField("message").(string); !strings.Contains(msg, "5") {
				t.Errorf("message = %q, want the limit 5 in it", msg)
			}
		})
	}
	if n := h.agentCount(h.alice.ID); n != 5 {
		t.Errorf("alice manages %d agents, want 5", n)
	}
	bobKey, _ := h.seedKey(h.createUser("bob", identity.RoleUser).ID, 0)
	wantStatus(t, "POST /user/agents as bob", h.createAgent("Bearer "+bobKey, map[string]any{"username": "b1"}),
		http.StatusCreated)
	wantStatus(t, "DELETE /users/a1", h.call(http.MethodDelete, "/api/v1/users/a1", h.admin, nil), http.StatusNoContent)
	wantStatus(t, "POST /user/agents after a delete", h.createAgent(h.ku, map[string]any{"username": "a6"}),
		http.StatusCreated)
}

func TestUserObject_ShowsTheKindAndTheManager(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t, withProviders(config.Provider{Name: "github", ClientID: "gh-id", ClientSecret: "gh-secret"}))
	h.seedAgent(h.alice, "rev")
	h.provider.set(newIdentity("dana", "dana@example.com"), nil)
	// listed is the item of GET /users with the username username.
	listed := func(username string) func() map[string]any {
		return func() map[string]any {
			r := h.get("/api/v1/users?include_blocked=true", h.admin)
			items, _ := r.json["items"].([]any)
			for _, it := range items {
				if u, _ := it.(map[string]any); u["username"] == username {
					return u
				}
			}
			return nil
		}
	}
	// answered is the object a request with the admin token answers.
	answered := func(method, path string, body any) func() map[string]any {
		return func() map[string]any { return h.call(method, path, h.admin, body).json }
	}
	// member is the user object inside the answer to a request.
	member := func(r func() response) func() map[string]any {
		return func() map[string]any {
			u, _ := r().json["user"].(map[string]any)
			return u
		}
	}
	name := map[string]any{"full_name": "A name"}
	type row struct {
		route  string
		object func() map[string]any
	}
	for _, kind := range []struct {
		name, kind string
		managedBy  any
		rows       []row
	}{
		{"a person", "person", nil, []row{
			{"POST /users", answered(http.MethodPost, "/api/v1/users", newUserBody("carol"))},
			{"POST /auth/callback", member(func() response { return h.callback(loginBody) })},
			{"GET /users", listed("alice")},
			{"GET /users/:id", answered(http.MethodGet, "/api/v1/users/alice", nil)},
			{"PATCH /users/:id", answered(http.MethodPatch, "/api/v1/users/alice", name)},
			{"POST /users/:id/block", answered(http.MethodPost, "/api/v1/users/alice/block", nil)},
			{"POST /users/:id/unblock", answered(http.MethodPost, "/api/v1/users/alice/unblock", nil)},
			{"POST /users/:id/promote", answered(http.MethodPost, "/api/v1/users/alice/promote", nil)},
			{"POST /users/:id/demote", answered(http.MethodPost, "/api/v1/users/alice/demote", nil)},
			{"GET /user", func() map[string]any { return h.get("/api/v1/user", h.ku).json }},
			{"the caller", member(func() response { return h.get("/api/v1/test/whoami", h.ku) })},
		}},
		{"an agent", "agent", h.alice.ID, []row{
			{"GET /users", listed("rev")},
			{"GET /users/:id", answered(http.MethodGet, "/api/v1/users/rev", nil)},
			{"PATCH /users/:id", answered(http.MethodPatch, "/api/v1/users/rev", name)},
			{"POST /users/:id/block", answered(http.MethodPost, "/api/v1/users/rev/block", nil)},
			{"POST /users/:id/unblock", answered(http.MethodPost, "/api/v1/users/rev/unblock", nil)},
			{"POST /users/:id/demote", answered(http.MethodPost, "/api/v1/users/rev/demote", nil)},
		}},
	} {
		for _, c := range kind.rows {
			t.Run(kind.name+" from "+c.route, func(t *testing.T) {
				u := c.object()
				if u["username"] == nil {
					t.Fatalf("the answer holds no user object: %v", u)
				}
				if managedBy, ok := u["managed_by"]; u["kind"] != kind.kind || !ok || managedBy != kind.managedBy {
					t.Errorf("user = %v, want kind %s and managed_by %v", u, kind.kind, kind.managedBy)
				}
			})
		}
	}
}
