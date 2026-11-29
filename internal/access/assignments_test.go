package access_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
)

// assignHub is a real hub on a clock that stands still, with alice, who owns
// the repositories acme, with its task fork acme--t, and beta and the
// archived old, all in the org team; carol, a member of team; and bob, who
// has no level on any of them. Each has an API key.
type assignHub struct {
	*accessHub
	clock                      *hubtest.JobClock
	alice, bob, carol          string
	aliceKey, bobKey, carolKey string
}

func startAssignHub(t *testing.T) *assignHub {
	t.Helper()
	h := &assignHub{accessHub: &accessHub{}, clock: newTestClock()}
	h.Hub = hubtest.StartWith(t, hubtest.Config{Now: h.clock.Now})
	h.alice, h.bob, h.carol = h.CreateUser(t, "alice"), h.CreateUser(t, "bob"), h.CreateUser(t, "carol")
	h.aliceKey, h.bobKey, h.carolKey = h.IssueKey(t, h.alice), h.IssueKey(t, h.bob), h.IssueKey(t, h.carol)
	org := h.CreateOrg(t, "team")
	h.AddMember(t, org, h.carol)
	seed(t, h.Store,
		repo("acme", h.alice, org, access.StatusReady), fork("acme--t", h.alice, org, "acme"),
		repo("beta", h.alice, org, access.StatusReady), repo("old", h.alice, org, access.StatusArchived))
	return h
}

// assignment is the object the assignment routes answer.
type assignment struct {
	Username   string  `json:"username"`
	UserID     string  `json:"user_id"`
	AssignedBy *string `json:"assigned_by"`
	CreatedAt  string  `json:"created_at"`
}

// assignmentPage is a page of the list of a workspace's assignments.
type assignmentPage struct {
	Items      []assignment `json:"items"`
	NextCursor *string      `json:"next_cursor"`
}

func (p assignmentPage) usernames() []string {
	names := []string{}
	for _, item := range p.Items {
		names = append(names, item.Username)
	}
	return names
}

// agentsOf is the path of the assignments of the workspace slug, and agentOn
// that of the assignment of username to it.
func agentsOf(slug string) string { return "/workspaces/" + slug + "/agents" }

func agentOn(slug, username string) string { return agentsOf(slug) + "/" + username }

// refused reports whether a is the refusal status of the type errorType.
func refused(t *testing.T, a answer, status int, errorType string) bool {
	t.Helper()
	return a.status == status && decode(t, a).Error.ErrorType == errorType
}

// list answers GET path to the credential, with the page when the answer is
// 200.
func (h *assignHub) list(t *testing.T, path, credential string) (assignmentPage, answer) {
	t.Helper()
	a := h.call(t, http.MethodGet, path, credential, nil)
	var page assignmentPage
	if a.status == http.StatusOK {
		if err := json.Unmarshal(a.body, &page); err != nil {
			t.Fatalf("GET %s answered %s: %v", path, a.body, err)
		}
	}
	return page, a
}

// rows returns every stored assignment, in order.
func (h *assignHub) rows(t *testing.T) []string {
	t.Helper()
	rows, err := h.Store.Main().Query(`
SELECT workspace_slug, user_id, coalesce(assigned_by, 'admin'), created_at
FROM workspace_agent_assignments ORDER BY workspace_slug, user_id`)
	if err != nil {
		t.Fatalf("read the assignments: %v", err)
	}
	defer rows.Close()
	got := []string{}
	for rows.Next() {
		var slug, user, by string
		var created int64
		if err := rows.Scan(&slug, &user, &by, &created); err != nil {
			t.Fatalf("read an assignment: %v", err)
		}
		got = append(got, fmt.Sprint(slug, " ", user, " ", by, " ", created))
	}
	return got
}

// events returns the events of types the credential reads in the event log,
// oldest first, each as eventLine writes it.
func (h *assignHub) events(t *testing.T, credential, types string) []string {
	t.Helper()
	a := h.call(t, http.MethodGet, "/events/log?after=0&types="+types, credential, nil)
	var page struct {
		Items []struct {
			Type         string  `json:"type"`
			Workspace    *string `json:"workspace"`
			ActorType    string  `json:"actor_type"`
			ActorID      *string `json:"actor_id"`
			ResourceType string  `json:"resource_type"`
			ResourceID   string  `json:"resource_id"`
			Metadata     struct {
				Agent   string `json:"agent"`
				AgentID string `json:"agent_id"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if a.status != http.StatusOK || json.Unmarshal(a.body, &page) != nil {
		t.Fatalf("the event log of %s = %d %s, want 200 with a list", types, a.status, a.body)
	}
	lines := []string{}
	for _, ev := range page.Items {
		var workspace, actor string
		if ev.Workspace != nil {
			workspace = *ev.Workspace
		}
		if ev.ActorID != nil {
			actor = *ev.ActorID
		}
		lines = append(lines, eventLine(ev.Type, workspace, ev.ActorType, actor, ev.ResourceType, ev.ResourceID, ev.Metadata.Agent, ev.Metadata.AgentID))
	}
	return lines
}

// eventLine is an event of an assignment in one line: its type, workspace,
// actor ("" for no actor id), resource and agent.
func eventLine(members ...string) string { return strings.Join(members, " | ") }

func TestAssign_StoresAnAgentOnceAndAnswersTheStoredAssignmentAfterwards(t *testing.T) {
	t.Parallel()
	h := startAssignHub(t)
	rev, own, idle := h.CreateAgent(t, h.bob, "rev"), h.CreateAgent(t, h.alice, "own"), h.CreateAgent(t, h.bob, "idle")
	if a := h.call(t, http.MethodPost, "/users/idle/block", h.Token, nil); a.status >= 300 {
		t.Fatalf("block an agent = %d %s", a.status, a.body)
	}
	for _, tt := range []struct {
		name, slug, username, id string
		first, again             string // the credentials of the first request and of the repeated one
		by                       *string
	}{
		{"an agent of another manager", "acme", "rev", rev, h.aliceKey, h.Token, &h.alice},
		{"an agent of the caller", "acme", "own", own, h.aliceKey, h.aliceKey, &h.alice},
		{"the admin token", "beta", "rev", rev, h.Token, h.aliceKey, nil},
		{"a blocked agent", "acme", "idle", idle, h.aliceKey, h.Token, &h.alice},
	} {
		want := assignment{tt.username, tt.id, tt.by, timefmt.Format(h.clock.Now())}
		first := h.call(t, http.MethodPut, agentOn(tt.slug, tt.username), tt.first, nil)
		var got assignment
		if first.status != http.StatusCreated || json.Unmarshal(first.body, &got) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the assignment = %d %s, want 201 with %+v", tt.name, first.status, first.body, want)
		}
		h.clock.Advance(time.Hour)
		again := h.call(t, http.MethodPut, agentOn(tt.slug, tt.username), tt.again, nil)
		if again.status != http.StatusOK || !bytes.Equal(again.body, first.body) {
			t.Errorf("%s: the repeated assignment = %d %s, want 200 with the first answer, %s", tt.name, again.status, again.body, first.body)
		}
	}
	if rows := h.rows(t); len(rows) != 4 {
		t.Errorf("the stored assignments = %v, want one for each of the four", rows)
	}
	if events := h.events(t, h.aliceKey, "parley.workspace.agent_assign"); len(events) != 4 {
		t.Errorf("the events of the assignments = %v, want one for each first assignment", events)
	}
}

func TestAssignmentRoutes_RefuseWithoutChangingAnything(t *testing.T) {
	t.Parallel()
	h := startAssignHub(t)
	rev, far, amy := h.CreateAgent(t, h.bob, "rev"), h.CreateAgent(t, h.bob, "far"), h.CreateAgent(t, h.bob, "amy")
	h.AssignAgent(t, "acme", rev, h.alice)
	h.AssignAgent(t, "beta", far, h.alice)
	h.AssignAgent(t, "old", amy, h.alice)
	// The agent's token holds every scope a token of an agent may hold.
	agent := h.IssuePAT(t, identity.PATSpec{UserID: rev, Permissions: []string{
		"workspaces:read", "git:read", "changes:read", "audit:read", "sessions:read", "changes:approve"}})
	reader := h.IssuePAT(t, identity.PATSpec{UserID: h.alice, Permissions: []string{"workspaces:read"}})
	bound := h.IssuePAT(t, identity.PATSpec{UserID: h.alice, Permissions: []string{"workspaces:write", "workspaces:read"}, Workspace: "acme"})
	before := h.rows(t)

	const put, get, del = http.MethodPut, http.MethodGet, http.MethodDelete
	const noAgent, noAssignment = "agent not found", "assignment not found"
	answers := map[string][]byte{}
	for _, tt := range []struct {
		name, method, path, credential string
		status                         int
		errorType, message             string
	}{
		{"assigning a username nobody has", put, agentOn("acme", "nobody"), h.aliceKey, 404, "not_found", noAgent},
		{"assigning a person", put, agentOn("acme", "bob"), h.aliceKey, 404, "not_found", noAgent},
		{"assigning the caller", put, agentOn("acme", "alice"), h.aliceKey, 404, "not_found", noAgent},
		{"assigning on a task fork", put, agentOn("acme--t", "rev"), h.aliceKey, 400, "invalid_request", ""},
		{"listing a task fork", get, agentsOf("acme--t"), h.aliceKey, 400, "invalid_request", ""},
		{"removing on a task fork", del, agentOn("acme--t", "rev"), h.aliceKey, 400, "invalid_request", ""},
		{"assigning an agent on an archived workspace", put, agentOn("old", "rev"), h.aliceKey, 409, "workspace_archived", ""},
		{"assigning its agent again on an archived workspace", put, agentOn("old", "amy"), h.aliceKey, 409, "workspace_archived", ""},
		{"assigning a person on an archived workspace", put, agentOn("old", "bob"), h.aliceKey, 409, "workspace_archived", ""},
		{"assigning nobody on an archived workspace", put, agentOn("old", "nobody"), h.aliceKey, 409, "workspace_archived", ""},
		{"removing an agent assigned elsewhere", del, agentOn("acme", "far"), h.aliceKey, 404, "not_found", noAssignment},
		{"removing a person", del, agentOn("acme", "bob"), h.aliceKey, 404, "not_found", noAssignment},
		{"removing a username nobody has", del, agentOn("acme", "nobody"), h.aliceKey, 404, "not_found", noAssignment},
		{"a bound token assigning", put, agentOn("acme", "far"), bound, 403, "token_bound", ""},
		{"a bound token removing", del, agentOn("acme", "rev"), bound, 403, "token_bound", ""},
		{"a bound token outside its binding", put, agentOn("beta", "rev"), bound, 404, "not_found", ""},
		{"an org member assigning", put, agentOn("acme", "far"), h.carolKey, 403, "forbidden", ""},
		{"an org member removing", del, agentOn("acme", "rev"), h.carolKey, 403, "forbidden", ""},
		{"an assigned agent assigning", put, agentOn("acme", "far"), agent, 403, "insufficient_scope", ""},
		{"an assigned agent removing", del, agentOn("acme", "rev"), agent, 403, "insufficient_scope", ""},
		{"a token without the write scope assigning", put, agentOn("acme", "far"), reader, 403, "insufficient_scope", ""},
		{"a token without the write scope removing", del, agentOn("acme", "rev"), reader, 403, "insufficient_scope", ""},
		{"a token without the write scope assigning on no workspace", put, agentOn("nope", "far"), reader, 403, "insufficient_scope", ""},
		{"a token without the write scope removing on no workspace", del, agentOn("nope", "rev"), reader, 403, "insufficient_scope", ""},
		{"an outsider assigning", put, agentOn("acme", "far"), h.bobKey, 404, "not_found", "workspace not found"},
		{"an outsider assigning on no workspace", put, agentOn("nope", "far"), h.bobKey, 404, "not_found", "workspace not found"},
		{"an outsider removing", del, agentOn("acme", "rev"), h.bobKey, 404, "not_found", "workspace not found"},
		{"an outsider removing on no workspace", del, agentOn("nope", "rev"), h.bobKey, 404, "not_found", "workspace not found"},
	} {
		a := h.call(t, tt.method, tt.path, tt.credential, nil)
		if !refused(t, a, tt.status, tt.errorType) {
			t.Errorf("%s: %s %s = %d %s, want %d %s", tt.name, tt.method, tt.path, a.status, a.body, tt.status, tt.errorType)
			continue
		}
		if tt.message == "" {
			continue
		}
		// The refusals that share a message are one answer, to the byte, so
		// that none of them tells which of its cases it is.
		if got := decode(t, a).Error.Message; got != tt.message {
			t.Errorf("%s: the message = %q, want %q", tt.name, got, tt.message)
		}
		if first, ok := answers[tt.message]; ok && !bytes.Equal(first, a.body) {
			t.Errorf("%s: the answer = %s, want the bytes of the others with its message, %s", tt.name, a.body, first)
		}
		answers[tt.message] = a.body
	}
	if after := h.rows(t); !slices.Equal(after, before) {
		t.Errorf("the assignments after the refusals = %v, want them unchanged, %v", after, before)
	}
	if events := h.events(t, h.aliceKey, "parley.workspace.agent_*"); len(events) != 0 {
		t.Errorf("the refusals wrote the events %v, want none", events)
	}
}

func TestAssign_HoldsAWorkspaceToTwentyAgents(t *testing.T) {
	t.Parallel()
	h := startAssignHub(t)
	// A manager has room for five agents, so twenty-one take five managers.
	var manager string
	for i := range 21 {
		if i%5 == 0 {
			manager = h.CreateUser(t, fmt.Sprintf("manager%d", i/5))
		}
		id := h.CreateAgent(t, manager, fmt.Sprintf("agent%02d", i))
		if i < 20 {
			h.AssignAgent(t, "acme", id, h.alice)
		}
	}
	put := func(slug, username string) answer {
		return h.call(t, http.MethodPut, agentOn(slug, username), h.aliceKey, nil)
	}
	if a := put("acme", "agent20"); !refused(t, a, http.StatusConflict, "conflict") || !strings.Contains(decode(t, a).Error.Message, "20") {
		t.Errorf("the twenty-first agent = %d %s, want 409 conflict naming the limit of 20", a.status, a.body)
	}
	if rows := h.rows(t); len(rows) != 20 {
		t.Errorf("the workspace has %d assignments after the refusal, want 20", len(rows))
	}
	if a := put("acme", "agent00"); a.status != http.StatusOK {
		t.Errorf("an agent already assigned to the full workspace = %d %s, want 200", a.status, a.body)
	}
	if a := put("beta", "agent20"); a.status != http.StatusCreated {
		t.Errorf("the agent on another workspace = %d %s, want 201: the limit is per workspace", a.status, a.body)
	}
	if a := h.call(t, http.MethodDelete, agentOn("acme", "agent00"), h.aliceKey, nil); a.status != http.StatusNoContent {
		t.Fatalf("remove one of the twenty = %d %s, want 204", a.status, a.body)
	}
	if a := put("acme", "agent20"); a.status != http.StatusCreated {
		t.Errorf("the twenty-first agent after one was removed = %d %s, want 201", a.status, a.body)
	}
}

func TestAssignments_AreListedByUsernameToWhoeverReadsTheWorkspace(t *testing.T) {
	t.Parallel()
	h := startAssignHub(t)
	stored := map[string]assignment{}
	var rev string
	for _, name := range []string{"zed", "amy", "rev"} {
		rev = h.CreateAgent(t, h.alice, name)
		a := h.call(t, http.MethodPut, agentOn("acme", name), h.aliceKey, nil)
		var got assignment
		if a.status != http.StatusCreated || json.Unmarshal(a.body, &got) != nil {
			t.Fatalf("assign %s = %d %s, want 201", name, a.status, a.body)
		}
		stored[name] = got
	}
	h.AssignAgent(t, "old", rev, h.alice)
	want := []assignment{stored["amy"], stored["rev"], stored["zed"]}
	for _, tt := range []struct{ name, credential string }{
		{"the owner", h.aliceKey},
		{"an org member", h.carolKey},
		{"the admin token", h.Token},
		{"an assigned agent", h.IssuePAT(t, identity.PATSpec{UserID: rev, Permissions: []string{"workspaces:read"}})},
		{"a token bound to the workspace", h.IssuePAT(t, identity.PATSpec{UserID: h.alice, Permissions: []string{"workspaces:write", "workspaces:read"}, Workspace: "acme"})},
	} {
		if page, a := h.list(t, agentsOf("acme"), tt.credential); a.status != http.StatusOK || !reflect.DeepEqual(page.Items, want) || page.NextCursor != nil {
			t.Errorf("%s lists %d %s, want 200 with what the assignments answered, by username: %+v", tt.name, a.status, a.body, want)
		}
	}

	first, a := h.list(t, agentsOf("acme")+"?limit=2", h.aliceKey)
	if !slices.Equal(first.usernames(), []string{"amy", "rev"}) || first.NextCursor == nil {
		t.Fatalf("the first page of two = %d %s, want amy and rev and a cursor", a.status, a.body)
	}
	rest, a := h.list(t, agentsOf("acme")+"?limit=2&cursor="+url.QueryEscape(*first.NextCursor), h.aliceKey)
	if !slices.Equal(rest.usernames(), []string{"zed"}) || rest.NextCursor != nil {
		t.Errorf("the second page of two = %d %s, want zed and no cursor", a.status, a.body)
	}
	if page, a := h.list(t, agentsOf("beta"), h.aliceKey); a.status != http.StatusOK || page.Items == nil || len(page.Items) != 0 {
		t.Errorf("the list of a workspace without assignments = %d %s, want 200 with an empty items list", a.status, a.body)
	}
	if page, a := h.list(t, agentsOf("old"), h.aliceKey); !slices.Equal(page.usernames(), []string{"rev"}) {
		t.Errorf("the list of an archived workspace = %d %s, want 200 with rev", a.status, a.body)
	}
	if _, a := h.list(t, agentsOf("acme"), h.bobKey); !refused(t, a, http.StatusNotFound, "not_found") {
		t.Errorf("the list for a caller with no level = %d %s, want 404 not_found", a.status, a.body)
	}
	noRead := h.IssuePAT(t, identity.PATSpec{UserID: h.alice, Permissions: []string{"git:read"}})
	if _, a := h.list(t, agentsOf("acme"), noRead); !refused(t, a, http.StatusForbidden, "insufficient_scope") {
		t.Errorf("the list for a token that reads no workspace = %d %s, want 403 insufficient_scope", a.status, a.body)
	}
}

func TestUnassign_RemovesTheAssignmentAndNothingElse(t *testing.T) {
	t.Parallel()
	h := startAssignHub(t)
	rev := h.CreateAgent(t, h.bob, "rev")
	for _, slug := range []string{"acme", "beta", "old"} {
		h.AssignAgent(t, slug, rev, h.alice)
	}
	token, tokenID := h.IssuePATID(t, identity.PATSpec{UserID: rev, Permissions: []string{"workspaces:read"}})
	// What the store holds of the agent and of its token.
	type holding struct {
		user identity.User
		pat  identity.PAT
	}
	held := func() holding {
		t.Helper()
		ctx := context.Background()
		u, err := identity.UserByID(ctx, h.Store.Main(), rev)
		if err != nil {
			t.Fatalf("read the agent: %v", err)
		}
		pat, err := identity.PATByID(ctx, h.Store.Main(), tokenID)
		if err != nil {
			t.Fatalf("read the agent's token: %v", err)
		}
		return holding{u, pat}
	}
	before := held()

	// The archived workspace too: its owner can still shut a reviewer out.
	for _, slug := range []string{"acme", "old"} {
		if a := h.call(t, http.MethodDelete, agentOn(slug, "rev"), h.aliceKey, nil); a.status != http.StatusNoContent || len(a.body) != 0 {
			t.Errorf("remove the assignment to %s = %d %s, want 204 without a body", slug, a.status, a.body)
		}
		if page, a := h.list(t, agentsOf(slug), h.aliceKey); a.status != http.StatusOK || len(page.Items) != 0 {
			t.Errorf("the list of %s after the removal = %d %s, want it without the agent", slug, a.status, a.body)
		}
		again := h.call(t, http.MethodDelete, agentOn(slug, "rev"), h.aliceKey, nil)
		if !refused(t, again, http.StatusNotFound, "not_found") || decode(t, again).Error.Message != "assignment not found" {
			t.Errorf("remove the assignment to %s again = %d %s, want 404 assignment not found", slug, again.status, again.body)
		}
	}
	// The agent, its token and its other assignment are as they were: the
	// token reads the workspace the agent is still assigned to, and only it.
	if page, a := h.list(t, agentsOf("beta"), token); !slices.Equal(page.usernames(), []string{"rev"}) {
		t.Errorf("the agent's token lists beta as %d %s, want 200 with rev", a.status, a.body)
	}
	if _, a := h.list(t, agentsOf("acme"), token); !refused(t, a, http.StatusNotFound, "not_found") {
		t.Errorf("the agent's token on acme = %d %s, want 404 not_found", a.status, a.body)
	}
	if rows := h.rows(t); len(rows) != 1 {
		t.Errorf("the stored assignments = %v, want the one to beta", rows)
	}
	if after := held(); !reflect.DeepEqual(after, before) {
		t.Errorf("the agent and its token after the removals = %+v, want them as stored before, %+v", after, before)
	}
}

func TestAssignmentEvents_NameTheCallerTheWorkspaceAndTheAgent(t *testing.T) {
	t.Parallel()
	h := startAssignHub(t)
	rev := h.CreateAgent(t, h.bob, "rev")
	token := h.IssuePAT(t, identity.PATSpec{UserID: rev, Permissions: []string{"workspaces:read", "audit:read"}})
	const assign, unassign = "parley.workspace.agent_assign", "parley.workspace.agent_unassign"
	line := func(kind, slug, actorType, actorID string) string {
		return eventLine(kind, slug, actorType, actorID, "workspace", slug, "rev", rev)
	}

	// The repeated assignment changes nothing and writes no event.
	for _, c := range []struct{ slug, credential string }{{"acme", h.aliceKey}, {"acme", h.aliceKey}, {"beta", h.Token}} {
		if a := h.call(t, http.MethodPut, agentOn(c.slug, "rev"), c.credential, nil); a.status >= 300 {
			t.Fatalf("assign rev to %s = %d %s", c.slug, a.status, a.body)
		}
	}
	assigned := []string{line(assign, "acme", "api_key", h.alice), line(assign, "beta", "admin_token", "")}
	for _, tt := range []struct {
		name, credential string
		want             []string
	}{
		{"the owner", h.aliceKey, assigned},
		{"an org member", h.carolKey, assigned},
		{"the assigned agent", token, assigned},
		{"a caller with no level", h.bobKey, []string{}},
	} {
		if got := h.events(t, tt.credential, assign); !slices.Equal(got, tt.want) {
			t.Errorf("%s reads the assignment events %v, want %v", tt.name, got, tt.want)
		}
	}

	for _, want := range []int{http.StatusNoContent, http.StatusNotFound} {
		if a := h.call(t, http.MethodDelete, agentOn("acme", "rev"), h.aliceKey, nil); a.status != want {
			t.Fatalf("remove rev from acme = %d %s, want %d", a.status, a.body, want)
		}
	}
	if got, want := h.events(t, h.aliceKey, unassign), []string{line(unassign, "acme", "api_key", h.alice)}; !slices.Equal(got, want) {
		t.Errorf("the removal events = %v, want %v", got, want)
	}
	// The agent reads the events of the workspace it is still assigned to,
	// and none of the one it was shut out of.
	if got, want := h.events(t, token, "parley.workspace.agent_*"), assigned[1:]; !slices.Equal(got, want) {
		t.Errorf("the agent reads the events %v after its removal, want %v", got, want)
	}
}

func TestAssignmentRoutes_ChangeNothingWhenTheEventCannotBeWritten(t *testing.T) {
	t.Parallel()
	h := newGuardHub(t)
	h.assignmentRoutes()
	ctx := context.Background()
	alice, org := h.user("alice")
	h.agent(alice, "rev")
	amy := h.agent(alice, "amy")
	seed(t, h.st, repo("acme", alice, org, access.StatusReady))
	kept := access.Assignment{WorkspaceSlug: "acme", UserID: amy, AssignedBy: alice, CreatedAt: time.Now()}
	if err := h.st.Tx(ctx, func(tx *sql.Tx) error { return access.InsertAssignment(ctx, tx, kept) }); err != nil {
		t.Fatalf("store an assignment: %v", err)
	}
	h.events.err = errors.New("the event log is full")
	key := h.key(alice)

	for _, tt := range []struct{ method, username string }{{http.MethodPut, "rev"}, {http.MethodDelete, "amy"}} {
		a := h.do(tt.method, agentOn("acme", tt.username), key)
		if a.status != http.StatusInternalServerError || decode(t, a).Error.ErrorType != "internal" {
			t.Errorf("%s the assignment of %s = %d %s, want 500 internal", tt.method, tt.username, a.status, a.body)
		}
	}
	if n := len(h.events.all()); n != 2 {
		t.Errorf("%d events were tried, want one for each request", n)
	}
	n, err := access.CountAssignments(ctx, h.st.Main(), "acme")
	_, found, _ := access.AssignmentOf(ctx, h.st.Main(), "acme", amy)
	if err != nil || n != 1 || !found {
		t.Errorf("the assignments after the failures count %d (%v), amy's kept = %t, want hers alone", n, err, found)
	}
}

func TestAgentDelete_KeepsTheAgentAndItsAssignmentsWhenTheEventCannotBeWritten(t *testing.T) {
	t.Parallel()
	h := newGuardHub(t)
	h.identityRoutes()
	h.ids.RegisterUserRemover(h.svc.RemoveUserAssignments)
	ctx := context.Background()
	alice, org := h.user("alice")
	h.user("bob")
	rev := h.agent(alice, "rev")
	seed(t, h.st, repo("acme", alice, org, access.StatusReady))
	kept := access.Assignment{WorkspaceSlug: "acme", UserID: rev, AssignedBy: alice, CreatedAt: time.Now()}
	if err := h.st.Tx(ctx, func(tx *sql.Tx) error { return access.InsertAssignment(ctx, tx, kept) }); err != nil {
		t.Fatalf("store an assignment: %v", err)
	}
	h.events.err = errors.New("the event log is full")
	admin := h.admin()

	// Each way an agent goes: alone, and with its manager.
	for _, username := range []string{"rev", "alice"} {
		a := h.do(http.MethodDelete, "/users/"+username, admin)
		if a.status != http.StatusInternalServerError || decode(t, a).Error.ErrorType != "internal" {
			t.Errorf("DELETE /users/%s = %d %s, want 500 internal", username, a.status, a.body)
		}
		if _, err := identity.UserByUsername(ctx, h.st.Main(), "rev"); err != nil {
			t.Errorf("after the refused delete of %s the agent is read with %v, want it kept", username, err)
		}
		if _, found, err := access.AssignmentOf(ctx, h.st.Main(), "acme", rev); err != nil || !found {
			t.Errorf("after the refused delete of %s the assignment is found = %t (%v), want it kept", username, found, err)
		}
	}

	// A user with no assignment has no event to write, and goes.
	tried := len(h.events.all())
	if a := h.do(http.MethodDelete, "/users/bob", admin); a.status != http.StatusNoContent {
		t.Errorf("DELETE /users/bob, who is assigned to nothing = %d %s, want 204", a.status, a.body)
	}
	if n := len(h.events.all()); n != tried {
		t.Errorf("the delete of a user who is assigned to nothing tried %d events, want none", n-tried)
	}
}

func TestAssign_StoresNothingOnAWorkspaceDeletedOrArchivedAfterTheAccessCheck(t *testing.T) {
	t.Parallel()
	h := newGuardHub(t)
	h.assignmentRoutes()
	ctx := context.Background()
	alice, org := h.user("alice")
	h.agent(alice, "rev")
	key := h.key(alice)
	// The last access check runs after the one that reads the workspace and
	// before the handler: what it does to the store is what another request
	// committed between the two.
	var meanwhile string
	h.srv.AddAccessCheck(func(*http.Request) error {
		if meanwhile == "" {
			return nil
		}
		_, err := h.st.Main().ExecContext(ctx, meanwhile)
		return err
	})
	missing := h.do(http.MethodPut, agentOn("nope", "rev"), key)

	for _, tt := range []struct {
		name, slug, meanwhile string
		status                int
		errorType             string
	}{
		{"deleted", "gone", `DELETE FROM workspaces WHERE slug = 'gone'`, http.StatusNotFound, "not_found"},
		{"archived", "shut", `UPDATE workspaces SET status = 'archived' WHERE slug = 'shut'`, http.StatusConflict, "workspace_archived"},
	} {
		seed(t, h.st, repo(tt.slug, alice, org, access.StatusReady))
		meanwhile = tt.meanwhile
		a := h.do(http.MethodPut, agentOn(tt.slug, "rev"), key)
		meanwhile = ""
		if !refused(t, a, tt.status, tt.errorType) {
			t.Errorf("assigning on a workspace %s meanwhile = %d %s, want %d %s", tt.name, a.status, a.body, tt.status, tt.errorType)
		}
		// A workspace that went is answered as one that never was.
		if tt.status == http.StatusNotFound && !bytes.Equal(a.body, missing.body) {
			t.Errorf("assigning on a workspace %s meanwhile = %s, want the answer of a slug with no workspace, %s", tt.name, a.body, missing.body)
		}
		if n, err := access.CountAssignments(ctx, h.st.Main(), tt.slug); err != nil || n != 0 {
			t.Errorf("the workspace %s meanwhile has %d assignments (%v), want none", tt.name, n, err)
		}
	}
	if events := h.events.all(); len(events) != 0 {
		t.Errorf("the refused assignments wrote the events %+v, want none", events)
	}
}

func TestInsertAssignment_RefusesAUserAssignedToTheWorkspaceAlready(t *testing.T) {
	t.Parallel()
	h := newGuardHub(t)
	ctx := context.Background()
	alice, _ := h.user("alice")
	rev := h.agent(alice, "rev")
	first := access.Assignment{WorkspaceSlug: "acme", UserID: rev, AssignedBy: alice, CreatedAt: time.Unix(1, 0).UTC()}
	again := access.Assignment{WorkspaceSlug: "acme", UserID: rev, CreatedAt: time.Unix(2, 0).UTC()}
	insert := func(a access.Assignment) error {
		return h.st.Tx(ctx, func(tx *sql.Tx) error { return access.InsertAssignment(ctx, tx, a) })
	}
	if err := insert(first); err != nil {
		t.Fatalf("store an assignment: %v", err)
	}
	if err := insert(again); !errors.Is(err, access.ErrDuplicateAssignment) {
		t.Errorf("a second assignment of the agent to the workspace = %v, want the duplicate refused", err)
	}
	if got, found, err := access.AssignmentOf(ctx, h.st.Main(), "acme", rev); err != nil || !found || got != first {
		t.Errorf("the assignment after the refusal = %+v, %t, %v, want the first, %+v", got, found, err, first)
	}
}
