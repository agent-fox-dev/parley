package access_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
)

// accessHub is a real hub with the probe routes added: POST
// /workspaces/:slug/probe needs write, GET /workspaces/:slug/probe-read read
// and GET /workspaces/:slug/probe-owner owner. A probe answers 200 with the
// decision's level and counts its calls. events is the hub's event
// component, through which a test writes the events of a workspace.
type accessHub struct {
	*hubtest.Hub
	calls  atomic.Int64
	events *event.Component
}

func startAccessHub(t *testing.T) *accessHub {
	t.Helper()
	h := &accessHub{}
	h.Hub = hubtest.Start(t, func(c *hub.Composition) {
		h.events = c.Events()
		c.AddRoute(h.probe(http.MethodPost, "/workspaces/:slug/probe", access.NeedWrite))
		c.AddRoute(h.probe(http.MethodGet, "/workspaces/:slug/probe-read", access.NeedRead))
		c.AddRoute(h.probe(http.MethodGet, "/workspaces/:slug/probe-owner", access.NeedOwner))
	})
	return h
}

// probe is a probe route method pattern that declares need.
func (h *accessHub) probe(method, pattern string, need access.Need) server.Route {
	return server.Route{
		Method: method, Pattern: pattern, Marks: map[string]string{access.MarkNeed: string(need)},
		Handler: func(w http.ResponseWriter, r *http.Request) error {
			h.calls.Add(1)
			d, ok := access.DecisionOf(r)
			if !ok {
				return server.Internal("the probe ran without a decision")
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"level": d.Level})
			return nil
		},
	}
}

// call sends method path, under /api/v1, with key as the bearer credential
// and body as JSON when it is not nil.
func (h *accessHub) call(t *testing.T, method, path, key string, body any) answer {
	t.Helper()
	status, b := h.Call(t, method, "/api/v1"+path, key, body)
	return answer{status: status, body: b}
}

// readable builds the readable set of the user userID with a service bound
// to the hub's store as the hub binds its own.
func (h *accessHub) readable(t *testing.T, userID string) access.ReadableSet {
	t.Helper()
	db := h.Store.Main()
	svc := newAssignedService(access.StoreRecords(db), access.MembershipsFunc(func(ctx context.Context, id string) ([]string, error) {
		return identity.ActiveOrgIDs(ctx, db, id)
	}), access.StoreAssignments(db))
	set, err := svc.Readable(context.Background(), access.Caller{UserID: userID})
	if err != nil {
		t.Fatalf("Readable(%s): %v", userID, err)
	}
	return set
}

func TestHub_AnswersTheOwnerTheMemberAndAnOutsiderOnAWriteRoute(t *testing.T) {
	t.Parallel()
	h := startAccessHub(t)
	owner, member, outsider := h.CreateUser(t, "owner"), h.CreateUser(t, "member"), h.CreateUser(t, "outsider")
	org := h.CreateOrg(t, "team")
	h.AddMember(t, org, member)
	seed(t, h.Store, repo("acme", owner, org, access.StatusReady))

	if a := h.call(t, http.MethodPost, "/workspaces/acme/probe", h.IssueKey(t, owner), map[string]any{}); a.status != http.StatusOK || decode(t, a).Level != access.LevelOwner {
		t.Errorf("the owner's write = %d %s, want 200 at level owner", a.status, a.body)
	}
	m := h.call(t, http.MethodPost, "/workspaces/acme/probe", h.IssueKey(t, member), map[string]any{})
	if m.status != http.StatusForbidden || decode(t, m).Error.ErrorType != "forbidden" {
		t.Errorf("the member's write = %d %s, want 403 forbidden", m.status, m.body)
	}
	key := h.IssueKey(t, outsider)
	a := h.call(t, http.MethodPost, "/workspaces/acme/probe", key, map[string]any{})
	b := h.call(t, http.MethodPost, "/workspaces/nope/probe", key, map[string]any{})
	if a.status != http.StatusNotFound || decode(t, a).Error.ErrorType != "not_found" || !bytes.Equal(a.body, b.body) || b.status != a.status {
		t.Errorf("the outsider's writes = %d %s on acme and %d %s on nope, want the same 404 not_found", a.status, a.body, b.status, b.body)
	}
	if n := h.calls.Load(); n != 1 {
		t.Errorf("the probe ran %d times, want once", n)
	}
}

func TestHub_ClosesTheForkOfAMemberWhoLeavesTheOrgAndKeepsItOpenToTheParentsOwner(t *testing.T) {
	t.Parallel()
	h := startAccessHub(t)
	owner, member := h.CreateUser(t, "owner"), h.CreateUser(t, "member")
	org := h.CreateOrg(t, "team")
	h.AddMember(t, org, member)
	seed(t, h.Store, repo("acme", owner, org, access.StatusReady), fork("acme--m", member, org, "acme"))
	ownerKey, memberKey := h.IssueKey(t, owner), h.IssueKey(t, member)

	if a := h.call(t, http.MethodGet, "/workspaces/acme--m/probe-owner", memberKey, nil); a.status != http.StatusOK || decode(t, a).Level != access.LevelOwner {
		t.Fatalf("the member's owner route on the fork before leaving = %d %s, want 200 at level owner", a.status, a.body)
	}
	if a := h.call(t, http.MethodDelete, "/orgs/"+org+"/members/"+member, h.Token, nil); a.status != http.StatusNoContent {
		t.Fatalf("remove the member = %d %s, want 204", a.status, a.body)
	}
	for _, path := range []string{"/workspaces/acme--m/probe-owner", "/workspaces/acme/probe-read"} {
		if a := h.call(t, http.MethodGet, path, memberKey, nil); a.status != http.StatusNotFound || decode(t, a).Error.ErrorType != "not_found" {
			t.Errorf("the former member's GET %s = %d %s, want 404 not_found", path, a.status, a.body)
		}
	}
	if set := h.readable(t, member); set.All || len(set.Entries) != 0 {
		t.Errorf("the former member's readable set = %+v, want empty", set)
	}
	if a := h.call(t, http.MethodGet, "/workspaces/acme--m/probe-owner", ownerKey, nil); a.status != http.StatusOK || decode(t, a).Level != access.LevelOwner {
		t.Errorf("the parent owner's owner route on the fork = %d %s, want 200 at level owner", a.status, a.body)
	}
	want := map[string]access.Level{"acme": access.LevelOwner, "acme--m": access.LevelOwner}
	if set := h.readable(t, owner); set.All || !maps.Equal(set.Entries, want) {
		t.Errorf("the owner's readable set = %+v, want %v", set, want)
	}
}

// listed returns the member of each item of the list GET path answers to
// the bearer credential.
func (h *accessHub) listed(t *testing.T, path, credential, member string) []string {
	t.Helper()
	a := h.call(t, http.MethodGet, path, credential, nil)
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if a.status != http.StatusOK || json.Unmarshal(a.body, &page) != nil {
		t.Fatalf("GET %s = %d %s, want 200 with a list", path, a.status, a.body)
	}
	values := []string{}
	for _, item := range page.Items {
		v, _ := item[member].(string)
		values = append(values, v)
	}
	slices.Sort(values)
	return values
}

func TestHub_ShowsAnAgentExactlyTheWorkspacesItIsAssignedToAndTheirForks(t *testing.T) {
	t.Parallel()
	h := startAccessHub(t)
	ctx := context.Background()
	alice, bob := h.CreateUser(t, "alice"), h.CreateUser(t, "bob")
	org := h.CreateOrg(t, "team")
	seed(t, h.Store,
		repo("acme", alice, org, access.StatusReady), fork("acme--t", alice, org, "acme"),
		repo("beta", alice, org, access.StatusReady), repo("gamma", bob, org, access.StatusReady))
	for _, slug := range []string{"acme", "acme--t", "beta", "gamma"} {
		if _, err := h.events.EmitNow(ctx, event.Input{Type: "parley.change.open", Workspace: &slug,
			ActorType: "api_key", ActorID: &alice, ResourceType: "change", ResourceID: "1"}); err != nil {
			t.Fatalf("emit an event of %s: %v", slug, err)
		}
	}
	rev := h.CreateAgent(t, alice, "rev")
	token := h.IssuePAT(t, identity.PATSpec{UserID: rev, Permissions: []string{"workspaces:read", "audit:read"}})
	// The workspaces the token lists, forks included, and the workspaces
	// whose events it reads, each once.
	sees := func() (workspaces, events []string) {
		workspaces = h.listed(t, "/workspaces?include_forks=true", token, "slug")
		events = slices.Compact(h.listed(t, "/events/log?after=0", token, "workspace"))
		return workspaces, events
	}
	if workspaces, events := sees(); len(workspaces) != 0 || len(events) != 0 {
		t.Errorf("before the assignment the agent lists the workspaces %v and events of %v, want none", workspaces, events)
	}
	if set := h.readable(t, rev); set.All || len(set.Entries) != 0 {
		t.Errorf("the agent's readable set before the assignment = %+v, want empty", set)
	}
	aliceBefore := h.readable(t, alice)

	h.AssignAgent(t, "acme", rev, alice)
	want := map[string]access.Level{"acme": access.LevelMember, "acme--t": access.LevelMember}
	if set := h.readable(t, rev); set.All || !maps.Equal(set.Entries, want) {
		t.Errorf("the assigned agent's readable set = %+v, want %v", set, want)
	}
	slugs := []string{"acme", "acme--t"}
	if workspaces, events := sees(); !slices.Equal(workspaces, slugs) || !slices.Equal(events, slugs) {
		t.Errorf("the assigned agent lists the workspaces %v and events of %v, want %v for both", workspaces, events, slugs)
	}
	if set := h.readable(t, alice); set.All != aliceBefore.All || !maps.Equal(set.Entries, aliceBefore.Entries) {
		t.Errorf("a person's readable set after the assignment = %+v, want it unchanged, %+v", set, aliceBefore)
	}

	err := h.Store.Tx(ctx, func(tx *sql.Tx) error {
		removed, err := access.DeleteAssignment(ctx, tx, "acme", rev)
		if err == nil && !removed {
			t.Error("the assignment to remove was not stored")
		}
		return err
	})
	if err != nil {
		t.Fatalf("remove the assignment: %v", err)
	}
	if set := h.readable(t, rev); set.All || len(set.Entries) != 0 {
		t.Errorf("the agent's readable set after the removal = %+v, want empty", set)
	}
	if workspaces, events := sees(); len(workspaces) != 0 || len(events) != 0 {
		t.Errorf("after the removal the agent lists the workspaces %v and events of %v, want none", workspaces, events)
	}
}

func TestHub_StoresAnAssignmentOncePerWorkspaceAndAgentAndListsThemByUsername(t *testing.T) {
	t.Parallel()
	h := startAccessHub(t)
	ctx := context.Background()
	alice := h.CreateUser(t, "alice")
	org := h.CreateOrg(t, "team")
	seed(t, h.Store, repo("acme", alice, org, access.StatusReady), repo("beta", alice, org, access.StatusReady))
	zed, amy, rev := h.CreateAgent(t, alice, "zed"), h.CreateAgent(t, alice, "amy"), h.CreateAgent(t, alice, "rev")
	h.AssignAgent(t, "acme", zed, alice)
	h.AssignAgent(t, "acme", amy, "")
	h.AssignAgent(t, "acme", rev, alice)
	h.AssignAgent(t, "beta", rev, alice)
	db := h.Store.Main()

	again := access.Assignment{WorkspaceSlug: "acme", UserID: rev, CreatedAt: time.Now()}
	err := h.Store.Tx(ctx, func(tx *sql.Tx) error { return access.InsertAssignment(ctx, tx, again) })
	if !errors.Is(err, access.ErrDuplicateAssignment) {
		t.Errorf("a second assignment of the agent to the workspace = %v, want the duplicate refused", err)
	}
	if n, err := access.CountAssignments(ctx, db, "acme"); n != 3 || err != nil {
		t.Errorf("the assignments of acme count %d, %v, want 3", n, err)
	}
	one, found, err := access.AssignmentOf(ctx, db, "acme", amy)
	if err != nil || !found || one.UserID != amy || one.AssignedBy != "" || one.CreatedAt.IsZero() {
		t.Errorf("the admin token's assignment = %+v, %t, %v, want it found with no assigning user", one, found, err)
	}
	if _, found, err := access.AssignmentOf(ctx, db, "beta", amy); found || err != nil {
		t.Errorf("an assignment that was not made = %t, %v, want not found", found, err)
	}

	usernames := func(after string, limit int) []string {
		list, err := access.ListAssignments(ctx, db, "acme", after, limit)
		if err != nil {
			t.Fatalf("list the assignments after %q: %v", after, err)
		}
		names := []string{}
		for _, a := range list {
			if stored, _, _ := access.AssignmentOf(ctx, db, "acme", a.UserID); a.WorkspaceSlug != "acme" ||
				a.AssignedBy != stored.AssignedBy || !a.CreatedAt.Equal(stored.CreatedAt) {
				t.Errorf("listed %+v, stored %+v, want the same assignment", a, stored)
			}
			names = append(names, a.Username)
		}
		return names
	}
	if got, want := usernames("", 10), []string{"amy", "rev", "zed"}; !slices.Equal(got, want) {
		t.Errorf("the assignments of acme = %v, want %v", got, want)
	}
	if first, rest := usernames("", 2), usernames("rev", 2); !slices.Equal(first, []string{"amy", "rev"}) || !slices.Equal(rest, []string{"zed"}) {
		t.Errorf("the assignments two at a time = %v then %v, want amy and rev, then zed", first, rest)
	}
}
