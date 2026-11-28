package identity_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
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
	listed := itemValues(t, h.get("/api/v1/user/agents", h.ku), "username")
	slices.Sort(listed)
	if want := []string{"rev0", "rev1", "rev2"}; !slices.Equal(listed, want) {
		t.Errorf("alice's agents = %v, want %v", listed, want)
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

// agentUsernameRule is the message of the refusal of an agent's username
// that is outside the rule.
const agentUsernameRule = "username must be 1 to 39 of the characters a-z, A-Z, 0-9, '.', '_' and '-', " +
	"start with a letter or a digit, and not have the form of a UUID"

func TestCreateAgent_AcceptsEveryUsernameInsideTheRule(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	for _, username := range []string{"a", "7", "Sec-Review_2.bot", strings.Repeat("a", 39), "2c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6"} {
		wantStatus(t, "POST /user/agents "+username, h.createAgent(h.ku, map[string]any{"username": username}),
			http.StatusCreated)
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
		{"a blank username", h.ku, map[string]any{"username": " "}, agentUsernameRule},
		{"a username with a space", h.ku, map[string]any{"username": "sec review"}, agentUsernameRule},
		{"a username with a control character", h.ku, map[string]any{"username": "sec\nreview"}, agentUsernameRule},
		{"a username with a letter outside ASCII", h.ku, map[string]any{"username": "prüfer"}, agentUsernameRule},
		{"a username in the form of an e-mail", h.ku, map[string]any{"username": "rev@example.com"}, agentUsernameRule},
		{"a username with a slash", h.ku, map[string]any{"username": "sec/review"}, agentUsernameRule},
		{"a username that starts with a hyphen", h.ku, map[string]any{"username": "-rev"}, agentUsernameRule},
		{"a username that starts with a dot", h.ku, map[string]any{"username": ".rev"}, agentUsernameRule},
		{"a username of 40 characters", h.ku, map[string]any{"username": strings.Repeat("a", 40)}, agentUsernameRule},
		{"a username in the form of a UUID", h.ku, map[string]any{"username": "2c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6f"},
			agentUsernameRule},
		{"the admin token giving a username outside the rule", h.admin,
			map[string]any{"username": "sec review", "managed_by": "alice"}, agentUsernameRule},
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
	wantStatus(t, "DELETE /user/agents/a1", h.call(http.MethodDelete, "/api/v1/user/agents/a1", h.ku, nil),
		http.StatusNoContent)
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

// agentFamily are the routes under /user/agents, each with a body it
// accepts; :username stands for the agent a request names.
var agentFamily = []struct {
	method, path string
	body         any
}{
	{http.MethodPost, "/user/agents", map[string]any{"username": "another"}},
	{http.MethodGet, "/user/agents", nil},
	{http.MethodGet, "/user/agents/:username", nil},
	{http.MethodDelete, "/user/agents/:username", nil},
	{http.MethodPost, "/user/agents/:username/tokens", tokenBody(nil)},
	{http.MethodGet, "/user/agents/:username/tokens", nil},
	{http.MethodDelete, "/user/agents/:username/tokens/:token_id", nil},
}

// agentPath is the path of a route of agentFamily for the agent username.
func agentPath(pattern, username string) string {
	return "/api/v1" + strings.ReplaceAll(pattern, ":username", username)
}

// agentTokenPath is agentPath for a route that may name a token as well.
func agentTokenPath(pattern, username, tokenID string) string {
	return strings.ReplaceAll(agentPath(pattern, username), ":token_id", tokenID)
}

func TestListAgents_AnswersTheCallersAgentsNewestFirst(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	bob, carol := h.createUser("bob", identity.RoleUser), h.createUser("carol", identity.RoleUser)
	h.seedAgent(bob, "bobs")
	var agents []identity.User
	for _, username := range []string{"oldest", "middle", "newest"} {
		h.advance(time.Hour)
		agents = append(agents, h.seedAgent(h.alice, username))
	}
	// A blocked agent stays in its manager's list.
	h.setStatus(agents[1].ID, identity.StatusBlocked)
	agents[1].Status = identity.StatusBlocked
	want := asJSON(t, []identity.User{agents[2], agents[1], agents[0]})
	r := wantStatus(t, "GET /user/agents", h.get("/api/v1/user/agents", h.ku), http.StatusOK)
	items := r.json["items"]
	if !reflect.DeepEqual(items, want) {
		t.Errorf("items = %v, want %v", items, want)
	}
	usernames, requests := h.walkBy("/api/v1/user/agents", h.ku, 2, "username")
	if !slices.Equal(usernames, []string{"newest", "middle", "oldest"}) || requests != 2 {
		t.Errorf("pages of 2 = %v in %d requests, want newest, middle, oldest in 2", usernames, requests)
	}
	carolKey, _ := h.seedKey(carol.ID, 0)
	r = wantStatus(t, "GET /user/agents as carol", h.get("/api/v1/user/agents", "Bearer "+carolKey), http.StatusOK)
	if items, ok := r.json["items"].([]any); !ok || len(items) != 0 {
		t.Errorf("carol's agents = %s, want an empty list", r.body)
	}
}

func TestGetAgent_AnswersTheAgentActiveOrBlocked(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	created := wantStatus(t, "POST /user/agents",
		h.createAgent(h.ku, map[string]any{"username": "sec-review", "full_name": "Security review"}), http.StatusCreated)
	r := wantStatus(t, "GET /user/agents/sec-review", h.get("/api/v1/user/agents/sec-review", h.ku), http.StatusOK)
	if !reflect.DeepEqual(r.json, created.json) {
		t.Errorf("agent = %v, want the created one %v", r.json, created.json)
	}
	wantStatus(t, "block", h.call(http.MethodPost, "/api/v1/users/sec-review/block", h.admin, nil), http.StatusOK)
	r = wantStatus(t, "GET of a blocked agent", h.get("/api/v1/user/agents/sec-review", h.ku), http.StatusOK)
	if r.json["status"] != identity.StatusBlocked || r.json["id"] != created.json["id"] {
		t.Errorf("agent = %s, want the created one with the status blocked", r.body)
	}
}

func TestAgentRoutes_AnswerEveryUsernameThatIsNoAgentOfTheCallerAlike(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	rev := h.seedAgent(h.createUser("bob", identity.RoleUser), "rev")
	// A token route is addressed at a token rev really has.
	_, revs := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}})
	for _, route := range agentFamily {
		if !strings.Contains(route.path, ":username") {
			continue
		}
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			var bodies []string
			for _, username := range []string{"nobody", "bob", "rev"} {
				r := h.callUnchanged(t, route.method, agentTokenPath(route.path, username, revs.TokenID), h.ku, route.body)
				checkRefusal(t, username, r, http.StatusNotFound, "not_found", "agent not found")
				bodies = append(bodies, string(r.body))
			}
			if bodies[0] != bodies[1] || bodies[0] != bodies[2] {
				t.Errorf("answers = %q, want the three the same", bodies)
			}
		})
	}
}

func TestDeleteAgent_DeletesTheAgentWithItsTokensAfterItsRemovers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		err  error
	}{
		{"the removers succeed", nil},
		{"a remover fails", errors.New("remover failed")},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newTeamHub(t)
			rev, rev2 := h.seedAgent(h.alice, "rev"), h.seedAgent(h.alice, "rev2")
			token, _ := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}})
			h.seedPAT(identity.PATSpec{UserID: rev.ID, Name: "second", Permissions: []string{"changes:approve"}})
			var calls []string
			h.svc.RegisterUserRemover(func(ctx context.Context, tx *sql.Tx, id string) error {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ?`, id).Scan(&n); err != nil {
					return err
				}
				calls = append(calls, fmt.Sprintf("%s, stored %d times", id, n))
				return c.err
			})
			before := h.snapshot()
			r := h.call(http.MethodDelete, "/api/v1/user/agents/rev", h.ku, nil)
			if want := []string{rev.ID + ", stored 1 times"}; !slices.Equal(calls, want) {
				t.Errorf("remover calls = %v, want %v", calls, want)
			}
			whoami := h.whoamiStatus(token)
			if c.err != nil {
				checkRefusal(t, "DELETE /user/agents/rev", r, http.StatusInternalServerError, "internal", "internal error")
				if h.snapshot() != before || whoami != http.StatusOK {
					t.Errorf("the store changed, or the agent's token answers %d, want 200", whoami)
				}
				return
			}
			if r.status != http.StatusNoContent || len(r.body) != 0 {
				t.Errorf("DELETE /user/agents/rev = %d %s, want 204 without a body", r.status, r.body)
			}
			if n := h.count(`SELECT count(*) FROM users WHERE username = 'rev'`) + h.tokenCount(rev.ID); n != 0 {
				t.Errorf("%d rows of the agent and its tokens are left, want none", n)
			}
			if whoami != http.StatusUnauthorized {
				t.Errorf("a token of the deleted agent answers %d, want 401", whoami)
			}
			if !reflect.DeepEqual(h.storedUser(h.alice.ID), h.alice) || !reflect.DeepEqual(h.storedUser(rev2.ID), rev2) {
				t.Errorf("the manager or the manager's other agent changed")
			}
			checkRefusal(t, "GET after the delete", h.get("/api/v1/user/agents/rev", h.ku),
				http.StatusNotFound, "not_found", "agent not found")
		})
	}
}

func TestAgentRoutes_RefuseAPAT(t *testing.T) {
	t.Parallel()
	const message = "this route needs an API key or the admin token"
	h := newTeamHub(t)
	rev := h.seedAgent(h.alice, "rev")
	alices, _ := h.seedPAT(identity.PATSpec{UserID: h.alice.ID, Permissions: identity.RegisteredScopes()})
	revs, revsRec := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"users:read", "changes:approve"}})
	for _, route := range agentFamily {
		bodies := map[string]any{"": route.body}
		if route.method == http.MethodPost {
			bodies = map[string]any{" with a valid body": route.body, " with a body that is not JSON": "not json"}
		}
		for _, credential := range []struct{ name, token string }{
			{"a PAT of the manager holding every scope", alices}, {"a token of the agent", revs},
		} {
			for _, username := range []string{"rev", "nobody"} {
				for bodyName, body := range bodies {
					path := agentTokenPath(route.path, username, revsRec.TokenID)
					name := fmt.Sprintf("%s %s%s by %s", route.method, path, bodyName, credential.name)
					t.Run(name, func(t *testing.T) {
						r := h.callUnchanged(t, route.method, path, "Bearer "+credential.token, body)
						checkRefusal(t, "answer", r, http.StatusForbidden, "forbidden", message)
					})
				}
			}
		}
	}
	// A user's PAT shares the idempotency records of the user's API key, and
	// must not be answered what the key's request was.
	for _, replay := range []struct {
		name, path string
		body       any
	}{
		{"a replay of the create the manager's API key sent", "/api/v1/user/agents", map[string]any{"username": "rev2"}},
		{"a replay of the mint the manager's API key sent", "/api/v1/user/agents/rev/tokens", tokenBody(nil)},
	} {
		t.Run(replay.name, func(t *testing.T) {
			header := http.Header{"Authorization": {h.ku}, "Idempotency-Key": {"k1"}}
			wantStatus(t, "POST "+replay.path, h.do(http.MethodPost, replay.path, replay.body, header), http.StatusCreated)
			header.Set("Authorization", "Bearer "+alices)
			before := h.snapshot()
			r := h.do(http.MethodPost, replay.path, replay.body, header)
			checkRefusal(t, "answer", r, http.StatusForbidden, "forbidden", message)
			if h.snapshot() != before {
				t.Errorf("the replay changed the store")
			}
		})
	}
}

func TestAgentRoutes_RefuseAnAPIKeyOfAnAgent(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	rev := h.seedAgent(h.alice, "rev")
	_, token := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}})
	// No route issues an agent an API key. Should one ever exist, it must
	// not make the agent a manager.
	key, _ := h.seedKey(rev.ID, 30)
	for _, route := range agentFamily {
		path := agentTokenPath(route.path, "rev", token.TokenID)
		t.Run(route.method+" "+path, func(t *testing.T) {
			r := h.callUnchanged(t, route.method, path, "Bearer "+key, route.body)
			checkRefusal(t, "answer", r, http.StatusForbidden, "forbidden", "this route needs an API key or the admin token")
		})
	}
}

func TestAgentRoutes_TheAdminTokenReadsAndDeletesAnyAgent(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	rev := h.seedAgent(h.createUser("bob", identity.RoleUser), "rev")
	r := wantStatus(t, "GET /user/agents/rev", h.get("/api/v1/user/agents/rev", h.admin), http.StatusOK)
	if want := asJSON(t, rev); !reflect.DeepEqual(any(r.json), want) {
		t.Errorf("agent = %v, want bob's agent %v", r.json, want)
	}
	for _, c := range []struct{ method, username string }{
		{http.MethodGet, "bob"}, {http.MethodGet, "nobody"}, {http.MethodDelete, "bob"}, {http.MethodDelete, "nobody"},
	} {
		r := h.callUnchanged(t, c.method, "/api/v1/user/agents/"+c.username, h.admin, nil)
		checkRefusal(t, c.method+" /user/agents/"+c.username, r, http.StatusNotFound, "not_found", "agent not found")
	}
	checkRefusal(t, "GET /user/agents", h.callUnchanged(t, http.MethodGet, "/api/v1/user/agents", h.admin, nil),
		http.StatusForbidden, "forbidden", "this route needs a user")
	r = h.call(http.MethodDelete, "/api/v1/user/agents/rev", h.admin, nil)
	if r.status != http.StatusNoContent || h.count(`SELECT count(*) FROM users WHERE id = ?`, rev.ID) != 0 {
		t.Errorf("DELETE /user/agents/rev = %d %s, want 204 and the agent gone", r.status, r.body)
	}
}

func TestAdminUserRoutes_TreatAnAgentAsAnyUser(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	rev := h.seedAgent(h.alice, "rev")
	_, kept := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}})
	cut, cutRec := h.seedPAT(identity.PATSpec{UserID: rev.ID, Name: "cut", Permissions: []string{"changes:approve"}})
	var removed []string
	h.svc.RegisterUserRemover(func(_ context.Context, _ *sql.Tx, id string) error {
		removed = append(removed, id)
		return nil
	})
	admin := func(method, path string, body any) response {
		t.Helper()
		return wantStatus(t, method+" "+path, h.call(method, "/api/v1"+path, h.admin, body), http.StatusOK)
	}

	listed := itemValues(t, admin(http.MethodGet, "/users", nil), "username")
	slices.Sort(listed)
	if want := []string{"alice", "rev", "root"}; !slices.Equal(listed, want) {
		t.Errorf("GET /users = %v, want %v", listed, want)
	}
	for _, selector := range []string{"rev", rev.ID} {
		if r := admin(http.MethodGet, "/users/"+selector, nil); !reflect.DeepEqual(any(r.json), asJSON(t, rev)) {
			t.Errorf("GET /users/%s = %v, want the agent %v", selector, r.json, rev)
		}
	}
	admin(http.MethodPatch, "/users/rev", map[string]any{"full_name": "R"})
	if got := h.storedUser(rev.ID).FullName; got != "R" {
		t.Errorf("full name after PATCH = %q, want R", got)
	}
	for _, c := range []struct{ route, status string }{{"block", identity.StatusBlocked}, {"unblock", identity.StatusActive}} {
		r := admin(http.MethodPost, "/users/rev/"+c.route, nil)
		if got := h.storedUser(rev.ID).Status; got != c.status || r.json["status"] != c.status {
			t.Errorf("status after %s = %q, answered %v, want %s", c.route, got, r.json["status"], c.status)
		}
	}
	// An agent has the role user already, so a demotion writes nothing.
	r := wantStatus(t, "demote", h.callUnchanged(t, http.MethodPost, "/api/v1/users/rev/demote", h.admin, nil), http.StatusOK)
	if stored := asJSON(t, h.storedUser(rev.ID)); !reflect.DeepEqual(any(r.json), stored) {
		t.Errorf("demote = %v, want the stored agent %v", r.json, stored)
	}

	tokens := itemValues(t, admin(http.MethodGet, "/users/rev/tokens", nil), "token_id")
	slices.Sort(tokens)
	if want := slices.Sorted(slices.Values([]string{kept.TokenID, cutRec.TokenID})); !slices.Equal(tokens, want) {
		t.Errorf("GET /users/rev/tokens = %v, want %v", tokens, want)
	}
	r = admin(http.MethodDelete, "/users/rev/tokens/"+cutRec.TokenID, nil)
	if r.json["revoked_at"] == nil || h.whoamiStatus(cut) != http.StatusUnauthorized {
		t.Errorf("revoked token = %s, answering %d; want a revoked_at and 401", r.body, h.whoamiStatus(cut))
	}

	if len(removed) != 0 {
		t.Fatalf("remover calls before the delete = %v, want none", removed)
	}
	r = h.call(http.MethodDelete, "/api/v1/users/rev", h.admin, nil)
	if r.status != http.StatusNoContent || len(r.body) != 0 {
		t.Errorf("DELETE /users/rev = %d %s, want 204 without a body", r.status, r.body)
	}
	if n := h.count(`SELECT count(*) FROM users WHERE id = ?`, rev.ID) + h.tokenCount(rev.ID); n != 0 {
		t.Errorf("%d rows of the agent and its tokens are left, want none", n)
	}
	if !slices.Equal(removed, []string{rev.ID}) {
		t.Errorf("remover calls = %v, want one with the agent's id %s", removed, rev.ID)
	}
	if !reflect.DeepEqual(h.storedUser(h.alice.ID), h.alice) {
		t.Errorf("the manager changed with the delete of the agent")
	}
}

func TestPromote_RefusesAnAgent(t *testing.T) {
	t.Parallel()
	h := newTeamHub(t)
	rev := h.seedAgent(h.alice, "rev")
	r := h.callUnchanged(t, http.MethodPost, "/api/v1/users/rev/promote", h.admin, nil)
	checkRefusal(t, "POST /users/rev/promote", r, http.StatusConflict, "conflict", "an agent cannot have the role admin")
	if role := h.storedUser(rev.ID).Role; role != identity.RoleUser {
		t.Errorf("the agent's role = %q, want user", role)
	}
}

func TestDeleteUser_DeletesTheAgentsTheUserManagesAfterTheirRemovers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		fails bool
	}{
		{"the removers succeed", false},
		{"a remover fails for one of the agents", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newTeamHub(t)
			bob := h.createUser("bob", identity.RoleUser)
			rev, rev2, rev3 := h.seedAgent(h.alice, "rev"), h.seedAgent(h.alice, "rev2"), h.seedAgent(bob, "rev3")
			token, _ := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}})
			h.seedPAT(identity.PATSpec{UserID: rev2.ID, Permissions: []string{"changes:approve"}})
			bobs, _ := h.seedPAT(identity.PATSpec{UserID: rev3.ID, Permissions: []string{"git:read"}})
			var calls []string
			stillStored := true
			h.svc.RegisterUserRemover(func(ctx context.Context, tx *sql.Tx, id string) error {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ?`, id).Scan(&n); err != nil {
					return err
				}
				stillStored = stillStored && n == 1
				calls = append(calls, id)
				if c.fails && id == rev2.ID {
					return errors.New("remover failed")
				}
				return nil
			})
			before := h.snapshot()
			r := h.call(http.MethodDelete, "/api/v1/users/alice", h.admin, nil)
			whoami := h.whoamiStatus(token)
			if !stillStored {
				t.Errorf("a remover ran after its user was deleted")
			}
			if c.fails {
				checkRefusal(t, "DELETE /users/alice", r, http.StatusInternalServerError, "internal", "internal error")
				if !slices.Contains(calls, rev2.ID) || slices.Contains(calls, h.alice.ID) {
					t.Errorf("remover calls = %v, want the failing one of %s and none for the manager", calls, rev2.ID)
				}
				if h.snapshot() != before || whoami != http.StatusOK {
					t.Errorf("the store changed, or the agent's token answers %d, want 200", whoami)
				}
				return
			}
			if r.status != http.StatusNoContent || len(r.body) != 0 {
				t.Fatalf("DELETE /users/alice = %d %s, want 204 without a body", r.status, r.body)
			}
			// Each agent is removed before the manager it refers to.
			if n := len(calls); n != 3 || calls[n-1] != h.alice.ID || !slices.Contains(calls, rev.ID) || !slices.Contains(calls, rev2.ID) {
				t.Errorf("remover calls = %v, want the agents %s and %s, then the manager %s", calls, rev.ID, rev2.ID, h.alice.ID)
			}
			left := h.count(`SELECT count(*) FROM users WHERE id IN (?, ?, ?) OR managed_by = ?`, h.alice.ID, rev.ID, rev2.ID, h.alice.ID) +
				h.tokenCount(h.alice.ID) + h.tokenCount(rev.ID) + h.tokenCount(rev2.ID)
			if left != 0 {
				t.Errorf("%d rows of the manager, its agents and their tokens are left, want none", left)
			}
			if whoami != http.StatusUnauthorized {
				t.Errorf("a token of a deleted agent answers %d, want 401", whoami)
			}
			if !reflect.DeepEqual(h.storedUser(bob.ID), bob) || !reflect.DeepEqual(h.storedUser(rev3.ID), rev3) ||
				h.whoamiStatus(bobs) != http.StatusOK {
				t.Errorf("another manager or its agent changed, or the agent's token stopped answering")
			}
		})
	}
}
