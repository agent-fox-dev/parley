package identity_test

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/identity"
)

// agentScopes are the scopes a token of an agent may hold.
var agentScopes = []string{"workspaces:read", "git:read", "changes:read", "audit:read", "sessions:read", "changes:approve"}

// revTokens is the path of the tokens of the agent rev.
const revTokens = "/api/v1/user/agents/rev/tokens"

// revHub is a team hub where alice manages the agent rev.
func revHub(t *testing.T) (teamHub, identity.User) {
	t.Helper()
	h := newTeamHub(t)
	return h, h.seedAgent(h.alice, "rev")
}

func TestMintAgentToken_MintsATokenOfTheAgentForItsManagerOrTheAdminToken(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	for name, caller := range map[string]string{"the manager's API key": h.ku, "the admin token": h.admin} {
		t.Run(name, func(t *testing.T) {
			body := tokenBody(map[string]any{"permissions": agentScopes, "expires": 30})
			r := wantStatus(t, "POST "+revTokens, h.call(http.MethodPost, revTokens, caller, body), http.StatusCreated)
			token, _ := r.json["token"].(string)
			m := patValue.FindStringSubmatch(token)
			if m == nil || m[1] != r.json["token_id"] {
				t.Fatalf("token = %q, want parley_pat_<token_id>_<secret> with token_id %v", token, r.json["token_id"])
			}
			checkMembers(t, withoutMembers(r.json, "token"), tokenMembers)
			for member, want := range map[string]any{
				"user_id": rev.ID, "name": "ci", "permissions": asJSON(t, agentScopes), "paths": nil, "workspace": nil,
				"revoked_at": nil, "expires_at": h.now().Add(30 * 24 * time.Hour).Format(time.RFC3339),
			} {
				if !reflect.DeepEqual(r.json[member], want) {
					t.Errorf("%s = %v, want %v", member, r.json[member], want)
				}
			}
			if stored := h.storedPAT(m[1]); stored.UserID != rev.ID || stored.Workspace != "" {
				t.Errorf("stored token = %+v, want one of the agent %s bound to no workspace", stored, rev.ID)
			}
			p, err := h.svc.VerifyCredential(context.Background(), token)
			if err != nil || p.Type != identity.TypePAT || p.User == nil || p.User.ID != rev.ID {
				t.Errorf("the token authenticates as %+v, %v, want a PAT of the agent %s", p, err, rev.ID)
			}
			list := wantStatus(t, "GET "+revTokens, h.get(revTokens, caller), http.StatusOK)
			if !slices.Contains(itemValues(t, list, "token_id"), m[1]) || bytes.Contains(list.body, []byte(token)) {
				t.Errorf("GET %s = %s, want the token %s without its value", revTokens, list.body, m[1])
			}
		})
	}
}

func TestMintAgentToken_ReplaysTheFirstAnswerWithoutTheTokenValue(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	header := http.Header{"Authorization": {h.ku}, "Idempotency-Key": {"k1"}}
	first := h.do(http.MethodPost, revTokens, tokenBody(nil), header)
	second := h.do(http.MethodPost, revTokens, tokenBody(nil), header)
	if first.status != http.StatusCreated || second.status != http.StatusOK {
		t.Fatalf("answers = %d %s, %d %s, want 201, 200", first.status, first.body, second.status, second.body)
	}
	if _, ok := first.json["token"]; !ok {
		t.Errorf("the first answer has no token")
	}
	if want := withoutMembers(first.json, "token"); !reflect.DeepEqual(second.json, want) {
		t.Errorf("replay = %v, want the first answer without token %v", second.json, want)
	}
	if n := h.tokenCount(rev.ID); n != 1 {
		t.Errorf("the agent has %d tokens, want 1", n)
	}
}

func TestMintAgentToken_RefusesAScopeAnAgentMayNotHoldOrAnInvalidBody(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	type row struct {
		name     string
		set      map[string]any
		mentions string
	}
	var rows []row
	for _, scope := range identity.RegisteredScopes() {
		if slices.Contains(agentScopes, scope) {
			continue
		}
		rows = append(rows,
			row{scope + " alone", map[string]any{"permissions": []string{scope}}, scope},
			row{scope + " after an allowed scope", map[string]any{"permissions": []string{"changes:approve", scope}}, scope})
	}
	if len(rows) != 2*(len(identity.RegisteredScopes())-len(agentScopes)) {
		t.Fatalf("%d rows, want two for every registered scope but %v", len(rows), agentScopes)
	}
	rows = append(rows,
		row{"the first of two such scopes", map[string]any{"permissions": []string{"git:read", "checks:write", "git:write"}}, "checks:write"},
		row{"no name", map[string]any{"name": omitted{}}, "name"},
		row{"name of 256 characters", map[string]any{"name": strings.Repeat("n", 256)}, "name"},
		row{"no permissions", map[string]any{"permissions": omitted{}}, "permissions"},
		row{"permissions empty", map[string]any{"permissions": []string{}}, "permissions"},
		row{"an unregistered scope", map[string]any{"permissions": []string{"git:read", "git:admin"}}, "git:admin"},
		row{"an absolute glob", map[string]any{"paths": []string{"/src/**"}}, "paths"},
		row{"paths empty", map[string]any{"paths": []string{}}, "paths"},
		row{"expires 7", map[string]any{"expires": 7}, "expires"},
	)
	for _, c := range rows {
		for caller, authorization := range map[string]string{"the manager's API key": h.ku, "the admin token": h.admin} {
			r := h.call(http.MethodPost, revTokens, authorization, tokenBody(c.set))
			message, _ := r.errorField("message").(string)
			if r.status != http.StatusBadRequest || r.errorField("error_type") != "invalid_request" || !strings.Contains(message, c.mentions) {
				t.Errorf("%s, %s: answer = %d %s, want 400 invalid_request naming %s", c.name, caller, r.status, r.body, c.mentions)
			}
		}
	}
	if n := h.tokenCount(rev.ID); n != 0 {
		t.Errorf("the agent has %d tokens after the refusals, want none", n)
	}
}

func TestMintPAT_HoldsAnAgentToItsScopesWhoeverMints(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	// The caller says nothing of the kind of its user, as a hub-internal
	// caller that knows only the id does.
	for name, user := range map[string]identity.User{"an agent": {ID: rev.ID}, "a person": {ID: h.alice.ID}} {
		t.Run(name, func(t *testing.T) {
			caller := identity.Principal{Type: identity.TypeAPIKey, User: &user}
			mint := func(scope string) (err error) {
				h.tx(func(tx *sql.Tx) error {
					_, _, err = identity.MintPAT(context.Background(), tx, caller, identity.MintRequest{Name: "ci", Permissions: []string{scope}}, h.now())
					return nil
				})
				return err
			}
			if err := mint("git:read"); err != nil {
				t.Errorf("git:read: %v, want a token", err)
			}
			err := mint("git:write")
			if agent := user.ID == rev.ID; agent != (err != nil) || agent && !strings.Contains(err.Error(), "git:write") {
				t.Errorf("git:write: error %v, want a refusal naming the scope for an agent only", err)
			}
		})
	}
	if n := h.count(`SELECT count(*) FROM pats WHERE user_id = ? AND permissions LIKE '%git:write%'`, rev.ID); n != 0 {
		t.Errorf("the agent has %d tokens holding git:write, want none", n)
	}
}

func TestListAgentTokens_AnswersEveryTokenOfTheAgentNewestFirst(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	now := h.now()
	past := now.Add(-time.Minute)
	_, revoked := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}, CreatedAt: now.Add(-3 * time.Hour)})
	h.revoke(revoked.TokenID)
	_, expired := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}, ExpiresAt: &past, CreatedAt: now.Add(-2 * time.Hour)})
	_, live := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"changes:approve"}, CreatedAt: now.Add(-time.Hour)})
	want := []string{live.TokenID, expired.TokenID, revoked.TokenID}
	for caller, authorization := range map[string]string{"the manager's API key": h.ku, "the admin token": h.admin} {
		r := h.get(revTokens, authorization)
		if got := itemValues(t, r, "token_id"); r.status != http.StatusOK || !slices.Equal(got, want) {
			t.Fatalf("%s: GET %s = %d, token ids %v, want 200 with %v", caller, revTokens, r.status, got, want)
		}
		for _, item := range r.json["items"].([]any) {
			id, _ := item.(map[string]any)["token_id"].(string)
			if stored := asJSON(t, h.storedPAT(id)); !reflect.DeepEqual(item, stored) {
				t.Errorf("%s: item %v, want the stored token %v", caller, item, stored)
			}
		}
	}
	if got, requests := h.walkBy(revTokens, h.ku, 2, "token_id"); !slices.Equal(got, want) || requests != 2 {
		t.Errorf("pages of 2 = %v in %d requests, want %v in 2", got, requests, want)
	}
	own := itemValues(t, h.get("/api/v1/user/tokens", h.ku), "token_id")
	if !slices.Equal(own, []string{h.puID}) {
		t.Errorf("GET /user/tokens of the manager = %v, want only the manager's own token %s", own, h.puID)
	}
}

func TestRevokeAgentToken_RevokesATokenOfTheAgentOnceAndNoOtherToken(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	past := h.now().Add(-time.Minute)
	value, live := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}})
	_, expired := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: []string{"git:read"}, ExpiresAt: &past})
	_, other := h.seedPAT(identity.PATSpec{UserID: h.seedAgent(h.alice, "rev2").ID, Permissions: []string{"git:read"}})
	h.advance(time.Hour)
	for _, c := range []struct {
		name, caller string
		target       identity.PAT
	}{
		{"the manager's API key, a live token", h.ku, live},
		{"the admin token, an expired token", h.admin, expired},
	} {
		want := asJSON(t, c.target).(map[string]any)
		want["revoked_at"] = h.now().Format(time.RFC3339)
		first := h.call(http.MethodDelete, revTokens+"/"+c.target.TokenID, c.caller, nil)
		if first.status != http.StatusOK || !reflect.DeepEqual(first.json, want) {
			t.Errorf("%s: DELETE = %d %s, want 200 with %v", c.name, first.status, first.body, want)
		}
		h.advance(time.Hour)
		second := h.call(http.MethodDelete, revTokens+"/"+c.target.TokenID, c.caller, nil)
		if second.status != http.StatusOK || !reflect.DeepEqual(second.json, want) {
			t.Errorf("%s: a second DELETE = %d %s, want 200 with %v unchanged", c.name, second.status, second.body, want)
		}
	}
	if got := h.whoamiStatus(value); got != http.StatusUnauthorized {
		t.Errorf("whoami with the revoked token = %d, want 401", got)
	}
	for name, id := range map[string]string{
		"the manager's own token": h.puID, "a token of another agent of the manager": other.TokenID, "no token": "zzzzzzzz",
	} {
		for _, caller := range []string{h.ku, h.admin} {
			r := h.callUnchanged(t, http.MethodDelete, revTokens+"/"+id, caller, nil)
			checkRefusal(t, name, r, http.StatusNotFound, "not_found", "token not found")
		}
	}
}

func TestMintAgentToken_RefusesAnEleventhLiveToken(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	mint := func(expires int) response {
		return h.call(http.MethodPost, revTokens, h.ku, tokenBody(map[string]any{"expires": expires}))
	}
	// The first token expires; the others live as long as the test.
	ids := []string{}
	for i := range 10 {
		expires := 0
		if i == 0 {
			expires = 30
		}
		r := wantStatus(t, "a mint within the limit", mint(expires), http.StatusCreated)
		ids = append(ids, r.json["token_id"].(string))
	}
	refused := func(when string) {
		t.Helper()
		before := h.snapshot()
		r := mint(0)
		message, _ := r.errorField("message").(string)
		if r.status != http.StatusConflict || r.errorField("error_type") != "conflict" || !strings.Contains(message, "10") {
			t.Fatalf("%s: answer = %d %s, want 409 conflict saying 10", when, r.status, r.body)
		}
		if h.snapshot() != before {
			t.Errorf("%s: the refused mint changed the store", when)
		}
	}
	refused("with 10 live tokens")
	if n := h.tokenCount(rev.ID); n != 10 {
		t.Errorf("the agent has %d tokens, want 10", n)
	}
	wantStatus(t, "revoke one", h.call(http.MethodDelete, revTokens+"/"+ids[9], h.ku, nil), http.StatusOK)
	wantStatus(t, "a mint after a revocation", mint(0), http.StatusCreated)
	refused("with 10 live tokens again")
	// A token is expired from its expires_at on.
	h.advance(30 * 24 * time.Hour)
	wantStatus(t, "a mint after an expiry", mint(0), http.StatusCreated)
	refused("with 10 live tokens beside a revoked and an expired one")
}

func TestOwnTokenRoutes_RefuseATokenOfAnAgent(t *testing.T) {
	t.Parallel()
	h, rev := revHub(t)
	token, rec := h.seedPAT(identity.PATSpec{UserID: rev.ID, Permissions: agentScopes})
	change := map[string]any{"permissions": []string{"git:read"}}
	for _, c := range []struct {
		method, path, needed string
		body                 any
	}{
		{http.MethodPost, "/api/v1/user/tokens", "tokens:manage", tokenBody(nil)},
		{http.MethodGet, "/api/v1/user/tokens", "tokens:read", nil},
		{http.MethodGet, tokenPath(rec.TokenID), "tokens:read", nil},
		{http.MethodDelete, tokenPath(rec.TokenID), "tokens:manage", nil},
		{http.MethodPut, permissionsPath(rec.TokenID), "tokens:write", change},
		{http.MethodPatch, permissionsPath(rec.TokenID), "tokens:write", change},
		{http.MethodDelete, permissionsPath(rec.TokenID), "tokens:write", change},
	} {
		r := h.callUnchanged(t, c.method, c.path, "Bearer "+token, c.body)
		checkRefusal(t, c.method+" "+c.path, r, http.StatusForbidden, "insufficient_scope", "this route needs the scope "+c.needed)
	}
}
