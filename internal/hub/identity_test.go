package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/store"
)

func TestRun_HoldsAPATToTheScopeAComposedIdentityRouteDeclares(t *testing.T) {
	t.Parallel()
	var st *store.Store
	r := startHub(t, hub.Options{WorkDir: workDir(t, localConfig), Compose: func(c *hub.Composition) {
		c.AddStartHook("test-store", func(_ context.Context, rt *hub.Runtime) error {
			st = rt.Store
			return nil
		})
	}})
	ctx := context.Background()
	var without, with string
	err := st.Tx(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		u, _, err := identity.CreateUserAndPersonalOrg(ctx, tx, identity.NewUser{
			Username: "alice", Email: "alice@example.com", Provider: "github", ProviderID: "alice", CreatedAt: now,
		}, identity.RoleUser)
		if err != nil {
			return err
		}
		if without, _, err = identity.StorePAT(ctx, tx, identity.PATSpec{UserID: u.ID, Permissions: []string{"orgs:read"}, CreatedAt: now}); err != nil {
			return err
		}
		with, _, err = identity.StorePAT(ctx, tx, identity.PATSpec{UserID: u.ID, Permissions: []string{"users:read"}, CreatedAt: now})
		return err
	})
	if err != nil {
		t.Fatalf("seed a user and two PATs: %v", err)
	}
	for _, c := range []struct {
		name, token string
		status      int
		errorType   any
	}{
		{"without users:read", without, http.StatusForbidden, "insufficient_scope"},
		{"with users:read", with, http.StatusOK, nil},
	} {
		req, err := http.NewRequest(http.MethodGet, r.url("/api/v1/user"), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/v1/user: %v", err)
		}
		var body struct {
			Error struct {
				ErrorType any `json:"error_type"`
			} `json:"error"`
		}
		err = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if err != nil || res.StatusCode != c.status || body.Error.ErrorType != c.errorType {
			t.Errorf("%s: GET /api/v1/user = %d with error_type %v (decode error %v), want %d with %v",
				c.name, res.StatusCode, body.Error.ErrorType, err, c.status, c.errorType)
		}
	}
}

// openIDProvider is an OpenID Connect provider served by httptest: its
// discovery document names its own URL as the issuer, its token endpoint
// accepts every code, and its userinfo endpoint answers one user. While
// down, the discovery document is answered 503.
type openIDProvider struct {
	srv *httptest.Server

	mu    sync.Mutex
	down  bool
	reads int // of the discovery document
}

func newOpenIDProvider(t *testing.T) *openIDProvider {
	t.Helper()
	p := &openIDProvider{}
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		p.reads++
		down := p.down
		p.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		answer(w, map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize",
			"token_endpoint": p.srv.URL + "/token", "userinfo_endpoint": p.srv.URL + "/userinfo",
		})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) { answer(w, map[string]any{"access_token": "at-1"}) })
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{"sub": "s-1", "preferred_username": "alice", "name": "Alice A", "email": "alice@example.com", "email_verified": true})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// setDown makes the provider answer its discovery document 503, or answer
// it again.
func (p *openIDProvider) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
}

func (p *openIDProvider) discoveryReads() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

// table is the [[oauth.providers]] table that names the provider kc by its
// issuer.
func (p *openIDProvider) table() string {
	return fmt.Sprintf("[[oauth.providers]]\ntype = \"oidc\"\nname = \"kc\"\nclient_id = \"oi-id\"\nclient_secret = \"oi-secret\"\nissuer = %q\n", p.srv.URL)
}

// offeredProviders is what GET /api/v1/auth/providers answers: the names,
// the authorize_url of each and the Cache-Control header.
func offeredProviders(t *testing.T, h *hubtest.Hub) (names []string, authorize map[string]string, cacheControl string) {
	t.Helper()
	status, header, body := h.Exchange(t, http.MethodGet, "/api/v1/auth/providers", "", nil, nil)
	var list struct {
		Items []struct {
			Name         string `json:"name"`
			AuthorizeURL string `json:"authorize_url"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil || status != http.StatusOK {
		t.Fatalf("GET /api/v1/auth/providers = %d %s (%v), want 200 with a list", status, body, err)
	}
	authorize = map[string]string{}
	for _, it := range list.Items {
		names = append(names, it.Name)
		authorize[it.Name] = it.AuthorizeURL
	}
	return names, authorize, header.Get("Cache-Control")
}

// signIn posts a sign-in through the provider kc and returns the answer.
func signIn(t *testing.T, h *hubtest.Hub) (status int, body []byte) {
	t.Helper()
	return h.Call(t, http.MethodPost, "/api/v1/auth/callback", "",
		map[string]any{"provider": "kc", "code": "c1", "redirect_uri": "http://127.0.0.1:1/callback"})
}

// signedIn signs in through the provider kc and returns the user and the
// API key of the answer, which must be 200.
func signedIn(t *testing.T, h *hubtest.Hub) (user map[string]any, key string) {
	t.Helper()
	status, body := signIn(t, h)
	if status != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/callback = %d %s, want 200", status, body)
	}
	answer := hubtest.Decode(t, body)
	user, _ = answer["user"].(map[string]any)
	apiKey, _ := answer["api_key"].(map[string]any)
	key, _ = apiKey["key"].(string)
	if user == nil || key == "" {
		t.Fatalf("answer %s holds no user or no API key", body)
	}
	return user, key
}

func TestRun_SignsAUserInThroughAnOpenIDConnectProviderNamedByItsIssuer(t *testing.T) {
	t.Parallel()
	idp := newOpenIDProvider(t)
	h := hubtest.StartWith(t, hubtest.Config{TOML: idp.table()})

	names, authorize, _ := offeredProviders(t, h)
	if !slices.Equal(names, []string{"kc"}) || !strings.HasPrefix(authorize["kc"], idp.srv.URL+"/authorize?") {
		t.Fatalf("providers = %v with authorize URLs %v, want kc on the provider's authorization endpoint", names, authorize)
	}
	user, key := signedIn(t, h)
	if user["provider"] != "kc" || user["provider_id"] != "s-1" || user["username"] != "alice" || user["email"] != "alice@example.com" {
		t.Errorf("user = %v, want kc's user s-1 named alice", user)
	}
	status, body := h.Call(t, http.MethodGet, "/api/v1/user", key, nil)
	if status != http.StatusOK || hubtest.Decode(t, body)["id"] != user["id"] {
		t.Errorf("GET /api/v1/user with the key = %d %s, want the user %v", status, body, user["id"])
	}

	again, secondKey := signedIn(t, h)
	if again["id"] != user["id"] || secondKey == key {
		t.Errorf("the second sign-in answered the user %v with a new key: %t, want the user %v with another key", again["id"], secondKey != key, user["id"])
	}
	if status, body := h.Call(t, http.MethodGet, "/api/v1/user", key, nil); status != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/user with the first key = %d %s, want 401", status, body)
	}
	if n := idp.discoveryReads(); n != 1 {
		t.Errorf("the provider's discovery document was read %d times, want once", n)
	}
}

func TestRun_StartsWhileAnOpenIDConnectProviderIsDownAndOffersItOnceItIsBack(t *testing.T) {
	t.Parallel()
	idp := newOpenIDProvider(t)
	idp.setDown(true)
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	h := hubtest.StartWith(t, hubtest.Config{
		TOML: "[[oauth.providers]]\nname = \"github\"\nclient_id = \"gh-id\"\nclient_secret = \"gh-secret\"\n" + idp.table(),
		Now:  now,
	})

	var warnings []string
	for _, line := range strings.Split(h.Log.String(), "\n") {
		if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, "discovery document") {
			warnings = append(warnings, line)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"provider":"kc"`) || !strings.Contains(warnings[0], "status 503") {
		t.Errorf("warnings about a discovery document = %q, want one that names kc and the status 503", warnings)
	}
	if strings.Contains(h.Log.String(), "oi-secret") {
		t.Errorf("log = %s, holds the client secret", h.Log.String())
	}
	if names, _, cc := offeredProviders(t, h); !slices.Equal(names, []string{"github"}) || cc != "no-store" {
		t.Errorf("while down: providers = %v with Cache-Control %q, want github alone and no-store", names, cc)
	}
	status, body := signIn(t, h)
	if errorType, message := hubtest.ErrorOf(t, body); status != http.StatusServiceUnavailable || errorType != "unavailable" || message != "provider unavailable: kc" {
		t.Errorf("while down: sign-in = %d %s, want 503 unavailable, provider unavailable: kc", status, body)
	}
	var users int
	if err := h.Store.Main().QueryRow(`SELECT count(*) FROM users`).Scan(&users); err != nil || users != 0 {
		t.Errorf("users = %d (%v), want none", users, err)
	}

	idp.setDown(false)
	mu.Lock()
	clock = clock.Add(30 * time.Second)
	mu.Unlock()

	if names, _, cc := offeredProviders(t, h); !slices.Equal(names, []string{"github", "kc"}) || cc != "public, max-age=300" {
		t.Errorf("once back: providers = %v with Cache-Control %q, want github and kc and public, max-age=300", names, cc)
	}
	if user, _ := signedIn(t, h); user["provider"] != "kc" {
		t.Errorf("once back: user = %v, want one of the provider kc", user)
	}
}
