package forge_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/forge"
	"github.com/agent-fox-dev/parley/internal/forge/forgetest"
	"github.com/agent-fox-dev/parley/internal/secret"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

func TestParseRemote_DerivesHostOwnerAndName(t *testing.T) {
	t.Parallel()
	widgets := forge.Repository{Host: "github.com", Owner: "acme", Name: "widgets"}
	nested := forge.Repository{Host: "gitlab.com", Owner: "group/subgroup", Name: "proj"}
	cases := []struct {
		url  string
		want forge.Repository // the zero value for a URL naming no repository
	}{
		{"https://github.com/acme/widgets.git", widgets},
		{"http://GitHub.com/acme/widgets", widgets},
		{"https://www.github.com:8443/acme/widgets.git", widgets},
		{"https://user:pw@gitlab.example.com/group/subgroup/proj.git",
			forge.Repository{Host: "gitlab.example.com", Owner: "group/subgroup", Name: "proj"}},
		{"ssh://git@github.com:22/acme/widgets.git", widgets},
		{"git://github.com/acme/widgets", widgets},
		{"git@github.com:acme/widgets.git", widgets},
		{"git@gitlab.com:group/subgroup/proj", nested},
		{"https://github.com/acme/widgets.git.git", forge.Repository{Host: "github.com", Owner: "acme", Name: "widgets.git"}},
		{"https://github.com//acme//widgets/", widgets},
		{"", forge.Repository{}},
		{"https://github.com/widgets", forge.Repository{}},
		{"https://github.com//widgets/", forge.Repository{}},
		{"git@github.com:widgets.git", forge.Repository{}},
		{"https://github.com/acme/.git", forge.Repository{}},
		{"ftp://github.com/acme/widgets", forge.Repository{}},
		{"/srv/git/acme/widgets.git", forge.Repository{}},
		{"https:///acme/widgets", forge.Repository{}},
		{"github.com/acme/widgets", forge.Repository{}},
	}
	for _, c := range cases {
		got, ok := forge.ParseRemote(c.url)
		if got != c.want || ok != (c.want != forge.Repository{}) {
			t.Errorf("ParseRemote(%q) = %+v, %v, want %+v", c.url, got, ok, c.want)
		}
	}
}

func TestKind_PrefersASettingThatNamesOneForgeThenTheHost(t *testing.T) {
	t.Parallel()
	cases := []struct {
		setting, host string
		want          forge.ForgeKind
	}{
		{"", "github.com", forge.KindGitHub},
		{"", "gitlab.example.com", forge.KindGitLab},
		{"https://code.example.com/gitlab", "github.com", forge.KindGitLab},
		{"https://GitHub.example.com", "code.example.com", forge.KindGitHub},
		{"https://api.example.com", "gitlab.com", forge.KindGitLab},
		{"https://gitlab.example.com/github-mirror", "github.com", forge.KindGitHub},
		{"", "code.example.com", forge.KindUnknown},
		{"https://api.example.com", "github-gitlab.example.com", forge.KindUnknown},
		{"https://gitlab.example.com/api/v4", "github.internal", forge.KindGitLab},
		{"https://git.example.com", "GitHub.example.com", forge.KindGitHub},
	}
	for _, c := range cases {
		if got := forge.Kind(c.setting, c.host); got != c.want {
			t.Errorf("Kind(%q, %q) = %q, want %q", c.setting, c.host, got, c.want)
		}
	}
}

func TestAPIURL_UsesTheSettingElseTheForgesDefault(t *testing.T) {
	t.Parallel()
	cases := []struct {
		kind          forge.ForgeKind
		setting, host string
		want          string
	}{
		{forge.KindGitHub, "", "github.com", "https://api.github.com"},
		{forge.KindGitHub, "", "github.example.com", "https://github.example.com/api/v3"},
		{forge.KindGitLab, "", "gitlab.com", "https://gitlab.com/api/v4"},
		{forge.KindGitHub, "https://ghe.example.com/api/v3/", "any", "https://ghe.example.com/api/v3"},
		{forge.KindGitLab, "https://gitlab.example.com", "any", "https://gitlab.example.com/api/v4"},
		{forge.KindGitLab, "https://gitlab.example.com/api/v4/", "any", "https://gitlab.example.com/api/v4"},
		{forge.KindGitLab, "https://code.example.com/gitlab", "any", "https://code.example.com/gitlab/api/v4"},
		{forgetest.TestForge, "https://tf.example.com/api/", "any", "https://tf.example.com/api"},
		{forgetest.TestForge, "", "tf.example.com", "https://tf.example.com/testforge/api"},
		// An IPv6 literal, as a remote URL's host gives it, stays whole.
		{forge.KindGitHub, "", "::1", "https://[::1]/api/v3"},
		{forge.KindGitLab, "", "2001:db8::1", "https://[2001:db8::1]/api/v4"},
	}
	for _, c := range cases {
		if got := forge.APIURL(c.kind, c.setting, c.host); got != c.want {
			t.Errorf("APIURL(%q, %q, %q) = %q, want %q", c.kind, c.setting, c.host, got, c.want)
		}
	}
}

// secretMap is a workspace.SecretReader over the secrets of the workspace
// "w": a name in fail answers an error instead of its value.
type secretMap struct {
	values map[string]string
	fail   map[string]bool
}

var errUnreadable = errors.New("no key opens the secret")

func (s secretMap) Get(_ context.Context, scope secret.Scope, scopeID, name string) (string, bool, error) {
	if scope != secret.ScopeWorkspace || scopeID != "w" {
		return "", false, nil
	}
	if s.fail[name] {
		return "", true, errUnreadable
	}
	v, ok := s.values[name]
	return v, ok, nil
}

func TestResolveCredential_FollowsTheSecretsOrderOfTheTarget(t *testing.T) {
	t.Parallel()
	type secrets = map[string]string
	pat := func(token string) forge.Credential { return forge.Credential{Kind: forge.CredentialPAT, Token: token} }
	basic := func(token string) forge.Credential {
		return forge.Credential{Kind: forge.CredentialBasic, Token: token}
	}
	none := forge.Credential{Kind: forge.CredentialNone}
	cases := []struct {
		target  forge.Target
		secrets secrets
		fail    string // a secret that cannot be read, which fails the call
		want    forge.Credential
	}{
		{forge.TargetOrigin, secrets{"GIT_PAT": "t1"}, "", pat("t1")},
		{forge.TargetOrigin, secrets{"GIT_PAT": "t1", "GIT_USERNAME": "u", "GIT_PASSWORD": "p"}, "", pat("t1")},
		{forge.TargetOrigin, secrets{"GIT_USERNAME": "u", "GIT_PASSWORD": "p"}, "", basic("p")},
		{forge.TargetOrigin, secrets{"GIT_USERNAME": "u"}, "", none},
		{forge.TargetOrigin, secrets{"GIT_PAT": "", "GIT_USERNAME": "u", "GIT_PASSWORD": "p"}, "", basic("p")},
		{forge.TargetOrigin, secrets{"GIT_PAT": ""}, "", none},
		{forge.TargetOrigin, secrets{}, "", none},
		{forge.TargetOrigin, secrets{"UPSTREAM_GIT_PAT": "u1"}, "", none},
		{forge.TargetUpstream, secrets{"UPSTREAM_GIT_PAT": "u1", "GIT_PAT": "o1"}, "", pat("u1")},
		{forge.TargetUpstream, secrets{"UPSTREAM_GIT_USERNAME": "u", "UPSTREAM_GIT_PASSWORD": "up", "GIT_PAT": "o1"}, "", basic("up")},
		{forge.TargetUpstream, secrets{"UPSTREAM_GIT_USERNAME": "u", "GIT_PAT": "o1"}, "", pat("o1")},
		{forge.TargetUpstream, secrets{"UPSTREAM_GIT_PAT": "", "GIT_PAT": "o1"}, "", pat("o1")},
		{forge.TargetUpstream, secrets{"GIT_USERNAME": "u", "GIT_PASSWORD": "p"}, "", basic("p")},
		{forge.TargetUpstream, secrets{}, "", none},
		// A secret late in the order that cannot be read is an error too,
		// never no credential.
		{forge.TargetUpstream, secrets{"GIT_USERNAME": "u"}, "GIT_PASSWORD", forge.Credential{}},
	}
	for _, c := range cases {
		got, err := forge.ResolveCredential(t.Context(), secretMap{values: c.secrets, fail: map[string]bool{c.fail: true}}, "w", c.target)
		if got != c.want || (c.fail == "") != (err == nil) || c.fail != "" && !errors.Is(err, errUnreadable) {
			t.Errorf("ResolveCredential(%s) over %v with %q unreadable = %+v, %v, want %+v", c.target, c.secrets, c.fail, got, err, c.want)
		}
	}
}

func TestResolveCredential_ReadsTheSecretsOnEveryCall(t *testing.T) {
	t.Parallel()
	reader := secretMap{values: map[string]string{"GIT_PAT": "t1"}}
	for _, want := range []string{"t1", "t2"} {
		reader.values["GIT_PAT"] = want
		got, err := forge.ResolveCredential(t.Context(), reader, "w", forge.TargetOrigin)
		if err != nil || got.Token != want {
			t.Fatalf("ResolveCredential after GIT_PAT became %q = %+v, %v", want, got, err)
		}
	}
}

func TestResolve_DerivesTheTargetsRepositoryForgeAPIURLAndCredential(t *testing.T) {
	t.Parallel()
	reader := secretMap{values: map[string]string{"GIT_PAT": "o1", "UPSTREAM_GIT_PAT": "u1"}}
	ws := workspace.Workspace{Slug: "w", GitURL: new("https://github.com/acme/widgets.git"), UpstreamURL: new("git@code.example.com:up/proj.git")}
	cases := []struct {
		name     string
		target   forge.Target
		settings forge.Settings
		want     forge.Resolution
	}{
		{"origin on github.com", forge.TargetOrigin, forge.Settings{},
			forge.Resolution{Target: forge.TargetOrigin, Repository: forge.Repository{Host: "github.com", Owner: "acme", Name: "widgets"},
				Kind: forge.KindGitHub, APIURL: "https://api.github.com", Credential: forge.Credential{Kind: forge.CredentialPAT, Token: "o1"}}},
		{"upstream on a GitLab its setting names", forge.TargetUpstream,
			forge.Settings{APIURL: "http://ignored", UpstreamAPIURL: "https://code.example.com/gitlab/"},
			forge.Resolution{Target: forge.TargetUpstream, Repository: forge.Repository{Host: "code.example.com", Owner: "up", Name: "proj"},
				Kind: forge.KindGitLab, APIURL: "https://code.example.com/gitlab/api/v4", Credential: forge.Credential{Kind: forge.CredentialPAT, Token: "u1"}}},
	}
	for _, c := range cases {
		if got, err := forge.Resolve(t.Context(), reader, ws, c.target, c.settings); err != nil || got != c.want {
			t.Errorf("%s: Resolve = %+v, %v, want %+v", c.name, got, err, c.want)
		}
	}
}

func TestResolve_DecidesTheForgeBySettingThenAPIURLThenHost(t *testing.T) {
	t.Parallel()
	reader := secretMap{}
	cases := []struct {
		name, kind, apiURL, host string
		want                     forge.ForgeKind
	}{
		{"the kind setting on a host naming no forge", "gitlab", "", "code.example.com", forge.KindGitLab},
		{"the kind setting over the API URL and the host", "gitlab", "https://api.github.com", "github.com", forge.KindGitLab},
		{"the kind setting naming a forge registered beside GitHub and GitLab", forgetest.TestForge, "", "github.com", forgetest.TestForge},
		{"an API URL naming one forge over the host", "", "https://gitlab.example.com/api/v4", "github.internal", forge.KindGitLab},
		{"an API URL naming a forge registered beside GitHub and GitLab", "", "https://tf.example.com/testforge/api", "github.com", forgetest.TestForge},
		{"the host when the API URL names none", "", "https://api.example.com", "gitlab.com", forge.KindGitLab},
		{"the host when the API URL names two", "", "https://gitlab.example.com/github-mirror", "github.com", forge.KindGitHub},
		{"a host naming a forge registered beside GitHub and GitLab", "", "", "testforge.example.com", forgetest.TestForge},
	}
	for _, c := range cases {
		remote := new("https://" + c.host + "/acme/widgets.git")
		ws := workspace.Workspace{Slug: "w", GitURL: remote, UpstreamURL: remote}
		// The other target's settings name another forge, or none that is
		// registered, and are not asked.
		for target, settings := range map[forge.Target]forge.Settings{
			forge.TargetOrigin:   {Kind: c.kind, APIURL: c.apiURL, UpstreamKind: "retired", UpstreamAPIURL: "http://ignored"},
			forge.TargetUpstream: {UpstreamKind: c.kind, UpstreamAPIURL: c.apiURL, Kind: "retired", APIURL: "http://ignored"},
		} {
			if got, err := forge.Resolve(t.Context(), reader, ws, target, settings); err != nil || got.Kind != c.want {
				t.Errorf("%s: Resolve(%s) = %q, %v, want %q", c.name, target, got.Kind, err, c.want)
			}
		}
	}
}

func TestResolve_RefusesAForgeWithoutADefaultAPIURLUntilItsSettingIsSet(t *testing.T) {
	t.Parallel()
	registerOddForges()
	ws := workspace.Workspace{Slug: "w", GitURL: new("https://code.example.com/acme/widgets.git"),
		UpstreamURL: new("https://nodefault.example.com/up/proj.git")}
	cases := []struct {
		name     string
		target   forge.Target
		settings forge.Settings
	}{
		{"origin, its forge named by the kind setting", forge.TargetOrigin, forge.Settings{Kind: noDefault}},
		{"upstream, its forge told by the host", forge.TargetUpstream, forge.Settings{APIURL: "https://nodefault.example.com/api"}},
	}
	for _, c := range cases {
		_, err := forge.Resolve(t.Context(), secretMap{}, ws, c.target, c.settings)
		rerr, ok := errors.AsType[*forge.ResolveError](err)
		if !ok || rerr.Type != forge.ErrorTypeAPIURLInvalid || !strings.Contains(rerr.Message, c.target.SettingName()) {
			t.Errorf("%s: Resolve = %v, want %s naming %s", c.name, err, forge.ErrorTypeAPIURLInvalid, c.target.SettingName())
		}
	}
	set := forge.Settings{Kind: noDefault, APIURL: "https://nodefault.example.com/api/", UpstreamAPIURL: "https://nodefault.example.com/api"}
	for _, target := range []forge.Target{forge.TargetOrigin, forge.TargetUpstream} {
		got, err := forge.Resolve(t.Context(), secretMap{}, ws, target, set)
		if err != nil || got.Kind != noDefault || got.APIURL != "https://nodefault.example.com/api" {
			t.Errorf("Resolve(%s) with the API URL set = %+v, %v, want %s at https://nodefault.example.com/api", target, got, err, noDefault)
		}
	}
}

func TestResolve_IgnoresAForgeRegisteredUnderTheNameUnknown(t *testing.T) {
	t.Parallel()
	registerOddForges()
	cases := []struct {
		name, host string
		settings   forge.Settings
		want       forge.ForgeKind // KindUnknown for a forge_unknown refusal
	}{
		{"named by the kind setting", "github.com", forge.Settings{Kind: string(forge.KindUnknown)}, forge.KindUnknown},
		{"told by the host", "unknown.example.com", forge.Settings{}, forge.KindUnknown},
		{"beside GitHub in the API URL setting", "code.example.com", forge.Settings{APIURL: "https://github.unknown.example.com"}, forge.KindGitHub},
		{"beside GitLab in the host", "gitlab.unknown.example.com", forge.Settings{}, forge.KindGitLab},
	}
	for _, c := range cases {
		ws := workspace.Workspace{Slug: "w", GitURL: new("https://" + c.host + "/acme/widgets.git")}
		got, err := forge.Resolve(t.Context(), secretMap{}, ws, forge.TargetOrigin, c.settings)
		if c.want == forge.KindUnknown {
			if rerr, ok := errors.AsType[*forge.ResolveError](err); !ok || rerr.Type != forge.ErrorTypeUnknown {
				t.Errorf("%s: Resolve = %+v, %v, want %s", c.name, got, err, forge.ErrorTypeUnknown)
			}
			continue
		}
		if err != nil || got.Kind != c.want {
			t.Errorf("%s: Resolve = %+v, %v, want %s", c.name, got, err, c.want)
		}
	}
	if got := forge.APIURL(forge.KindUnknown, "", "unknown.example.com"); got != "" {
		t.Errorf("APIURL(unknown) = %q, want \"\"", got)
	}
}
