package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/config"
	"github.com/agent-fox-dev/parley/internal/identity"
)

func TestProviders_ListsTheConfiguredProvidersWithTheirAuthorizeURL(t *testing.T) {
	t.Parallel()
	github := config.Provider{Name: "github", ClientID: "gh-id", ClientSecret: "gh-secret"}
	google := config.Provider{Name: "google", ClientID: "gg-id", ClientSecret: "gg-secret"}
	enterprise := github
	enterprise.AuthorizeURL = "https://ghe.example/login/oauth/authorize"
	const githubURL = "https://github.com/login/oauth/authorize?client_id=gh-id&scope=user%3Aemail"
	googleURL := func(t *testing.T, got string) {
		t.Helper()
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("google authorize_url %q: %v", got, err)
		}
		if base := u.Scheme + "://" + u.Host + u.Path; base != "https://accounts.google.com/o/oauth2/v2/auth" {
			t.Errorf("google authorize_url endpoint = %q", base)
		}
		want := url.Values{"client_id": {"gg-id"}, "scope": {"openid email profile"}, "response_type": {"code"}}
		if q := u.Query(); !maps.EqualFunc(q, want, slices.Equal) {
			t.Errorf("google authorize_url query = %v, want %v", q, want)
		}
	}
	keycloak := config.Provider{
		Type: config.TypeOIDC, Name: "kc", ClientID: "oi-id", ClientSecret: "oi-secret", RequireVerifiedEmail: true,
		AuthorizeURL: "https://idp.example/realms/r/protocol/openid-connect/auth?kc_idp_hint=x",
		TokenURL:     "https://idp.example/realms/r/protocol/openid-connect/token",
		UserinfoURL:  "https://idp.example/realms/r/protocol/openid-connect/userinfo",
	}
	keycloakURL := func(t *testing.T, got string) {
		t.Helper()
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("kc authorize_url %q: %v", got, err)
		}
		if base := u.Scheme + "://" + u.Host + u.Path; base != "https://idp.example/realms/r/protocol/openid-connect/auth" {
			t.Errorf("kc authorize_url endpoint = %q", base)
		}
		want := url.Values{"kc_idp_hint": {"x"}, "client_id": {"oi-id"}, "scope": {"openid email profile"}, "response_type": {"code"}}
		if q := u.Query(); !maps.EqualFunc(q, want, slices.Equal) {
			t.Errorf("kc authorize_url query = %v, want %v", q, want)
		}
	}
	exactly := func(want string) func(*testing.T, string) {
		return func(t *testing.T, got string) {
			if got != want {
				t.Errorf("authorize_url = %q, want %q", got, want)
			}
		}
	}
	type item struct {
		name string
		url  func(*testing.T, string)
	}
	cases := []struct {
		name      string
		providers []config.Provider
		want      []item
	}{
		{"none configured", nil, nil},
		{"ordered by name, on the public endpoints", []config.Provider{google, github},
			[]item{{"github", exactly(githubURL)}, {"google", googleURL}}},
		{"on a configured authorize_url", []config.Provider{enterprise},
			[]item{{"github", exactly("https://ghe.example/login/oauth/authorize?client_id=gh-id&scope=user%3Aemail")}}},
		{"an OpenID Connect provider beside github", []config.Provider{keycloak, github},
			[]item{{"github", exactly(githubURL)}, {"kc", keycloakURL}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTestHub(t, withProviders(tc.providers...))

			r := h.get("/api/v1/auth/providers", "")

			if r.status != 200 {
				t.Fatalf("status = %d, want 200; body %s", r.status, r.body)
			}
			if cc := r.header.Get("Cache-Control"); cc != "public, max-age=300" {
				t.Errorf("Cache-Control = %q, want public, max-age=300", cc)
			}
			var list struct {
				Items      []map[string]json.RawMessage `json:"items"`
				NextCursor *string                      `json:"next_cursor"`
			}
			if err := json.Unmarshal(r.body, &list); err != nil || list.Items == nil {
				t.Fatalf("body %s is not a list with an items array (%v)", r.body, err)
			}
			if list.NextCursor != nil {
				t.Errorf("next_cursor = %q, want null", *list.NextCursor)
			}
			if len(list.Items) != len(tc.want) {
				t.Fatalf("items = %s, want %d", r.body, len(tc.want))
			}
			for i, it := range list.Items {
				if keys := slices.Sorted(maps.Keys(it)); !slices.Equal(keys, []string{"authorize_url", "name"}) {
					t.Errorf("item %d has the members %v, want authorize_url and name", i, keys)
				}
				var name, authorizeURL string
				_ = json.Unmarshal(it["name"], &name)
				_ = json.Unmarshal(it["authorize_url"], &authorizeURL)
				if name != tc.want[i].name {
					t.Errorf("item %d name = %q, want %q", i, name, tc.want[i].name)
				}
				tc.want[i].url(t, authorizeURL)
			}
			for _, secret := range []string{"gh-secret", "gg-secret", "oi-secret"} {
				if strings.Contains(string(r.body), secret) {
					t.Errorf("body holds the client secret %s", secret)
				}
				for k, vs := range r.header {
					if strings.Contains(strings.Join(vs, " "), secret) {
						t.Errorf("header %s holds the client secret %s", k, secret)
					}
				}
			}
		})
	}
}

// providerNames lists the providers of an answer of GET /auth/providers.
func providerNames(t *testing.T, r response) []string {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("GET /auth/providers = %d %s, want 200", r.status, r.body)
	}
	var list struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(r.body, &list); err != nil {
		t.Fatalf("body %s: %v", r.body, err)
	}
	names := []string{}
	for _, it := range list.Items {
		names = append(names, it.Name)
	}
	return names
}

// authorizeEndpoint is the authorize_url of the provider name in an answer
// of GET /auth/providers, without its query.
func authorizeEndpoint(t *testing.T, r response, name string) string {
	t.Helper()
	var list struct {
		Items []struct {
			Name         string `json:"name"`
			AuthorizeURL string `json:"authorize_url"`
		} `json:"items"`
	}
	if err := json.Unmarshal(r.body, &list); err != nil {
		t.Fatalf("body %s: %v", r.body, err)
	}
	for _, it := range list.Items {
		if it.Name == name {
			base, _, _ := strings.Cut(it.AuthorizeURL, "?")
			return base
		}
	}
	t.Fatalf("answer %s lists no provider %s", r.body, name)
	return ""
}

func TestProviders_TakesTheEndpointsATableLeavesOutFromTheDiscoveryDocument(t *testing.T) {
	t.Parallel()
	const realm = "/realms/r"
	cases := []struct {
		name string
		// provider configures the provider on the fake, and document, when
		// not nil, changes the document the fake answers under path.
		provider  func(f *fakeProvider) config.Provider
		path      string
		document  func(f *fakeProvider, doc map[string]any)
		authorize func(f *fakeProvider) string
		reads     int
	}{
		{"by its issuer alone", func(f *fakeProvider) config.Provider { return f.discovered("kc") }, fakeDiscoveryPath, nil,
			func(f *fakeProvider) string { return f.srv.URL + "/authorize" }, 1},
		{"an issuer with a path", func(f *fakeProvider) config.Provider {
			p := f.discovered("kc")
			p.Issuer += realm
			return p
		}, realm + fakeDiscoveryPath, func(f *fakeProvider, doc map[string]any) { doc["issuer"] = f.srv.URL + realm },
			func(f *fakeProvider) string { return f.srv.URL + "/authorize" }, 1},
		{"a configured issuer that ends in a slash", func(f *fakeProvider) config.Provider {
			p := f.discovered("kc")
			p.Issuer += realm + "/"
			return p
		}, realm + fakeDiscoveryPath, func(f *fakeProvider, doc map[string]any) { doc["issuer"] = f.srv.URL + realm },
			func(f *fakeProvider) string { return f.srv.URL + "/authorize" }, 1},
		{"a document whose issuer ends in a slash", func(f *fakeProvider) config.Provider { return f.discovered("kc") },
			fakeDiscoveryPath, func(f *fakeProvider, doc map[string]any) { doc["issuer"] = f.srv.URL + "/" },
			func(f *fakeProvider) string { return f.srv.URL + "/authorize" }, 1},
		{"a written authorize_url wins over the document's", func(f *fakeProvider) config.Provider {
			p := f.discovered("kc")
			p.AuthorizeURL = "https://sso.example/login"
			return p
		}, fakeDiscoveryPath, func(_ *fakeProvider, doc map[string]any) { delete(doc, "authorization_endpoint") },
			func(*fakeProvider) string { return "https://sso.example/login" }, 1},
		{"three written URLs and an issuer", func(f *fakeProvider) config.Provider {
			p := f.provider("kc")
			p.Issuer = f.srv.URL
			return p
		}, fakeDiscoveryPath, nil, func(f *fakeProvider) string { return f.srv.URL + "/authorize" }, 0},
		{"three written URLs and no issuer", func(f *fakeProvider) config.Provider { return f.provider("kc") },
			fakeDiscoveryPath, nil, func(f *fakeProvider) string { return f.srv.URL + "/authorize" }, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeProvider(t)
			doc := f.document()
			if tc.document != nil {
				tc.document(f, doc)
			}
			f.answer(tc.path, http.StatusOK, doc)
			h := newTestHub(t, withDiscovery(0, tc.provider(f)))

			if len(h.failures) != 0 {
				t.Errorf("failures at the start = %+v, want none", h.failures)
			}
			for range 3 {
				r := h.get("/api/v1/auth/providers", "")
				if names := providerNames(t, r); !slices.Equal(names, []string{"kc"}) {
					t.Fatalf("providers = %v, want kc", names)
				}
				if got, want := authorizeEndpoint(t, r, "kc"), tc.authorize(f); got != want {
					t.Errorf("authorize endpoint = %q, want %q", got, want)
				}
				if cc := r.header.Get("Cache-Control"); cc != "public, max-age=300" {
					t.Errorf("Cache-Control = %q, want public, max-age=300", cc)
				}
			}
			if paths := f.paths(); len(paths) != tc.reads || (tc.reads == 1 && paths[0] != tc.path) {
				t.Errorf("the issuer received %v, want %d request(s) for %s", paths, tc.reads, tc.path)
			}
		})
	}
}

func TestProviders_StartsWithoutAProviderWhoseDiscoveryDocumentCannotBeUsed(t *testing.T) {
	t.Parallel()
	const timeout = 300 * time.Millisecond
	github := config.Provider{Name: "github", ClientID: "gh-id", ClientSecret: "gh-secret"}.WithPublicEndpoints()
	cases := []struct {
		name   string
		script func(f *fakeProvider, p *config.Provider)
		// timeout bounds the read; 0 is the service's 10 s, which only a
		// row that waits for it shortens.
		timeout time.Duration
		reason  string
	}{
		{"the issuer refuses the connection", func(_ *fakeProvider, p *config.Provider) {
			closed := httptest.NewServer(http.NotFoundHandler())
			closed.Close()
			p.Issuer = closed.URL
		}, 0, "did not answer"},
		{"the issuer outlasts the timeout", func(f *fakeProvider, _ *config.Provider) { f.hold(fakeDiscoveryPath) }, timeout, "did not answer"},
		{"the issuer redirects to a host its endpoints may not be on", func(f *fakeProvider, p *config.Provider) {
			// The document behind the redirect is one the hub would accept.
			ln, err := net.Listen("tcp", "[::1]:0")
			if err != nil {
				t.Skipf("no IPv6 loopback to redirect to: %v", err)
			}
			redirecting := httptest.NewServer(nil)
			t.Cleanup(redirecting.Close)
			doc := f.document()
			doc["issuer"] = redirecting.URL
			target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(doc)
			}))
			target.Listener.Close()
			target.Listener = ln
			target.Start()
			t.Cleanup(target.Close)
			redirecting.Config.Handler = http.RedirectHandler(target.URL+fakeDiscoveryPath, http.StatusFound)
			p.Issuer = redirecting.URL
		}, 0, "did not answer"},
		{"status 404", func(*fakeProvider, *config.Provider) {}, 0, "status 404"},
		{"status 500", func(f *fakeProvider, _ *config.Provider) {
			f.answer(fakeDiscoveryPath, http.StatusInternalServerError, f.document())
		}, 0, "status 500"},
		{"a body that is not JSON", func(f *fakeProvider, _ *config.Provider) { f.answer(fakeDiscoveryPath, http.StatusOK, "nope-body") }, 0, "not a JSON object"},
		{"a body that is an array", func(f *fakeProvider, _ *config.Provider) { f.answer(fakeDiscoveryPath, http.StatusOK, "[]") }, 0, "not a JSON object"},
		{"another issuer", func(f *fakeProvider, _ *config.Provider) {
			doc := f.document()
			doc["issuer"] = "https://other.example"
			f.answer(fakeDiscoveryPath, http.StatusOK, doc)
		}, 0, "another issuer"},
		{"no issuer in the document", func(f *fakeProvider, _ *config.Provider) {
			doc := f.document()
			delete(doc, "issuer")
			f.answer(fakeDiscoveryPath, http.StatusOK, doc)
		}, 0, "another issuer"},
		{"no token_endpoint", func(f *fakeProvider, _ *config.Provider) {
			doc := f.document()
			delete(doc, "token_endpoint")
			f.answer(fakeDiscoveryPath, http.StatusOK, doc)
		}, 0, "token_endpoint"},
		{"an authorization_endpoint that is a number", func(f *fakeProvider, _ *config.Provider) {
			doc := f.document()
			doc["authorization_endpoint"] = 7
			f.answer(fakeDiscoveryPath, http.StatusOK, doc)
		}, 0, "authorization_endpoint"},
		{"a userinfo_endpoint in plain http on another host", func(f *fakeProvider, _ *config.Provider) {
			doc := f.document()
			doc["userinfo_endpoint"] = "http://idp.example/userinfo-body"
			f.answer(fakeDiscoveryPath, http.StatusOK, doc)
		}, 0, "userinfo_endpoint"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeProvider(t)
			p := f.discovered("kc")
			tc.script(f, &p)

			h := newTestHub(t, withProviders(github), withDiscovery(tc.timeout, p))

			if len(h.failures) != 1 || h.failures[0].Provider != "kc" || !strings.Contains(h.failures[0].Reason, tc.reason) {
				t.Fatalf("failures at the start = %+v, want one of kc whose reason holds %q", h.failures, tc.reason)
			}
			for _, s := range []string{"oi-secret", "nope-body", "userinfo-body", "other.example"} {
				if strings.Contains(h.failures[0].Reason, s) {
					t.Errorf("reason %q holds %q", h.failures[0].Reason, s)
				}
			}
			if names := providerNames(t, h.get("/api/v1/auth/providers", "")); !slices.Equal(names, []string{"github"}) {
				t.Errorf("providers = %v, want github alone", names)
			}
		})
	}

	t.Run("several issuers that do not answer are waited for together", func(t *testing.T) {
		t.Parallel()
		var ps []config.Provider
		for _, name := range []string{"a", "b", "c"} {
			f := newFakeProvider(t)
			f.hold(fakeDiscoveryPath)
			ps = append(ps, f.discovered(name))
		}
		providers := identity.NewProviders(ps, identity.DiscoveryOptions{Timeout: 2 * time.Second})

		begun := time.Now()
		failures := providers.Discover(context.Background())

		// Read one after the other, the three would take 6 s.
		const together = 2 * time.Second
		if took := time.Since(begun); took < together || took >= 2*together {
			t.Errorf("the reads took %v, want one timeout of %v and less than two", took, together)
		}
		if len(failures) != 3 {
			t.Errorf("failures = %+v, want one for each of the three providers", failures)
		}
	})
}

func TestProviders_LeavesOutAProviderThatIsNotReadyAndForbidsCachingTheList(t *testing.T) {
	t.Parallel()
	github := config.Provider{Name: "github", ClientID: "gh-id", ClientSecret: "gh-secret"}.WithPublicEndpoints()
	f := newFakeProvider(t)
	f.answer(fakeDiscoveryPath, http.StatusInternalServerError, "down")
	h := newTestHub(t, withProviders(github), withDiscovery(0, f.discovered("kc")))

	r := h.get("/api/v1/auth/providers", "")

	if names := providerNames(t, r); !slices.Equal(names, []string{"github"}) {
		t.Errorf("providers = %v, want github alone", names)
	}
	if cc := r.header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestProviders_ReadsTheDiscoveryDocumentAgainAtMostEvery30Seconds(t *testing.T) {
	t.Parallel()
	// down is a hub that started while the provider kc answered 500 for its
	// discovery document, which was read once, at the hub's start.
	down := func(t *testing.T) (*testHub, *fakeProvider) {
		t.Helper()
		f := newFakeProvider(t)
		f.answer(fakeDiscoveryPath, http.StatusInternalServerError, "down")
		f.answer(fakeUserPath, http.StatusOK, map[string]any{"sub": "s-1", "preferred_username": "alice", "email": "a@x", "email_verified": true})
		h := newTestHub(t, withDiscovery(0, f.discovered("kc")))
		if n := f.reads(); n != 1 {
			t.Fatalf("reads at the start = %d, want 1", n)
		}
		return h, f
	}
	list := func(t *testing.T, h *testHub) (names []string, cacheControl string) {
		t.Helper()
		r := h.get("/api/v1/auth/providers", "")
		return providerNames(t, r), r.header.Get("Cache-Control")
	}
	login := func(h *testHub) response {
		return h.callback(map[string]any{"provider": "kc", "code": "code-1", "redirect_uri": redirectURI})
	}
	wantReads := func(t *testing.T, f *fakeProvider, want int) {
		t.Helper()
		if n := f.reads(); n != want {
			t.Errorf("reads of the discovery document = %d, want %d", n, want)
		}
	}

	t.Run("a list request reads it after 30 s and never again once it is accepted", func(t *testing.T) {
		t.Parallel()
		h, f := down(t)
		f.answer(fakeDiscoveryPath, http.StatusOK, f.document())

		h.advance(29 * time.Second)
		if names, cc := list(t, h); len(names) != 0 || cc != "no-store" {
			t.Errorf("after 29 s: providers = %v with Cache-Control %q, want none and no-store", names, cc)
		}
		if r := login(h); r.status != http.StatusServiceUnavailable {
			t.Errorf("after 29 s: login = %d %s, want 503", r.status, r.body)
		}
		wantReads(t, f, 1)

		h.advance(time.Second)
		if names, cc := list(t, h); !slices.Equal(names, []string{"kc"}) || cc != "public, max-age=300" {
			t.Errorf("after 30 s: providers = %v with Cache-Control %q, want kc and public, max-age=300", names, cc)
		}
		wantReads(t, f, 2)

		h.advance(time.Minute)
		list(t, h)
		if r := login(h); r.status != http.StatusOK {
			t.Errorf("once ready: login = %d %s, want 200", r.status, r.body)
		}
		wantReads(t, f, 2)
	})

	t.Run("a login reads it after 30 s and goes on", func(t *testing.T) {
		t.Parallel()
		h, f := down(t)
		f.answer(fakeDiscoveryPath, http.StatusOK, f.document())
		h.advance(30 * time.Second)

		r := login(h)

		if r.status != http.StatusOK {
			t.Errorf("login = %d %s, want 200", r.status, r.body)
		}
		wantReads(t, f, 2)
		if paths := f.paths(); !slices.Equal(paths[2:], []string{fakeTokenPath, fakeUserPath}) {
			t.Errorf("after the two reads the provider received %v, want the token and the user request", paths[2:])
		}
	})

	t.Run("a read that fails again is logged and starts the 30 s anew", func(t *testing.T) {
		t.Parallel()
		h, f := down(t)

		h.advance(30 * time.Second)
		list(t, h)
		wantReads(t, f, 2)
		if log := h.log.String(); strings.Count(log, `"level":"WARN"`) != 1 || !strings.Contains(log, `"provider":"kc"`) || !strings.Contains(log, "status 500") {
			t.Errorf("log = %s, want one warning that names kc and status 500", log)
		}
		h.advance(29 * time.Second)
		list(t, h)
		wantReads(t, f, 2)
		h.advance(time.Second)
		list(t, h)
		wantReads(t, f, 3)
	})

	t.Run("a read goes on when the request that started it is abandoned", func(t *testing.T) {
		t.Parallel()
		h, f := down(t)
		f.answer(fakeDiscoveryPath, http.StatusOK, f.document())
		release := f.gate(fakeDiscoveryPath)
		defer release()
		h.advance(30 * time.Second)

		ctx, abandon := context.WithCancel(context.Background())
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil).WithContext(ctx)
			h.srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
		}()
		select {
		case <-f.holding:
		case <-time.After(10 * time.Second):
			t.Fatal("the request started no read")
		}
		abandon()
		// Time for a read that followed its request to notice; one that
		// does not is still waiting whenever the answer is released.
		time.Sleep(100 * time.Millisecond)
		release()
		<-answered

		if names, _ := list(t, h); !slices.Equal(names, []string{"kc"}) {
			t.Errorf("providers = %v, want kc: the read the abandoned request started was accepted", names)
		}
		wantReads(t, f, 2)
		if log := h.log.String(); strings.Contains(log, `"level":"WARN"`) {
			t.Errorf("log = %s, want no warning", log)
		}
	})

	t.Run("a request that arrives while a read is running starts no second one", func(t *testing.T) {
		t.Parallel()
		h, f := down(t)
		f.answer(fakeDiscoveryPath, http.StatusOK, f.document())
		release := f.gate(fakeDiscoveryPath)
		defer release()
		h.advance(30 * time.Second)

		first := make(chan []string, 1)
		go func() {
			r := h.get("/api/v1/auth/providers", "")
			var names []string
			if r.status == http.StatusOK && strings.Contains(string(r.body), `"kc"`) {
				names = []string{"kc"}
			}
			first <- names
		}()
		select {
		case <-f.holding:
		case <-time.After(10 * time.Second):
			t.Fatal("the first request started no read")
		}
		if names, cc := list(t, h); len(names) != 0 || cc != "no-store" {
			t.Errorf("during the read: providers = %v with Cache-Control %q, want none and no-store", names, cc)
		}
		if r := login(h); r.status != http.StatusServiceUnavailable {
			t.Errorf("during the read: login = %d %s, want 503", r.status, r.body)
		}
		wantReads(t, f, 2)
		release()

		if names := <-first; !slices.Equal(names, []string{"kc"}) {
			t.Errorf("the request that read the document listed %v, want kc", names)
		}
		wantReads(t, f, 2)
	})
}

func TestPublicRoutes_AnswerTheSameWhateverTheAuthorizationHeader(t *testing.T) {
	t.Parallel()
	h := newTestHub(t, withProviders(config.Provider{Name: "github", ClientID: "gh-id", ClientSecret: "gh-secret"}))
	revoked, rec := h.seedKey(h.seedUser("alice").ID, 90)
	h.revoke(rec.KeyID)
	routes := []struct {
		method, path string
		body         any
		status       int
	}{
		{http.MethodGet, "/api/v1/auth/providers", nil, 200},
		{http.MethodPost, "/api/v1/auth/callback", map[string]any{}, 400},
	}
	for _, rt := range routes {
		send := func(authorization string) response {
			header := http.Header{}
			if authorization != "" {
				header.Set("Authorization", authorization)
			}
			return h.do(rt.method, rt.path, rt.body, header)
		}
		absent := send("")
		for _, authorization := range []string{"", "Bearer hello", "Bearer " + revoked, "Basic x"} {
			r := send(authorization)
			if r.status != rt.status || !bytes.Equal(r.body, absent.body) {
				t.Errorf("%s %s with Authorization %q = %d %s, want %d %s", rt.method, rt.path, authorization, r.status, r.body, rt.status, absent.body)
			}
		}
	}
	if h.provider.calls != 0 {
		t.Errorf("the provider was called %d times, want none", h.provider.calls)
	}
}
