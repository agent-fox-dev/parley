package forge_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/buildinfo"
	"github.com/agent-fox-dev/parley/internal/forge"
	"github.com/agent-fox-dev/parley/internal/forge/forgetest"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/scrub"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// fakeClock is a clock whose sleep is recorded and returns at once.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slept = append(c.slept, d)
	return nil
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeClock) sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.slept)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func get(url string) forge.Request {
	return forge.Request{Method: http.MethodGet, URL: url, Kind: forge.KindGitHub,
		Credential: forge.Credential{Kind: forge.CredentialPAT, Token: "t1"}}
}

func header(name, value string) http.Header { return http.Header{name: {value}} }

func TestForgeRoute_SendsItsVersionAndTheCredentialsToken(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	forges := []struct {
		name, gitURL string
		settings     map[string]json.RawMessage
		prefix       string // of every request's path
		carrier      string // the header the token goes in
		other        string // the credential header that is never sent
		wantToken    func(token string) string
		wantAccept   string // "" for any
	}{
		{"GitHub", "https://github.com/acme/widgets.git", w.github(), forgetest.GitHubPrefix + "/",
			"Authorization", "Private-Token", func(tok string) string { return "Bearer " + tok }, "application/vnd.github+json"},
		{"GitLab", "https://gitlab.example.com/group/sub/proj.git", w.gitlab(), forgetest.GitLabPrefix + "/",
			"Private-Token", "Authorization", func(tok string) string { return tok }, ""},
	}
	credentials := []struct {
		name    string
		secrets []string // name and value pairs
		token   string   // "" for none
	}{
		{"a token", []string{"GIT_PAT", "t1"}, "t1"},
		{"a user name and password", []string{"GIT_USERNAME", "u1", "GIT_PASSWORD", "p1"}, "p1"},
		{"no credential", nil, ""},
	}
	for i, f := range forges {
		for j, c := range credentials {
			slug := fmt.Sprintf("w%d-%d", i, j)
			w.addWorkspace(t, workspace.Workspace{Slug: slug, GitURL: new(f.gitURL), Settings: f.settings})
			for k := 0; k+1 < len(c.secrets); k += 2 {
				w.putSecret(t, slug, c.secrets[k], c.secrets[k+1])
			}
			before := w.fake.Count()
			w.fake.Script(forgetest.Answer{})

			status, body, sent := w.get(t, slug, repositoryPath, w.Token)

			if status != http.StatusOK || sent != 1 {
				t.Errorf("%s with %s: %d %s after %d forge requests, want 200 after 1", f.name, c.name, status, body, sent)
			}
			for _, r := range w.fake.Requests()[before:] {
				if ua := r.Header.Get("User-Agent"); ua != "parleyd/"+buildinfo.Get().Version {
					t.Errorf("%s with %s: User-Agent = %q, want parleyd/%s", f.name, c.name, ua, buildinfo.Get().Version)
				}
				want := []string(nil)
				if c.token != "" {
					want = []string{f.wantToken(c.token)}
				}
				if got := r.Header.Values(f.carrier); !slices.Equal(got, want) {
					t.Errorf("%s with %s: %s = %q, want %q", f.name, c.name, f.carrier, got, want)
				}
				if got := r.Header.Values(f.other); got != nil {
					t.Errorf("%s with %s: sent %s %q", f.name, c.name, f.other, got)
				}
				if accept := r.Header.Get("Accept"); f.wantAccept != "" && accept != f.wantAccept {
					t.Errorf("%s with %s: Accept = %q, want %q", f.name, c.name, accept, f.wantAccept)
				}
				if !strings.HasPrefix(r.Path, f.prefix) {
					t.Errorf("%s with %s: sent %s, want a path below %s", f.name, c.name, r.Path, f.prefix)
				}
			}
		}
	}
}

func TestForgeRoute_SendsTheCredentialTheSecretsHoldAtTheCall(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	w.putSecret(t, "w", "GIT_PAT", "old")
	w.fake.Script(forgetest.Answer{})
	if status, body, _ := w.get(t, "w", repositoryPath, w.Token); status != http.StatusOK {
		t.Fatalf("the read with the old token: %d %s", status, body)
	}
	if got := w.fake.Last(t).Header.Get("Authorization"); got != "Bearer old" {
		t.Fatalf("the read with the old token sent Authorization %q", got)
	}
	before := w.fake.Count()
	w.putSecret(t, "w", "GIT_PAT", "new")
	w.fake.Script(forgetest.Answer{})

	status, body, sent := w.get(t, "w", repositoryPath, w.Token)

	if status != http.StatusOK || sent != 1 {
		t.Errorf("the read after the change: %d %s after %d forge requests, want 200 after 1", status, body, sent)
	}
	for _, r := range w.fake.Requests()[before:] {
		if got := r.Header.Get("Authorization"); got != "Bearer new" {
			t.Errorf("the read after the change sent Authorization %q, want Bearer new", got)
		}
	}
}

func TestForgeRoute_AnswersAClientThatCannotBeBuiltAsInternal(t *testing.T) {
	t.Parallel()
	const token = "s3cr3t-token-value"
	w := newWorld(t)
	repo := forge.Repository{Host: "github.com", Owner: "acme", Name: "widgets"}
	credential := forge.Credential{Kind: forge.CredentialPAT, Token: token}
	resolutions := []struct {
		name string
		res  forge.Resolution
	}{
		{"a forge that is not registered", forge.Resolution{Target: forge.TargetOrigin, Repository: repo,
			Kind: "nosuchforge", APIURL: w.fake.GitHubURL(), Credential: credential}},
		{"an API URL with a query", forge.Resolution{Target: forge.TargetOrigin, Repository: repo,
			Kind: forge.KindGitHub, APIURL: w.fake.GitHubURL() + "?x=1", Credential: credential}},
	}
	for _, c := range resolutions {
		client, err := w.forge.NewClientFor(c.res)
		if err == nil || client != nil {
			t.Errorf("%s: built %v, %v, want no client and an error", c.name, client, err)
			continue
		}
		if _, ok := forge.MapError(err, scrub.New(), token); ok {
			t.Errorf("%s: MapError took %v for a forge failure", c.name, err)
		}
		if strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error %q holds the token", c.name, err)
		}
	}

	w.addWorkspace(t, workspace.Workspace{Slug: "unbuilt", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	w.putSecret(t, "unbuilt", "GIT_PAT", token)
	status, body, sent := w.get(t, "unbuilt", "/forge-probe?forge=nosuchforge", w.Token)
	if status != http.StatusInternalServerError || errorOf(t, body).Type != "internal" || sent != 0 {
		t.Errorf("a probe of an unregistered forge: %d %s after %d forge requests, want 500 internal after none", status, body, sent)
	}
	if line := logLine(w, "unbuilt", "nosuchforge"); line == "" {
		t.Errorf("the hub's log has no line with the slug and the cause:\n%s", w.Log.String())
	}
	if strings.Contains(w.Log.String(), token) {
		t.Errorf("the hub's log holds the forge token:\n%s", w.Log.String())
	}
}

// logLine is the first line of the hub's log that holds every one of
// words, "" when there is none.
func logLine(w *world, words ...string) string {
	for line := range strings.Lines(w.Log.String()) {
		if !slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(line, word) }) {
			return line
		}
	}
	return ""
}

// The proxy variables of the hub's environment are given to the hub; one row
// sets one in the process environment, so this test does not run in
// parallel.
func TestForgeRoute_SendsThroughTheProxyTheHubsEnvironmentNames(t *testing.T) {
	proxy := forgetest.NewPlain(t)
	proxyAddr := strings.TrimPrefix(proxy.URL, "http://")
	const forgeAddr = "example.com:443"
	cases := []struct {
		name       string
		env        map[string]string // the hub's
		process    map[string]string
		viaProxy   bool // else the forge is contacted directly
		wantStatus int
	}{
		{"HTTPS_PROXY tunnels the request", map[string]string{"HTTPS_PROXY": proxy.URL}, nil, true, http.StatusBadGateway},
		{"https_proxy tunnels the request", map[string]string{"https_proxy": proxy.URL}, nil, true, http.StatusBadGateway},
		{"a host NO_PROXY lists is contacted directly", map[string]string{"HTTPS_PROXY": proxy.URL, "NO_PROXY": "example.com"},
			nil, false, http.StatusOK},
		{"HTTP_PROXY carries no TLS request", map[string]string{"HTTP_PROXY": proxy.URL}, nil, false, http.StatusOK},
		{"a proxy only the process environment names is not used", nil, map[string]string{"HTTPS_PROXY": proxy.URL},
			false, http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for name, value := range c.process {
				t.Setenv(name, value)
			}
			var mu sync.Mutex
			var dialed []string
			w := newWorldWith(t, hubtest.Config{Env: c.env}, func(w *world, d *forge.Deps) {
				fakeAddr := strings.TrimPrefix(w.fake.URL, "https://")
				transport := w.fake.Transport().(*http.Transport).Clone()
				transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					mu.Lock()
					dialed = append(dialed, addr)
					mu.Unlock()
					if addr == forgeAddr {
						addr = fakeAddr
					}
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				}
				d.Client.Transport = transport
			})
			w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"),
				Settings: settings(forge.SettingAPIURL, "https://example.com"+forgetest.GitHubPrefix)})
			if !c.viaProxy {
				w.fake.Script(forgetest.Answer{})
			}
			before := proxy.Count()

			status, body, sent := w.get(t, "w", repositoryPath, w.Token)

			wantDial, wantSent := forgeAddr, 1
			if c.viaProxy {
				wantDial, wantSent = proxyAddr, 0
			}
			if status != c.wantStatus || sent != wantSent {
				t.Errorf("%d %s after %d forge requests, want %d after %d", status, body, sent, c.wantStatus, wantSent)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(dialed, []string{wantDial}) {
				t.Errorf("dialled %q, want %q", dialed, wantDial)
			}
			received := proxy.Requests()[before:]
			switch {
			case !c.viaProxy && len(received) != 0:
				t.Errorf("the proxy received %+v, want nothing", received)
			case c.viaProxy && (len(received) != 1 || received[0].Method != http.MethodConnect || received[0].Host != forgeAddr):
				t.Errorf("the proxy received %+v, want one CONNECT for %s", received, forgeAddr)
			}
		})
	}
}

func TestForgeRoute_FollowsSameOriginRedirectsUpToTen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	other := forgetest.New(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	w.putSecret(t, "w", "GIT_PAT", "t1")
	redirects := func(n int, then ...forgetest.Answer) []forgetest.Answer {
		answers := make([]forgetest.Answer, n)
		for i := range answers {
			answers[i] = forgetest.Answer{Redirect: "/next"}
		}
		return append(answers, then...)
	}
	cases := []struct {
		name      string
		answers   []forgetest.Answer
		status    int
		errorType string // "" for a success
		sent      int
	}{
		{"one redirect", redirects(1, forgetest.Answer{}), http.StatusOK, "", 2},
		{"ten redirects", redirects(10, forgetest.Answer{}), http.StatusOK, "", 11},
		{"an eleventh redirect", redirects(11), http.StatusBadGateway, forge.ErrorTypeError, 11},
		{"a redirect to another server", []forgetest.Answer{{Redirect: other.URL + "/x"}}, http.StatusBadGateway, forge.ErrorTypeError, 1},
	}
	for _, c := range cases {
		before := w.fake.Count()
		w.fake.Script(c.answers...)

		status, body, sent := w.get(t, "w", repositoryPath, w.Token)

		if status != c.status || sent != c.sent {
			t.Errorf("%s: %d %s after %d forge requests, want %d after %d", c.name, status, body, sent, c.status, c.sent)
		}
		if c.errorType != "" && errorOf(t, body).Type != c.errorType {
			t.Errorf("%s: error %s, want %s", c.name, errorOf(t, body).Type, c.errorType)
		}
		for i, r := range w.fake.Requests()[before:] {
			if r.Header.Get("Authorization") != "Bearer t1" {
				t.Errorf("%s: request %d carried Authorization %q", c.name, i, r.Header.Get("Authorization"))
			}
		}
	}
	if n := other.Count(); n != 0 {
		t.Errorf("the redirect's other server received %d requests", n)
	}
}

func TestForgeRoute_RetriesOnceAfterTheStatedWaitOfARateLimit(t *testing.T) {
	t.Parallel()
	clock := newFakeClock()
	w := newWorldWith(t, hubtest.Config{Now: clock.Now}, func(_ *world, d *forge.Deps) { d.Client.Wait = clock.Sleep })
	w.addWorkspace(t, workspace.Workspace{Slug: "gh", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "gl", GitURL: new("https://gitlab.example.com/group/sub/proj.git"), Settings: w.gitlab()})
	reset := func(after int64) string { return strconv.FormatInt(clock.Now().Unix()+after, 10) }
	second := forgetest.Answer{}
	cases := []struct {
		name      string
		slug      string
		answers   []forgetest.Answer
		status    int
		errorType string // "" for a success
		sent      int
		waits     []time.Duration
	}{
		{"429 with Retry-After", "gh", []forgetest.Answer{{Status: 429, Header: header("Retry-After", "2")}, second},
			http.StatusOK, "", 2, []time.Duration{3 * time.Second}},
		{"403 with no requests remaining and X-RateLimit-Reset", "gh", []forgetest.Answer{{Status: 403,
			Header: http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {reset(3)}}}, second},
			http.StatusOK, "", 2, []time.Duration{4 * time.Second}},
		{"429 with Retry-After 0", "gh", []forgetest.Answer{{Status: 429, Header: header("Retry-After", "0")}, second},
			http.StatusOK, "", 2, []time.Duration{time.Second}},
		{"429 with RateLimit-Reset from GitLab", "gl", []forgetest.Answer{{Status: 429, Header: header("RateLimit-Reset", reset(1))}, second},
			http.StatusOK, "", 2, []time.Duration{2 * time.Second}},
		// A 403 that states only a wait is GitHub's refusal, not its limit.
		{"403 with Retry-After", "gh", []forgetest.Answer{{Status: 403, Header: header("Retry-After", "4")}},
			http.StatusBadGateway, forge.ErrorTypeForbidden, 1, nil},
		// GitHub states its reset in X-RateLimit-Reset alone.
		{"429 with RateLimit-Reset from GitHub", "gh", []forgetest.Answer{{Status: 429, Header: header("RateLimit-Reset", reset(1))}},
			http.StatusTooManyRequests, forge.ErrorTypeRateLimited, 1, nil},
		// The stated wait and the second past it do not fit in the deadline.
		{"429 with a wait of the whole deadline", "gh", []forgetest.Answer{{Status: 429, Header: header("Retry-After", "30")}},
			http.StatusTooManyRequests, forge.ErrorTypeRateLimited, 1, nil},
	}
	for _, c := range cases {
		waited := len(clock.sleeps())
		w.fake.Script(c.answers...)

		status, body, sent := w.get(t, c.slug, repositoryPath, w.Token)

		if status != c.status || sent != c.sent {
			t.Errorf("%s: %d %s after %d forge requests, want %d after %d", c.name, status, body, sent, c.status, c.sent)
		}
		if c.errorType != "" && errorOf(t, body).Type != c.errorType {
			t.Errorf("%s: error %s, want %s", c.name, errorOf(t, body).Type, c.errorType)
		}
		if got := clock.sleeps()[waited:]; !slices.Equal(got, c.waits) {
			t.Errorf("%s: waited %v, want %v", c.name, got, c.waits)
		}
	}
}

func TestClient_SendsARequestItsCallerHasLeft(t *testing.T) {
	t.Parallel()
	fake := forgetest.New(t)
	fake.Script(forgetest.Answer{Delay: 20 * time.Millisecond})
	client := forge.NewClient(forge.ClientOptions{Transport: fake.Transport()})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	resp, err := client.Do(ctx, get(fake.URL+"/x"))

	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Do = %v, %v, want the forge's 200", resp, err)
	}
}

// The forge tokens and API URLs other tools read from a process's
// environment, which the hub reads in neither its own nor the process's.
var forgeEnvironment = map[string]string{
	"GIT_PAT": "envtoken", "UPSTREAM_GIT_PAT": "envtoken",
	"GITHUB_TOKEN": "envtoken", "GH_TOKEN": "envtoken", "GITLAB_TOKEN": "envtoken",
	"GITHUB_API_URL": "https://elsewhere.invalid", "GITLAB_API_URL": "https://elsewhere.invalid",
}

// The variables are set in the process environment, so this test does not
// run in parallel.
func TestForgeRoute_ReadsAnonymouslyWithoutSecretsWhateverTheEnvironmentHolds(t *testing.T) {
	for name, value := range forgeEnvironment {
		t.Setenv(name, value)
	}
	w := newWorldWith(t, hubtest.Config{Env: forgeEnvironment}, nil)
	for slug, apiURL := range map[string]string{"gh": w.fake.GitHubURL(), "gl": w.fake.GitLabURL()} {
		w.addWorkspace(t, workspace.Workspace{Slug: slug, GitURL: new("https://github.com/acme/widgets.git"),
			Settings: settings(forge.SettingAPIURL, apiURL)})
		w.fake.Script(forgetest.Answer{Body: `{"number":1}`}, forgetest.Answer{Body: "[]"})
		if status, body, sent := w.get(t, slug, issuePath, w.Token); status != http.StatusOK || sent != 2 {
			t.Errorf("%s: %d %s after %d forge requests, want 200 after 2, the issue and its comments", slug, status, body, sent)
		}
	}
	fakeHost := strings.TrimPrefix(w.fake.URL, "https://")
	for _, r := range w.fake.Requests() {
		if r.Host != fakeHost {
			t.Errorf("%s %s went to %s, want the fake's %s", r.Method, r.Path, r.Host, fakeHost)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Private-Token") != "" {
			t.Errorf("%s %s carried credentials: %v", r.Method, r.Path, r.Header)
		}
		for name, values := range r.Header {
			if strings.Contains(strings.Join(values, " "), "envtoken") {
				t.Errorf("%s %s carried the environment's token in %s", r.Method, r.Path, name)
			}
		}
		if strings.Contains(r.RawPath+"?"+r.RawQuery, "envtoken") {
			t.Errorf("%s %s?%s carried the environment's token", r.Method, r.RawPath, r.RawQuery)
		}
	}
}

func TestForgeRoute_AbandonsAForgeThatDoesNotAnswerInTime(t *testing.T) {
	t.Parallel()
	w := newWorldWith(t, hubtest.Config{}, func(_ *world, d *forge.Deps) { d.Client.Deadline = 50 * time.Millisecond })
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	for _, path := range []string{repositoryPath, issuePath} {
		w.fake.Script(forgetest.Answer{Hold: true})
		start := time.Now()

		status, body, _ := w.get(t, "w", path, w.Token)

		if status != http.StatusGatewayTimeout || errorOf(t, body).Type != forge.ErrorTypeTimeout {
			t.Errorf("%s from a forge that holds its answer: %d %s, want 504 %s", path, status, body, forge.ErrorTypeTimeout)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("%s took %v", path, elapsed)
		}
	}
}

func TestForgeRoute_ReadsAnAnswerUpToTheBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 1024
	w := newWorldWith(t, hubtest.Config{}, func(_ *world, d *forge.Deps) { d.Client.MaxBody = limit })
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	padded := func(object string, size int) string { return object + strings.Repeat(" ", size-len(object)) }
	issue := `{"number":1,"title":"t","state":"open","user":{"login":"kim"}}`
	cases := []struct {
		name, path string
		answers    []forgetest.Answer
		status     int
	}{
		{"an issue of exactly the limit", issuePath,
			[]forgetest.Answer{{Body: padded(issue, limit)}, {Body: "[]"}}, http.StatusOK},
		{"an issue one byte past the limit", issuePath,
			[]forgetest.Answer{{Body: padded(issue, limit+1)}}, http.StatusBadGateway},
		{"a repository of exactly the limit", repositoryPath,
			[]forgetest.Answer{{Body: padded(`{"full_name":"acme/widgets"}`, limit)}}, http.StatusOK},
		{"a repository one byte past the limit", repositoryPath,
			[]forgetest.Answer{{Body: padded(`{"full_name":"acme/widgets"}`, limit+1)}}, http.StatusBadGateway},
	}
	for _, c := range cases {
		w.fake.Script(c.answers...)

		status, body, sent := w.get(t, "w", c.path, w.Token)

		if status != c.status || sent != len(c.answers) {
			t.Errorf("%s: %d %.200s after %d forge requests, want %d after %d", c.name, status, body, sent, c.status, len(c.answers))
		}
		if c.status != http.StatusOK && errorOf(t, body).Type != forge.ErrorTypeError {
			t.Errorf("%s: error %s, want %s", c.name, errorOf(t, body).Type, forge.ErrorTypeError)
		}
	}
}

func TestForgeRoute_FailsARateLimitItCannotWaitFor(t *testing.T) {
	t.Parallel()
	clock := newFakeClock()
	var used atomic.Int64 // the clock's advance while a request is sent
	rateWorld := func(deadline time.Duration) *world {
		w := newWorldWith(t, hubtest.Config{}, func(w *world, d *forge.Deps) {
			d.Client.Now, d.Client.Wait, d.Client.Deadline = clock.Now, clock.Sleep, deadline
			d.Client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				clock.advance(time.Duration(used.Load()))
				return w.fake.Transport().RoundTrip(r)
			})
		})
		w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
		return w
	}
	// The production deadline, and one a forge's slow answer uses half of.
	full, short := rateWorld(0), rateWorld(3*time.Second)
	limited := func(h http.Header) forgetest.Answer { return forgetest.Answer{Status: 429, Header: h} }
	reset := func(after int64) string { return strconv.FormatInt(clock.Now().Unix()+after, 10) }
	cases := []struct {
		name           string
		w              *world
		answers        func() []forgetest.Answer
		used           time.Duration
		wantRequests   int
		wantRetryAfter string
	}{
		{"a wait past the deadline", full, func() []forgetest.Answer { return []forgetest.Answer{limited(header("Retry-After", "31"))} },
			0, 1, "31"},
		{"a wait of an hour", full, func() []forgetest.Answer { return []forgetest.Answer{limited(header("Retry-After", "3600"))} },
			0, 1, "3600"},
		{"no stated wait", full, func() []forgetest.Answer { return []forgetest.Answer{limited(nil)} }, 0, 1, ""},
		{"403 with no requests remaining and no reset", full, func() []forgetest.Answer {
			return []forgetest.Answer{{Status: 403, Header: header("X-RateLimit-Remaining", "0")}}
		}, 0, 1, ""},
		{"a retry limited too", full, func() []forgetest.Answer {
			return []forgetest.Answer{limited(header("Retry-After", "1")), limited(header("Retry-After", "5"))}
		}, 0, 2, "5"},
		{"a retry limited again with the same wait", full, func() []forgetest.Answer {
			return []forgetest.Answer{limited(header("Retry-After", "1")), limited(header("Retry-After", "1"))}
		}, 0, 2, "1"},
		// The forge takes half of the 3 s deadline to answer; the wait of 1 s
		// and the second past it do not fit in the rest.
		{"a wait past what the request left of its deadline", short, func() []forgetest.Answer {
			a := limited(header("Retry-After", "1"))
			a.Delay = 1500 * time.Millisecond
			return []forgetest.Answer{a}
		}, 0, 1, "1"},
		{"a reset's wait rounded up to whole seconds", full, func() []forgetest.Answer {
			return []forgetest.Answer{limited(header("X-RateLimit-Reset", reset(45)))}
		}, 500 * time.Millisecond, 1, "45"},
	}
	for _, c := range cases {
		used.Store(int64(c.used))
		c.w.fake.Script(c.answers()...)
		before := c.w.fake.Count()

		status, h, body := c.w.Exchange(t, http.MethodGet, "/api/v1/workspaces/w"+repositoryPath, c.w.Token, nil, nil)

		if status != http.StatusTooManyRequests || errorOf(t, body).Type != forge.ErrorTypeRateLimited {
			t.Errorf("%s: %d %s, want 429 %s", c.name, status, body, forge.ErrorTypeRateLimited)
		}
		if n := c.w.fake.Count() - before; n != c.wantRequests {
			t.Errorf("%s: the forge received %d requests, want %d", c.name, n, c.wantRequests)
		}
		if got, ok := h["Retry-After"]; strings.Join(got, ",") != c.wantRetryAfter || ok != (c.wantRetryAfter != "") {
			t.Errorf("%s: Retry-After %q, want %q", c.name, got, c.wantRetryAfter)
		}
	}
}
