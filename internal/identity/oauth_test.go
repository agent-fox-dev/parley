package identity_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/config"
	"github.com/agent-fox-dev/parley/internal/identity"
)

// The paths the fake provider answers: its token URL, its user URL and
// GitHub's e-mail list under the user URL.
const (
	fakeTokenPath  = "/token"
	fakeUserPath   = "/user"
	fakeEmailsPath = "/user/emails"
	// fakeDiscoveryPath is where the fake answers its discovery document
	// when it is an OpenID Connect provider whose issuer is its own URL.
	fakeDiscoveryPath = "/.well-known/openid-configuration"
)

// fakeProvider is an identity provider served by httptest. It answers each
// path from a script the test sets, the token URL with {"access_token":
// "at-1"} until told otherwise and an unscripted path with 404, and records
// every request it receives.
type fakeProvider struct {
	srv *httptest.Server

	mu       sync.Mutex
	answers  map[string]fakeAnswer
	requests []fakeRequest

	// abandoned receives the path of each delayed or held answer whose
	// client went away first, and holding the path of each held answer's
	// request as it arrives.
	abandoned, holding chan string
}

type fakeAnswer struct {
	status int // 0 is 200
	body   string
	delay  time.Duration
	hold   bool          // answer only after the client went away, which it never sees
	gate   chan struct{} // answer once it is closed
}

type fakeRequest struct {
	method, path string
	header       http.Header
	form         url.Values // the form-encoded body; empty for a GET
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	f := &fakeProvider{answers: map[string]fakeAnswer{}, abandoned: make(chan string, 16), holding: make(chan string, 16)}
	f.answer(fakeTokenPath, http.StatusOK, map[string]any{"access_token": "at-1"})
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		// Closing the connections releases a held answer whose client stayed.
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

// answer scripts path's answer: body as it is when it is a string, else
// marshalled to JSON.
func (f *fakeProvider) answer(path string, status int, body any) {
	raw, ok := body.(string)
	if !ok {
		b, err := json.Marshal(body)
		if err != nil {
			panic(err)
		}
		raw = string(b)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.answers[path]
	a.status, a.body = status, raw
	f.answers[path] = a
}

// delay holds path's answer back by d, or until the client goes away.
func (f *fakeProvider) delay(path string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.answers[path]
	a.delay = d
	f.answers[path] = a
}

// hold holds path's answer back until the client goes away, so that a call
// that ends does so because its client gave up, however slowly the test runs.
func (f *fakeProvider) hold(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.answers[path]
	a.hold = true
	f.answers[path] = a
}

func (f *fakeProvider) serve(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), form: r.PostForm})
	a, ok := f.answers[r.URL.Path]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	var answerAt <-chan time.Time
	if a.hold || a.gate != nil {
		select {
		case f.holding <- r.URL.Path:
		default:
		}
	} else {
		answerAt = time.After(a.delay)
	}
	select {
	case <-answerAt:
	case <-a.gate:
	case <-r.Context().Done():
		select {
		case f.abandoned <- r.URL.Path:
		default:
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(cmp.Or(a.status, http.StatusOK))
	io.WriteString(w, a.body)
}

// provider is the configuration of the provider name with its endpoints on
// the fake. Its client id and secret are gh-id and gh-secret for github,
// gg-id and gg-secret for google. Any other name is an OpenID Connect
// provider that writes its three endpoints and requires a verified e-mail,
// with oi-id and oi-secret.
func (f *fakeProvider) provider(name string) config.Provider {
	p := config.Provider{
		Name:         name,
		AuthorizeURL: f.srv.URL + "/authorize", TokenURL: f.srv.URL + fakeTokenPath, UserinfoURL: f.srv.URL + fakeUserPath,
	}
	short, known := map[string]string{"github": "gh", "google": "gg"}[name]
	if !known {
		short, p.Type, p.RequireVerifiedEmail = "oi", config.TypeOIDC, true
	}
	p.ClientID, p.ClientSecret = short+"-id", short+"-secret"
	return p
}

// gate holds path's answer back until the returned function is called, and
// reports each request that waits on f.holding.
func (f *fakeProvider) gate(path string) (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.answers[path]
	a.gate = make(chan struct{})
	f.answers[path] = a
	return sync.OnceFunc(func() { close(a.gate) })
}

// document is the discovery document of the fake as an OpenID Connect
// provider: its own URL as the issuer and its three endpoints.
func (f *fakeProvider) document() map[string]any {
	return map[string]any{
		"issuer":                 f.srv.URL,
		"authorization_endpoint": f.srv.URL + "/authorize",
		"token_endpoint":         f.srv.URL + fakeTokenPath,
		"userinfo_endpoint":      f.srv.URL + fakeUserPath,
	}
}

// discovered is the configuration of an OpenID Connect provider name that
// writes no endpoint and names the fake as its issuer.
func (f *fakeProvider) discovered(name string) config.Provider {
	return config.Provider{
		Type: config.TypeOIDC, Name: name, ClientID: "oi-id", ClientSecret: "oi-secret", RequireVerifiedEmail: true,
		Issuer: f.srv.URL,
	}
}

// reads is how often the fake's discovery document was requested.
func (f *fakeProvider) reads() int {
	n := 0
	for _, p := range f.paths() {
		if strings.HasSuffix(p, fakeDiscoveryPath) {
			n++
		}
	}
	return n
}

// recorded returns the requests received so far, in order.
func (f *fakeProvider) recorded() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeProvider) paths() []string {
	var paths []string
	for _, r := range f.recorded() {
		paths = append(paths, r.path)
	}
	return paths
}

// errorKind names which of the client's error kinds err is.
func errorKind(err error) string {
	rejected, upstream, unverified := errors.Is(err, identity.ErrRejected), errors.Is(err, identity.ErrUpstream), errors.Is(err, identity.ErrEmailNotVerified)
	switch {
	case rejected && !upstream && !unverified:
		return "rejected"
	case upstream && !rejected && !unverified:
		return "upstream"
	case unverified && !rejected && !upstream:
		return "unverified"
	}
	return fmt.Sprintf("neither or both kinds: %v", err)
}

const redirectURI = "http://127.0.0.1:5000/callback"

func TestOAuthClient_ReadsTheIdentityTheProviderVouchesFor(t *testing.T) {
	t.Parallel()
	type object = map[string]any
	emails := []object{{"email": "old@x", "primary": false, "verified": true}, {"email": "a@x", "primary": true, "verified": true}}
	github := func(username, fullName string) identity.Identity {
		return identity.Identity{Provider: "github", ProviderID: "123", Username: username, FullName: fullName, Email: "a@x"}
	}
	google := func(username, fullName string) identity.Identity {
		return identity.Identity{Provider: "google", ProviderID: "1099", Username: username, FullName: fullName, Email: "a@x"}
	}
	oidc := func(username, fullName string) identity.Identity {
		return identity.Identity{Provider: "kc", ProviderID: "s-1", Username: username, FullName: fullName, Email: "a@x"}
	}
	cases := []struct {
		name, provider string
		user           object
		readsEmails    bool
		unverified     bool // the OpenID Connect provider's table says require_verified_email = false
		want           identity.Identity
	}{
		{"oidc", "kc", object{"sub": "s-1", "preferred_username": "alice", "name": "Alice A", "email": "a@x", "email_verified": true},
			false, false, oidc("alice", "Alice A")},
		{"oidc with a padded preferred_username", "kc", object{"sub": "s-1", "preferred_username": " alice ", "email": "a@x", "email_verified": true},
			false, false, oidc("alice", "")},
		{"oidc with a blank preferred_username", "kc", object{"sub": "s-1", "preferred_username": "  ", "name": "Alice A", "email": "a@x", "email_verified": true},
			false, false, oidc("Alice A", "Alice A")},
		{"oidc without a preferred_username", "kc", object{"sub": "s-1", "name": " Alice A ", "email": "a@x", "email_verified": true},
			false, false, oidc("Alice A", " Alice A ")},
		{"oidc without a username or a name", "kc", object{"sub": "s-1", "email": "a@x", "email_verified": true}, false, false, oidc("kc-s-1", "")},
		{"oidc with claims of other types beside the ones it reads", "kc",
			object{"sub": "s-1", "preferred_username": "alice", "email": "a@x", "email_verified": true, "groups": []string{"a"}, "address": object{"x": 1}},
			false, false, oidc("alice", "")},
		{"oidc taking an address that is not verified", "kc", object{"sub": "s-1", "preferred_username": "alice", "email": "a@x", "email_verified": false},
			false, true, oidc("alice", "")},
		{"oidc taking an address without email_verified", "kc", object{"sub": "s-1", "preferred_username": "alice", "email": "a@x"},
			false, true, oidc("alice", "")},
		{"oidc taking an address whose email_verified is a string", "kc", object{"sub": "s-1", "preferred_username": "alice", "email": "a@x", "email_verified": "true"},
			false, true, oidc("alice", "")},
		{"github", "github", object{"id": 123, "login": "alice", "name": "Alice A", "email": "a@x"}, false, false, github("alice", "Alice A")},
		{"github hiding the address", "github", object{"id": 123, "login": "alice", "email": nil}, true, false, github("alice", "")},
		{"github with an empty address", "github", object{"id": 123, "login": "alice", "email": ""}, true, false, github("alice", "")},
		{"github with a padded login", "github", object{"id": 123, "login": "  alice ", "email": "a@x"}, false, false, github("alice", "")},
		{"github with an empty login", "github", object{"id": 123, "login": "", "email": "a@x"}, false, false, github("github-123", "")},
		{"github without a login", "github", object{"id": 123, "email": "a@x"}, false, false, github("github-123", "")},
		{"google", "google", object{"sub": "1099", "name": "Alice Smith", "email": "a@x", "email_verified": true}, false, false, google("Alice Smith", "Alice Smith")},
		{"google without a name", "google", object{"sub": "1099", "email": "a@x", "email_verified": true}, false, false, google("google-1099", "")},
		{"google with a blank name", "google", object{"sub": "1099", "name": "   ", "email": "a@x", "email_verified": true}, false, false, google("google-1099", "   ")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeProvider(t)
			f.answer(fakeUserPath, http.StatusOK, tc.user)
			f.answer(fakeEmailsPath, http.StatusOK, emails)
			p := f.provider(tc.provider)
			p.RequireVerifiedEmail = p.RequireVerifiedEmail && !tc.unverified
			client := identity.NewOAuthClient(nil, 0)

			got, err := client.Identity(context.Background(), p, "code-1", redirectURI)
			if err != nil {
				t.Fatalf("Identity: %v", err)
			}
			if got != tc.want {
				t.Errorf("identity = %+v, want %+v", got, tc.want)
			}
			wantPaths := []string{fakeTokenPath, fakeUserPath}
			if tc.readsEmails {
				wantPaths = append(wantPaths, fakeEmailsPath)
			}
			if paths := f.paths(); !slices.Equal(paths, wantPaths) {
				t.Fatalf("requested %v, want %v", paths, wantPaths)
			}
			reqs := f.recorded()
			wantForm := url.Values{"client_id": {p.ClientID}, "client_secret": {p.ClientSecret}, "code": {"code-1"},
				"redirect_uri": {redirectURI}, "grant_type": {"authorization_code"}}
			if r := reqs[0]; r.method != http.MethodPost || r.header.Get("Accept") != "application/json" || !maps.EqualFunc(r.form, wantForm, slices.Equal) {
				t.Errorf("token request = %s Accept %q form %v, want POST Accept application/json form %v", r.method, r.header.Get("Accept"), r.form, wantForm)
			}
			for _, r := range reqs[1:] {
				if r.method != http.MethodGet || r.header.Get("Authorization") != "Bearer at-1" {
					t.Errorf("%s = %s Authorization %q, want GET Bearer at-1", r.path, r.method, r.header.Get("Authorization"))
				}
			}
		})
	}
}

func TestOAuthClient_ReportsARejectedCodeOrAFailingProvider(t *testing.T) {
	t.Parallel()
	type object = map[string]any
	type reply struct {
		status int
		body   any
	}
	githubUser := reply{http.StatusOK, object{"id": 123, "login": "alice", "email": "a@x"}}
	hiddenAddress := reply{http.StatusOK, object{"id": 123, "login": "alice", "email": nil}}
	token, user, emails := fakeTokenPath, fakeUserPath, fakeEmailsPath
	cases := []struct {
		name, provider string
		refused        bool // the token URL refuses the connection
		replies        map[string]reply
		want           string
		wantPaths      []string
	}{
		{"token 200 with an error member", "github", false, map[string]reply{token: {http.StatusOK, object{"error": "bad_verification_code"}}},
			"rejected", []string{token}},
		{"token 400 with an error member", "github", false, map[string]reply{token: {http.StatusBadRequest, object{"error": "invalid_grant"}}},
			"rejected", []string{token}},
		{"token URL refusing the connection", "github", true, nil, "upstream", nil},
		{"token 503", "github", false, map[string]reply{token: {http.StatusServiceUnavailable, "provider body: down"}}, "upstream", []string{token}},
		{"token 503 with an error member", "github", false, map[string]reply{token: {http.StatusServiceUnavailable, object{"error": "temporarily_unavailable"}}},
			"upstream", []string{token}},
		{"token 200 not JSON", "github", false, map[string]reply{token: {http.StatusOK, "not json"}}, "upstream", []string{token}},
		{"token 200 without an access token", "github", false, map[string]reply{token: {http.StatusOK, object{}}}, "upstream", []string{token}},
		{"user URL 401", "github", false, map[string]reply{user: {http.StatusUnauthorized, object{"message": "Bad credentials"}}},
			"upstream", []string{token, user}},
		{"user URL 500", "github", false, map[string]reply{user: {http.StatusInternalServerError, "provider body: broken"}},
			"upstream", []string{token, user}},
		{"user URL 200 not an object", "github", false, map[string]reply{user: {http.StatusOK, "[1,2]"}}, "upstream", []string{token, user}},
		{"github user without an id", "github", false, map[string]reply{user: {http.StatusOK, object{"login": "alice", "email": "a@x"}}},
			"upstream", []string{token, user}},
		{"github without a primary verified address", "github", false, map[string]reply{user: hiddenAddress,
			emails: {http.StatusOK, []object{{"email": "a@x", "primary": true, "verified": false}, {"email": "b@x", "primary": false, "verified": true}}}},
			"upstream", []string{token, user, emails}},
		{"github with an empty e-mail list", "github", false, map[string]reply{user: hiddenAddress, emails: {http.StatusOK, []object{}}},
			"upstream", []string{token, user, emails}},
		{"e-mail list URL 500", "github", false, map[string]reply{user: hiddenAddress, emails: {http.StatusInternalServerError, "provider body: broken"}},
			"upstream", []string{token, user, emails}},
		{"google without a sub", "google", false, map[string]reply{user: {http.StatusOK, object{"name": "Alice", "email": "a@x", "email_verified": true}}},
			"upstream", []string{token, user}},
		{"google with an unverified address", "google", false, map[string]reply{user: {http.StatusOK, object{"sub": "1099", "email": "a@x", "email_verified": false}}},
			"upstream", []string{token, user}},
		{"google verified without an address", "google", false, map[string]reply{user: {http.StatusOK, object{"sub": "1099", "email_verified": true}}},
			"upstream", []string{token, user}},
		{"oidc token 400 with an error member", "kc", false, map[string]reply{token: {http.StatusBadRequest, object{"error": "invalid_grant"}}},
			"rejected", []string{token}},
		{"oidc userinfo 500", "kc", false, map[string]reply{user: {http.StatusInternalServerError, "provider body: broken"}}, "upstream", []string{token, user}},
		{"oidc userinfo 401", "kc", false, map[string]reply{user: {http.StatusUnauthorized, object{"error": "invalid_token"}}}, "upstream", []string{token, user}},
		{"oidc userinfo 200 an array", "kc", false, map[string]reply{user: {http.StatusOK, "[]"}}, "upstream", []string{token, user}},
		{"oidc userinfo 200 not JSON", "kc", false, map[string]reply{user: {http.StatusOK, "nope-body"}}, "upstream", []string{token, user}},
		{"oidc userinfo 200 null", "kc", false, map[string]reply{user: {http.StatusOK, "null"}}, "upstream", []string{token, user}},
		{"oidc without a sub", "kc", false, map[string]reply{user: {http.StatusOK, object{"email": "a@x", "email_verified": true}}},
			"upstream", []string{token, user}},
		{"oidc with an empty sub", "kc", false, map[string]reply{user: {http.StatusOK, object{"sub": "", "email": "a@x", "email_verified": true}}},
			"upstream", []string{token, user}},
		{"oidc with a sub that is a number", "kc", false, map[string]reply{user: {http.StatusOK, object{"sub": 7, "email": "a@x", "email_verified": true}}},
			"upstream", []string{token, user}},
		{"oidc without an e-mail", "kc", false, map[string]reply{user: {http.StatusOK, object{"sub": "s-1", "email_verified": true}}},
			"upstream", []string{token, user}},
		{"oidc with an empty e-mail", "kc", false, map[string]reply{user: {http.StatusOK, object{"sub": "s-1", "email": "", "email_verified": true}}},
			"upstream", []string{token, user}},
		{"oidc with an e-mail that is a number", "kc", false, map[string]reply{user: {http.StatusOK, object{"sub": "s-1", "email": 7, "email_verified": true}}},
			"upstream", []string{token, user}},
		{"oidc with an address that is not verified", "kc", false, map[string]reply{user: {http.StatusOK, object{"sub": "s-1", "email": "a@x", "email_verified": false}}},
			"unverified", []string{token, user}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeProvider(t)
			f.answer(user, githubUser.status, githubUser.body)
			for path, r := range tc.replies {
				f.answer(path, r.status, r.body)
			}
			p := f.provider(tc.provider)
			if tc.refused {
				closed := httptest.NewServer(http.NotFoundHandler())
				closed.Close()
				p.TokenURL = closed.URL + fakeTokenPath
			}
			client := identity.NewOAuthClient(nil, 0)

			got, err := client.Identity(context.Background(), p, "code-1", redirectURI)
			if kind := errorKind(err); kind != tc.want {
				t.Errorf("error kind = %s, want %s", kind, tc.want)
			}
			if got != (identity.Identity{}) {
				t.Errorf("identity = %+v, want none", got)
			}
			if paths := f.paths(); !slices.Equal(paths, tc.wantPaths) {
				t.Errorf("requested %v, want %v", paths, tc.wantPaths)
			}
			secrets := []string{"code-1", p.ClientSecret, "at-1"}
			for path := range tc.replies {
				secrets = append(secrets, f.answers[path].body)
			}
			for _, s := range secrets {
				if err != nil && strings.Contains(err.Error(), s) {
					t.Errorf("error %q holds %q", err, s)
				}
			}
		})
	}
}

func TestOAuthClient_AbandonsACallThatOutlastsTheTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, slow string
		lag        time.Duration
	}{
		{"token URL", fakeTokenPath, 0},
		{"user URL", fakeUserPath, 0},
		{"token URL on a loaded machine", fakeTokenPath, 100 * time.Millisecond},
		{"user URL on a loaded machine", fakeUserPath, 100 * time.Millisecond},
	}
	for _, tc := range cases {
		slow := tc.slow
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeProvider(t)
			f.answer(fakeUserPath, http.StatusOK, map[string]any{"id": 123, "login": "alice", "email": "a@x"})
			f.hold(slow)
			hc := &http.Client{Transport: steady{f, slow, tc.lag}}
			client := identity.NewOAuthClient(hc, 50*time.Millisecond)

			// The provider never answers, so the call can end only by the
			// client giving up; the default timeout would take far longer.
			start := time.Now()
			got, err := client.Identity(context.Background(), f.provider("github"), "code-1", redirectURI)
			elapsed := time.Since(start)
			if kind := errorKind(err); kind != "upstream" {
				t.Errorf("error kind = %s, want upstream", kind)
			}
			if got != (identity.Identity{}) {
				t.Errorf("identity = %+v, want none", got)
			}
			if elapsed >= identity.DefaultProviderTimeout/3 {
				t.Errorf("Identity returned after %v, want it to give up after its own 50ms timeout", elapsed)
			}
			// The provider sees the connection closed. The bound only keeps a
			// regression from hanging the suite.
			select {
			case path := <-f.abandoned:
				if path != slow {
					t.Errorf("the call to %s was abandoned, want %s", path, slow)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the held call was not abandoned")
			}
		})
	}
}

// steady is the transport of the client in a test of its timeout. It sends
// each request after lag, as a loaded machine does, and keeps that lag from
// deciding the outcome: the timeout does not cut short a call the fake
// answers, and the client giving up on the held call reaches the fake only
// once the fake has its request, so the fake always sees that call
// abandoned.
type steady struct {
	f    *fakeProvider
	held string
	lag  time.Duration
}

func (s steady) RoundTrip(req *http.Request) (*http.Response, error) {
	time.Sleep(s.lag)
	base := s.f.srv.Client().Transport
	if req.URL.Path != s.held {
		return base.RoundTrip(req.WithContext(context.WithoutCancel(req.Context())))
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(req.Context()))
	go func() {
		// The bound only keeps a regression from hanging the suite.
		bound := time.After(30 * time.Second)
		select {
		case <-req.Context().Done():
		case <-bound:
		}
		select {
		case <-s.f.holding:
		case <-bound:
		}
		cancel()
	}()
	return base.RoundTrip(req.WithContext(ctx))
}
