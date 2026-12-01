package forge_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/forge"
	"github.com/agent-fox-dev/parley/internal/forge/forgetest"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// readRoute is a forge read route as the route tests call it: its path
// below /api/v1/workspaces/<slug>, and the answers the fake forge gives the
// requests one call of it sends.
type readRoute struct {
	path  string
	forge []forgetest.Answer
}

// readRoutes are the forge read routes every caller with read access is
// served on.
var readRoutes = []readRoute{
	{"/forge", nil},
	{"/forge/repository", []forgetest.Answer{{}}},
	{"/issues", []forgetest.Answer{{Body: "[]"}}},
	{"/issues/1", []forgetest.Answer{{}, {Body: "[]"}}},
	{"/issues/1/comments", []forgetest.Answer{{Body: "[]"}}},
	{"/pulls/1", []forgetest.Answer{{}}},
	{"/pulls/1/state", []forgetest.Answer{{}}},
	{"/pulls/1/files", []forgetest.Answer{{Body: "[]"}}},
	{"/pulls/1/checks", []forgetest.Answer{{Body: `{"head":{"sha":"` + headSHA + `"}}`}, {Body: `{"check_runs":[]}`}}},
	{"/pulls/1/reviews", []forgetest.Answer{{Body: "[]"}}},
	{"/forge-probe", []forgetest.Answer{{}}},
	{"/forge-probe/1", []forgetest.Answer{{}}},
}

// numberRoutes are the forge routes that take :number, with %s where it
// goes.
var numberRoutes = []string{
	"/issues/%s",
	"/issues/%s/comments",
	"/pulls/%s",
	"/pulls/%s/state",
	"/pulls/%s/files",
	"/pulls/%s/checks",
	"/pulls/%s/reviews",
	"/forge-probe/%s",
}

// numberMessage is the refusal of a :number that is not a positive decimal
// integer.
const numberMessage = "number must be a positive decimal integer"

// The forge settings that point a workspace at the fake's GitHub.
func (w *world) github(pairs ...string) map[string]json.RawMessage {
	return settings(append([]string{forge.SettingAPIURL, w.fake.GitHubURL()}, pairs...)...)
}

func TestForgeRoute_ServesEveryCallerWithReadAccess(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	callers := []struct {
		name, credential string
	}{
		{"the admin token", w.Token},
		{"the owner's API key", w.ownerKey},
		{"the owner's PAT with forge:read", w.pat(t, w.owner, "", forge.ScopeRead)},
		{"the owner's PAT with only forge:write", w.pat(t, w.owner, "", forge.ScopeWrite)},
		{"an org member's PAT with forge:read", w.pat(t, w.member, "", forge.ScopeRead)},
	}
	for _, c := range callers {
		for _, route := range readRoutes {
			w.fake.Script(route.forge...)
			if status, body, _ := w.get(t, "w", route.path, c.credential); status != http.StatusOK {
				t.Errorf("%s on %s = %d %s, want 200", c.name, route.path, status, body)
			}
		}
	}
}

func TestForgeRoute_RefusesWithoutScopeOrAccessAsForAnUnknownSlug(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	cases := []struct {
		name, credential string
		status           int
		errorType        string
	}{
		{"a PAT without a forge scope", w.pat(t, w.owner, "", "workspaces:read"), http.StatusForbidden, "insufficient_scope"},
		{"a caller without access", w.outKey, http.StatusNotFound, "not_found"},
	}
	for _, c := range cases {
		for _, route := range readRoutes {
			status, body, sent := w.get(t, "w", route.path, c.credential)
			unknownStatus, unknownBody, unknownSent := w.get(t, "no-such-slug", route.path, c.credential)
			if status != c.status || errorOf(t, body).Type != c.errorType {
				t.Errorf("%s on %s = %d %s, want %d %s", c.name, route.path, status, body, c.status, c.errorType)
			}
			if unknownStatus != status || string(unknownBody) != string(body) {
				t.Errorf("%s on %s of an unknown slug = %d %s, want the answer for w, %d %s",
					c.name, route.path, unknownStatus, unknownBody, status, body)
			}
			if sent+unknownSent != 0 {
				t.Errorf("%s on %s: the forge received %d requests, want none", c.name, route.path, sent+unknownSent)
			}
		}
	}
}

// badAPIURLs are stored forge API URL settings that the check at use
// refuses.
var badAPIURLs = []string{
	"http://ghe.example.com", "ghe.example.com/api", "https://", "https://u:p@ghe.example.com",
	"https://ghe.example.com/api?x=1", "https://ghe.example.com/api#f",
}

func TestForgeRoute_AnswersTheFirstFailingCheckWithoutCallingTheForge(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	gh := new("https://github.com/acme/widgets.git")
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: gh, Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "carry-no-upstream", Mode: workspace.ModeCarryPatch, GitURL: gh, Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "one-segment", GitURL: new("https://github.com/widgets")})
	w.addWorkspace(t, workspace.Workspace{Slug: "unknown", GitURL: new("https://code.example.com/acme/widgets")})
	w.addWorkspace(t, workspace.Workspace{Slug: "upstream-unknown", Mode: workspace.ModeCarryPatch, GitURL: gh,
		UpstreamURL: new("https://code.example.com/up/proj"), Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "invalid", GitURL: gh, Settings: settings(forge.SettingAPIURL, "http://ghe.example.com")})
	w.addWorkspace(t, workspace.Workspace{Slug: "invalid-no-repo", GitURL: new("https://github.com/widgets"),
		Settings: settings(forge.SettingAPIURL, "http://ghe.example.com")})
	w.addWorkspace(t, workspace.Workspace{Slug: brokenSlug, GitURL: gh, Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "retired", GitURL: gh, Settings: w.github(forge.SettingKind, "retired")})
	w.addWorkspace(t, workspace.Workspace{Slug: "kind-invalid-api", GitURL: gh,
		Settings: settings(forge.SettingKind, "github", forge.SettingAPIURL, "http://x")})
	w.addWorkspace(t, workspace.Workspace{Slug: "kind-one-segment", GitURL: new("https://github.com/widgets"),
		Settings: settings(forge.SettingKind, "github")})

	type refusal struct {
		name, slug, path string
		status           int
		errorType        string
		// message is the whole message wanted, when it is set; contains
		// what it must hold and lacks what it must not.
		message         string
		contains, lacks []string
	}
	cases := []refusal{
		{name: "an invalid target first", slug: "w", path: "/issues/abc?target=bad", status: 400, errorType: "invalid_request", lacks: []string{numberMessage}},
		{name: "a mode mismatch before the number", slug: "w", path: "/issues/abc?target=upstream", status: 400, errorType: "workspace_mode_mismatch"},
		{name: "the number before an unknown forge", slug: "unknown", path: "/issues/abc", status: 400, errorType: "invalid_request", message: numberMessage},
		{name: "a query parameter before an unknown forge", slug: "unknown", path: "/issues?state=bogus", status: 400, errorType: "invalid_request"},
		{name: "a query parameter before an invalid API URL", slug: "invalid", path: "/issues?limit=0", status: 400, errorType: "invalid_request"},
		{name: "an invalid API URL before the repository", slug: "invalid-no-repo", path: "/issues/1", status: 422, errorType: forge.ErrorTypeAPIURLInvalid},
		{name: "a remote naming no repository", slug: "one-segment", path: "/forge/repository", status: 422, errorType: forge.ErrorTypeUnknown},
		{name: "an unknown origin forge names its setting", slug: "unknown", path: "/forge/repository", status: 422, errorType: forge.ErrorTypeUnknown,
			contains: []string{"code.example.com", forge.SettingKind, forge.SettingAPIURL},
			lacks:    []string{forge.SettingUpstreamKind, forge.SettingUpstreamAPIURL}},
		{name: "an unknown upstream forge names its setting", slug: "upstream-unknown", path: "/forge/repository?target=upstream", status: 422,
			errorType: forge.ErrorTypeUnknown, contains: []string{"code.example.com", forge.SettingUpstreamKind, forge.SettingUpstreamAPIURL}},
		{name: "a kind setting naming no registered forge, whatever the API URL and the host", slug: "retired", path: "/issues", status: 422,
			errorType: forge.ErrorTypeUnknown, contains: []string{forge.SettingKind, `"retired"`, "no forge is registered"}},
		{name: "an invalid API URL before the kind setting", slug: "kind-invalid-api", path: "/issues", status: 422,
			errorType: forge.ErrorTypeAPIURLInvalid, contains: []string{forge.SettingAPIURL}},
		{name: "a remote naming no repository before the kind setting", slug: "kind-one-segment", path: "/issues", status: 422,
			errorType: forge.ErrorTypeUnknown, contains: []string{"names no forge repository"}},
		{name: "the forge's resolution before the route's check", slug: "one-segment", path: "/forge-probe?refuse", status: 422, errorType: forge.ErrorTypeUnknown},
		{name: "the route's check", slug: "w", path: "/forge-probe?refuse", status: 409, errorType: "probe_refused"},
		{name: "unreadable secrets", slug: brokenSlug, path: "/issues", status: 500, errorType: "internal"},
		{name: "upstream on a standard workspace", slug: "w", path: "/issues?target=upstream", status: 400, errorType: "workspace_mode_mismatch"},
		{name: "upstream on a carry-patch workspace without upstream_url", slug: "carry-no-upstream", path: "/issues?target=upstream",
			status: 400, errorType: "workspace_mode_mismatch"},
	}
	for _, query := range []string{"target=fork", "target=", "target=Origin", "target=origin&target=origin", "target=origin&target=upstream"} {
		cases = append(cases, refusal{name: "target " + query, slug: "w", path: "/issues?" + query, status: 400, errorType: "invalid_request"})
	}
	for _, route := range numberRoutes {
		for _, n := range []string{"0", "01", "+1", "-1", "1.0", "1e3", "abc", "%20", "2147483648", "99999999999999999999"} {
			cases = append(cases, refusal{name: "number " + n, slug: "w", path: fmt.Sprintf(route, n), status: 400,
				errorType: "invalid_request", message: numberMessage})
		}
	}
	for i, setting := range badAPIURLs {
		origin, carry := fmt.Sprintf("bad-api-%d", i), fmt.Sprintf("bad-upstream-api-%d", i)
		w.addWorkspace(t, workspace.Workspace{Slug: origin, GitURL: new("https://github.com/widgets"), Settings: settings(forge.SettingAPIURL, setting)})
		w.addWorkspace(t, workspace.Workspace{Slug: carry, Mode: workspace.ModeCarryPatch, GitURL: gh,
			UpstreamURL: new("https://github.com/up/proj.git"), Settings: w.github(forge.SettingUpstreamAPIURL, setting)})
		cases = append(cases,
			refusal{name: "API URL " + setting, slug: origin, path: "/forge/repository", status: 422, errorType: forge.ErrorTypeAPIURLInvalid},
			refusal{name: "upstream API URL " + setting, slug: carry, path: "/forge/repository?target=upstream", status: 422, errorType: forge.ErrorTypeAPIURLInvalid})
	}
	for _, c := range cases {
		status, body, sent := w.get(t, c.slug, c.path, w.ownerKey)
		e := errorOf(t, body)
		switch {
		case status != c.status || e.Type != c.errorType:
			t.Errorf("%s: %s%s = %d %s, want %d %s", c.name, c.slug, c.path, status, body, c.status, c.errorType)
		case c.message != "" && e.Message != c.message,
			slices.ContainsFunc(c.contains, func(want string) bool { return !strings.Contains(e.Message, want) }),
			slices.ContainsFunc(c.lacks, func(unwanted string) bool { return strings.Contains(e.Message, unwanted) }):
			t.Errorf("%s: %s%s message %q, want %q, holding %q and none of %q", c.name, c.slug, c.path, e.Message, c.message, c.contains, c.lacks)
		}
		if sent != 0 {
			t.Errorf("%s: %s%s: the forge received %d requests, want none", c.name, c.slug, c.path, sent)
		}
	}
}

func TestForgeRoute_ServesEveryTargetAndWorkspaceStateItAccepts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	gh := new("https://github.com/acme/widgets.git")
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: gh, Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "carry", Mode: workspace.ModeCarryPatch, GitURL: gh,
		UpstreamURL: new("https://github.com/up/proj.git"), Settings: w.github(forge.SettingUpstreamAPIURL, w.fake.GitHubURL())})
	w.addWorkspace(t, workspace.Workspace{Slug: "bad-upstream", Mode: workspace.ModeCarryPatch, GitURL: gh,
		UpstreamURL: new("https://github.com/up/proj.git"), Settings: w.github(forge.SettingUpstreamAPIURL, badAPIURLs[0])})
	states := []struct {
		slug   string
		status workspace.Status
		marker workspace.Marker
	}{
		{"pending", workspace.StatusPending, workspace.MarkerNone},
		{"failed", workspace.StatusFailed, workspace.MarkerNone},
		{"archived", workspace.StatusArchived, workspace.MarkerNone},
		{"busy", workspace.StatusReady, workspace.MarkerReclone},
	}
	for _, s := range states {
		w.addWorkspace(t, workspace.Workspace{Slug: s.slug, Status: s.status, Marker: s.marker, GitURL: gh, Settings: w.github()})
	}
	// answers are what the forge answers the requests of one read, the
	// first of which is for forgePath; want, when it is set, is the body
	// the read must answer.
	type read struct {
		name, slug, path, forgePath string
		answers                     []forgetest.Answer
		want                        []byte
	}
	list, object := []forgetest.Answer{{Body: "[]"}}, []forgetest.Answer{{}}
	thread := []forgetest.Answer{{Body: `{"number":1}`}, {Body: "[]"}}
	// A workspace in any state answers what the ready one does.
	w.fake.Script(thread...)
	status, ready, _ := w.get(t, "w", "/issues/1", w.ownerKey)
	var got struct {
		Issue *struct {
			Number int `json:"number"`
		} `json:"issue"`
	}
	if status != http.StatusOK || json.Unmarshal(ready, &got) != nil || got.Issue == nil || got.Issue.Number != 1 {
		t.Fatalf("w/issues/1 = %d %s, want 200 with the forge's issue 1", status, ready)
	}
	cases := []read{
		{"no target", "w", "/issues", "/github/repos/acme/widgets/issues", list, nil},
		{"target origin", "w", "/issues?target=origin", "/github/repos/acme/widgets/issues", list, nil},
		{"target upstream of a carry-patch workspace", "carry", "/issues?target=upstream", "/github/repos/up/proj/issues", list, nil},
		{"origin beside an invalid upstream API URL", "bad-upstream", "/forge/repository", "/github/repos/acme/widgets", object, nil},
	}
	for _, s := range states {
		cases = append(cases, read{s.slug, s.slug, "/issues/1", "/github/repos/acme/widgets/issues/1", thread, ready})
	}
	for _, c := range cases {
		w.fake.Script(c.answers...)
		status, body, sent := w.get(t, c.slug, c.path, w.ownerKey)
		if status != http.StatusOK || c.want != nil && !bytes.Equal(body, c.want) {
			t.Errorf("%s: %s%s = %d %s, want 200 with %s", c.name, c.slug, c.path, status, body, c.want)
			continue
		}
		requests := w.fake.Requests()
		if first := requests[len(requests)-max(sent, 1)].Path; sent != len(c.answers) || first != c.forgePath {
			t.Errorf("%s: the forge received %d requests, the first for %s, want %d, the first for %s",
				c.name, sent, first, len(c.answers), c.forgePath)
		}
	}
}

func TestForgeRoute_ActsOnAForksParent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "p", Mode: workspace.ModeCarryPatch, GitURL: new("https://github.com/acme/widgets.git"),
		UpstreamURL: new("https://github.com/up/proj.git"), Settings: w.github(forge.SettingUpstreamAPIURL, w.fake.GitHubURL())})
	w.putSecret(t, "p", workspace.SecretGitPAT, "parent-token")
	w.addWorkspace(t, workspace.Workspace{Slug: "f", ParentSlug: new("p")})
	w.addWorkspace(t, workspace.Workspace{Slug: deniedParent, GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "fd", ParentSlug: new(deniedParent)})
	// A parent on a host that names no forge, whose kind setting names a
	// registered forge other than GitHub and GitLab, at that forge's default
	// API URL for the host.
	w.addWorkspace(t, workspace.Workspace{Slug: "tp", GitURL: new("https://tf.example.com/acme/widgets.git"),
		Settings: settings(forge.SettingKind, forgetest.TestForge)})
	w.putSecret(t, "tp", workspace.SecretGitPAT, "tp-token")
	w.addWorkspace(t, workspace.Workspace{Slug: "tf-f", ParentSlug: new("tp")})

	t.Run("reads the parent's repository with the parent's credential", func(t *testing.T) {
		for target, path := range map[string]string{"": "/github/repos/acme/widgets/issues/1", "?target=upstream": "/github/repos/up/proj/issues/1"} {
			w.fake.Script(forgetest.Answer{}, forgetest.Answer{Body: "[]"})
			status, body, sent := w.get(t, "f", "/issues/1"+target, w.ownerKey)
			if status != http.StatusOK || sent != 2 {
				t.Fatalf("GET f/issues/1%s = %d %s after %d forge requests, want 200 after 2", target, status, body, sent)
			}
			requests := w.fake.Requests()
			for i, r := range requests[len(requests)-2:] {
				if want := []string{path, path + "/comments"}[i]; r.Path != want || r.Header.Get("Authorization") != "Bearer parent-token" {
					t.Errorf("target %q: the forge got %s with Authorization %q, want %s with the parent's token",
						target, r.Path, r.Header.Get("Authorization"), want)
				}
			}
		}
	})

	t.Run("reads through the forge the parent's kind setting names", func(t *testing.T) {
		w.fake.Script(forgetest.Answer{Body: "[]"})
		status, body, sent := w.get(t, "tf-f", "/issues", w.ownerKey)
		if status != http.StatusOK || sent != 1 {
			t.Fatalf("GET tf-f/issues = %d %s after %d forge requests, want 200 after 1", status, body, sent)
		}
		if last := w.fake.Last(t); last.Host != "tf.example.com" || last.Path != forgetest.TestForgePrefix+"/repos/acme/widgets/issues" ||
			last.Header.Get("Authorization") != "Bearer tp-token" {
			t.Errorf("the forge got %s%s with Authorization %q, want tf.example.com%s/repos/acme/widgets/issues with the parent's token",
				last.Host, last.Path, last.Header.Get("Authorization"), forgetest.TestForgePrefix)
		}
	})

	t.Run("decides on the parent by the user behind a token bound to the fork", func(t *testing.T) {
		bound := w.pat(t, w.owner, "f", forge.ScopeRead)
		w.fake.Script(forgetest.Answer{})
		if status, body, _ := w.get(t, "f", "/pulls/1/state", bound); status != http.StatusOK {
			t.Fatalf("GET f/pulls/1/state with a token bound to f = %d %s, want 200", status, body)
		}
		qs := w.decider.questions()
		if len(qs) == 0 {
			t.Fatal("the access decider was asked nothing")
		}
		if q := qs[len(qs)-1]; q.slug != "p" || q.need != access.NeedRead || q.caller.UserID != w.owner || q.caller.Admin {
			t.Errorf("the access decider was asked %+v, want the owner's read on p", q)
		}
	})

	t.Run("refuses a caller without access to the parent before the target", func(t *testing.T) {
		status, body, sent := w.get(t, "fd", "/issues?target=bad", w.ownerKey)
		if status != http.StatusForbidden || errorOf(t, body).Type != "forbidden" || sent != 0 {
			t.Errorf("GET fd/issues?target=bad = %d %s with %d forge requests, want 403 forbidden and none", status, body, sent)
		}
	})
}

func TestForgeRoute_ServesASelfHostedForgeOnceItsKindIsSet(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://code.example.com/acme/widgets.git")})
	status, body, sent := w.get(t, "w", "/issues", w.ownerKey)
	if e := errorOf(t, body); status != http.StatusUnprocessableEntity || e.Type != forge.ErrorTypeUnknown || sent != 0 {
		t.Fatalf("GET w/issues before forge_kind = %d %s with %d forge requests, want 422 %s and none", status, body, sent, forge.ErrorTypeUnknown)
	}
	if status, body := w.Call(t, http.MethodPatch, "/api/v1/workspaces/w", w.ownerKey,
		map[string]any{"settings": map[string]any{forge.SettingKind: "gitlab"}}); status != http.StatusOK {
		t.Fatalf("PATCH w settings forge_kind gitlab = %d %s, want 200", status, body)
	}
	w.fake.SetList("/api/v4/projects/acme%2Fwidgets/issues", gitlabIssue(3, "on the self-hosted forge", nil))
	l, sent := w.list(t, "w", "/issues")
	if len(l.Items) != 1 || l.Items[0]["title"] != "on the self-hosted forge" || sent != 1 {
		t.Fatalf("GET w/issues after forge_kind = %v with %d forge requests, want the forge's one issue in one request", l.Items, sent)
	}
	if last := w.fake.Last(t); last.Host != "code.example.com" || !strings.HasPrefix(last.Path, "/api/v4/") {
		t.Errorf("the forge was asked at %s%s, want code.example.com below /api/v4/", last.Host, last.Path)
	}
}

// quietForge is a forge that speaks TestForge's API but neither comments
// nor lists comments, registered once in the process by
// registerQuietForge.
const quietForge = "quietfrg"

var registerQuietForge = sync.OnceFunc(func() {
	forgetest.Register(quietForge, issuex.OperationAddComment, issuex.OperationListComments)
})

func TestForgeRoute_RefusesAnOperationTheForgeDoesNotSupport(t *testing.T) {
	t.Parallel()
	registerQuietForge()
	w := newWorld(t)
	tf := new("https://code.example.com/acme/widgets.git")
	w.addWorkspace(t, workspace.Workspace{Slug: "tf", GitURL: tf,
		Settings: settings(forge.SettingKind, forgetest.TestForge, forge.SettingAPIURL, w.fake.TestForgeURL())})
	w.addWorkspace(t, workspace.Workspace{Slug: "q", GitURL: tf,
		Settings: settings(forge.SettingKind, quietForge, forge.SettingAPIURL, w.fake.TestForgeURL())})
	for _, slug := range []string{"tf", "q"} {
		w.putSecret(t, slug, workspace.SecretGitPAT, slug+"-token")
	}
	w.fake.AddIssue(tfRepo, forgetest.Issue{Number: 1, Title: "t", State: "open"})
	w.fake.SetList(tfRepo + "/issues")

	cases := []struct {
		name, slug, method, path string
		body                     any
		// forge and operation are what the refusal names; "" for a
		// request the forge supports, answered 200.
		forge, operation string
	}{
		{"the reviews of a pull request", "tf", http.MethodGet, "/pulls/1/reviews", nil, forgetest.TestForge, "listing reviews"},
		{"opening a pull request", "tf", http.MethodPost, "/pulls", map[string]any{"title": "t", "head": "feature", "base": "main"},
			forgetest.TestForge, "opening a pull request"},
		{"listing issues, which the forge supports", "tf", http.MethodGet, "/issues", nil, "", ""},
		{"a close with a comment, before the comment is posted", "q", http.MethodPost, "/issues/1/close", map[string]any{"comment": "done"},
			quietForge, "commenting"},
		{"an issue thread, before the issue is read", "q", http.MethodGet, "/issues/1", nil, quietForge, "listing comments"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := w.rec.count()
			status, body, sent := w.send(t, c.method, c.slug, c.path, w.ownerKey, c.body)
			if c.operation == "" {
				if status != http.StatusOK {
					t.Errorf("%s %s%s = %d %s, want 200", c.method, c.slug, c.path, status, body)
				}
				return
			}
			e := errorOf(t, body)
			if status != http.StatusUnprocessableEntity || e.Type != "forge_unsupported" || sent != 0 ||
				!strings.Contains(e.Message, c.forge) || !strings.Contains(e.Message, c.operation) {
				t.Errorf("%s %s%s = %d %s after %d forge requests, want 422 forge_unsupported naming %s and %q after none",
					c.method, c.slug, c.path, status, body, sent, c.forge, c.operation)
			}
			if got := w.rec.count(); got != n {
				t.Errorf("%s %s%s recorded %d events, want none", c.method, c.slug, c.path, got-n)
			}
		})
	}
	if issue, ok := w.fake.Issue(tfRepo, 1); !ok || issue.State != "open" || len(issue.Comments) != 0 {
		t.Errorf("the forge's issue 1 is %+v, want it open without a comment", issue)
	}
}

func TestParseNumber_AcceptsOnlyAPositiveDecimalInt32(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]int64{"1": 1, "42": 42, "2147483647": 2147483647} {
		if n, err := forge.ParseNumber(s); n != want || err != nil {
			t.Errorf("ParseNumber(%q) = %d, %v, want %d", s, n, err, want)
		}
	}
	for _, s := range []string{"", "0", "01", "+1", "-1", "1.0", "1e3", "abc", " ", "2147483648", "99999999999999999999", "١"} {
		if n, err := forge.ParseNumber(s); err == nil || err.Error() != numberMessage {
			t.Errorf("ParseNumber(%q) = %d, %v, want the error %q", s, n, err, numberMessage)
		}
	}
}

func TestForgeRoute_ServesARegisteredForgeByItsOwnRulesEndToEnd(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "w", GitURL: new("https://code.example.com/acme/widgets.git"),
		Settings: settings(forge.SettingKind, forgetest.TestForge, forge.SettingAPIURL, w.fake.TestForgeURL())})
	w.putSecret(t, "w", workspace.SecretGitPAT, "w-token")
	w.fake.AddIssue(tfRepo, forgetest.Issue{Number: 1, Title: "t", State: "open"})
	w.fake.SetList(tfRepo + "/issues")

	if status, body, _ := w.get(t, "w", "/issues", w.ownerKey); status != http.StatusOK {
		t.Fatalf("GET w/issues = %d %s, want 200", status, body)
	}
	status, body, _ := w.get(t, "w", "/pulls/1/reviews", w.ownerKey)
	if e := errorOf(t, body); status != http.StatusUnprocessableEntity || e.Type != forge.ErrorTypeUnsupported ||
		!strings.Contains(e.Message, forgetest.TestForge) {
		t.Errorf("GET w/pulls/1/reviews = %d %s, want 422 %s naming %s", status, body, forge.ErrorTypeUnsupported, forgetest.TestForge)
	}
	status, body, _ = w.send(t, http.MethodPost, "w", "/issues", w.ownerKey,
		map[string]any{"title": "t", "body": strings.Repeat("x", 1001)})
	if e := errorOf(t, body); status != http.StatusRequestEntityTooLarge || !strings.Contains(e.Message, "1000") {
		t.Errorf("POST w/issues with a body of 1,001 characters = %d %s, want 413 naming the limit 1000", status, body)
	}
	if reqs := w.fake.Requests(); len(reqs) != 1 || reqs[0].Method != http.MethodGet || !strings.HasSuffix(reqs[0].Path, "/issues") {
		t.Errorf("the forge received %+v, want the issue list's request alone", reqs)
	}
	if n := w.forgeEvents(t); n != 0 {
		t.Errorf("the event log holds %d forge events, want none", n)
	}
}
