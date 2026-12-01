package forge

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/secret"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// The workspace secrets that hold a carry-patch workspace's upstream
// credential, the names internal/carrypatch gives them.
const (
	secretUpstreamGitPAT      = "UPSTREAM_GIT_PAT"
	secretUpstreamGitUsername = "UPSTREAM_GIT_USERNAME"
	secretUpstreamGitPassword = "UPSTREAM_GIT_PASSWORD"
)

// remoteSchemes are the URL schemes a remote URL may have; a remote without
// a scheme is in git's scp form, user@host:owner/name.
var remoteSchemes = map[string]bool{"https": true, "http": true, "ssh": true, "git": true}

// ParseRemote derives the forge repository the remote URL raw names, and
// whether it names one: it does when it has a host and at least two path
// segments that are not empty once one trailing .git is removed from the
// last. User information and a port are ignored.
func ParseRemote(raw string) (Repository, bool) {
	var host, path string
	if scheme, _, found := strings.Cut(raw, "://"); found {
		u, err := url.Parse(raw)
		if err != nil || !remoteSchemes[strings.ToLower(scheme)] {
			return Repository{}, false
		}
		host, path = u.Hostname(), u.Path
	} else {
		// The scp form: the host ends at the first colon, which comes
		// before any slash; a local path has none.
		colon := strings.IndexByte(raw, ':')
		if colon < 0 || strings.IndexByte(raw[:colon], '/') >= 0 {
			return Repository{}, false
		}
		host, path = raw[:colon], raw[colon+1:]
		if at := strings.LastIndexByte(host, '@'); at >= 0 {
			host = host[at+1:]
		}
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	host = strings.TrimPrefix(strings.ToLower(host), "www.")
	var segments []string
	for s := range strings.SplitSeq(path, "/") {
		if s != "" {
			segments = append(segments, s)
		}
	}
	if host == "" || len(segments) < 2 {
		return Repository{}, false
	}
	name := strings.TrimSuffix(segments[len(segments)-1], ".git")
	if name == "" {
		return Repository{}, false
	}
	return Repository{Host: host, Owner: strings.Join(segments[:len(segments)-1], "/"), Name: name}, true
}

// Kind tells the forge of a remote target from its API URL setting and its
// remote's host, in that order: the first of the two that exactly one
// registered forge recognises names the forge. One that no registered forge
// recognises, or more than one, decides nothing. It is KindUnknown when
// neither decides.
func Kind(setting, host string) ForgeKind {
	forges := registered()
	if setting != "" {
		if kind, ok := recognisedBy(forges, func(f issuex.Forge) bool {
			return f.RecognisesAPIURL != nil && f.RecognisesAPIURL(setting)
		}); ok {
			return kind
		}
	}
	host = normHost(host)
	if kind, ok := recognisedBy(forges, func(f issuex.Forge) bool { return f.RecognisesHost != nil && f.RecognisesHost(host) }); ok {
		return kind
	}
	return KindUnknown
}

// recognisedBy is the one forge of forges for which recognises holds;
// false when it holds for none or for more than one.
func recognisedBy(forges []issuex.Forge, recognises func(issuex.Forge) bool) (ForgeKind, bool) {
	var found []ForgeKind
	for _, f := range forges {
		if recognises(f) {
			found = append(found, ForgeKind(f.Name))
		}
	}
	if len(found) != 1 {
		return KindUnknown, false
	}
	return found[0], true
}

// registered is the forges registered in issuex in registration order but
// one named KindUnknown: the hub reports that name for a forge it cannot
// decide, so a forge of that name could not be told from none, and it is
// no forge to the hub.
func registered() []issuex.Forge {
	return slices.DeleteFunc(issuex.Forges(), func(f issuex.Forge) bool { return ForgeKind(f.Name) == KindUnknown })
}

// registration is the registration of the forge kind in issuex; false when
// no forge the hub takes is registered under its name.
func registration(kind ForgeKind) (issuex.Forge, bool) {
	forges := registered()
	i := slices.IndexFunc(forges, func(f issuex.Forge) bool { return ForgeKind(f.Name) == kind })
	if i < 0 {
		return issuex.Forge{}, false
	}
	return forges[i], true
}

// normHost is a host as a registered forge's host rule takes it: in lower
// case, without a port and without a leading www. An IPv6 literal is kept
// whole, in the brackets a URL writes it in: cut at its first colon, it
// would name another host, or none, and a forge's default API URL would
// send the workspace's credential there.
func normHost(host string) string {
	host = strings.ToLower(host)
	switch {
	case strings.HasPrefix(host, "["):
		if end := strings.IndexByte(host, ']'); end > 0 {
			return host[:end+1]
		}
		return host
	case strings.Count(host, ":") > 1:
		return "[" + host + "]"
	}
	host, _, _ = strings.Cut(host, ":")
	return strings.TrimPrefix(host, "www.")
}

// APIURL is the API URL of the registered forge kind: the setting without
// one trailing "/" when it is set, otherwise the default the forge's
// registration gives for the remote's host. A GitLab API URL always ends in
// /api/v4, as forge resolution has always made it. It is "" for a kind that
// is not registered, and for a registration that gives no default.
func APIURL(kind ForgeKind, setting, host string) string {
	f, ok := registration(kind)
	switch {
	case !ok:
		return ""
	case setting == "" && f.DefaultAPIURL == nil:
		return ""
	case setting == "":
		return f.DefaultAPIURL(normHost(host))
	}
	api := strings.TrimSuffix(setting, "/")
	if kind == KindGitLab && !strings.HasSuffix(api, "/api/v4") {
		api += "/api/v4"
	}
	return api
}

// forgeOf decides the forge of the target t on the remote host from the
// workspace's settings: the target's forge setting when it is set, which
// must name a registered forge and is never second-guessed; otherwise what
// Kind tells from the target's API URL setting and the host. A forge that
// cannot be decided is a forge_unknown *ResolveError saying which settings
// decide it.
func forgeOf(t Target, settings Settings, host string) (ForgeKind, *ResolveError) {
	if named := settings.KindFor(t); named != "" {
		if _, ok := registration(ForgeKind(named)); !ok {
			return KindUnknown, &ResolveError{Type: ErrorTypeUnknown,
				Message: fmt.Sprintf("the setting %s names %q, under which no forge is registered; set it to a registered forge's name or to \"\"",
					t.KindSettingName(), named)}
		}
		return ForgeKind(named), nil
	}
	if kind := Kind(settings.For(t), host); kind != KindUnknown {
		return kind, nil
	}
	return KindUnknown, &ResolveError{Type: ErrorTypeUnknown,
		Message: fmt.Sprintf("cannot tell which registered forge serves %s; set %s to the forge's name, or %s to its API URL",
			host, t.KindSettingName(), t.SettingName())}
}

// remote is the remote URL of the target t of ws: git_url for origin,
// upstream_url for upstream; nil when it has none.
func (t Target) remote(ws workspace.Workspace) *string {
	if t == TargetUpstream {
		return ws.UpstreamURL
	}
	return ws.GitURL
}

// locate runs Resolve's first checks for the target t of the workspace ws,
// in their order, from the workspace's record and settings alone: the
// target's API URL setting is valid (forge_api_url_invalid), its remote URL
// (git_url for origin, upstream_url for upstream) names a repository, and
// forgeOf decides the forge (both forge_unknown). The repository is
// returned, with ok, whenever the remote names one, even when the forge
// cannot be decided. It needs no default API URL and reads no credential,
// so that it may answer an unauthenticated caller: it reads no secret and
// sends nothing.
func locate(ws workspace.Workspace, t Target, settings Settings) (repo Repository, ok bool, kind ForgeKind, rerr *ResolveError) {
	if err := CheckAPIURL(settings.For(t)); err != nil {
		return Repository{}, false, KindUnknown, &ResolveError{Type: ErrorTypeAPIURLInvalid,
			Message: fmt.Sprintf("the setting %s %s", t.SettingName(), err)}
	}
	if remote := t.remote(ws); remote != nil {
		repo, ok = ParseRemote(*remote)
	}
	if !ok {
		return Repository{}, false, KindUnknown, &ResolveError{Type: ErrorTypeUnknown,
			Message: fmt.Sprintf("the %s URL of the workspace names no forge repository", t)}
	}
	kind, rerr = forgeOf(t, settings, repo.Host)
	return repo, true, kind, rerr
}

// CheckAPIURL accepts "", which means the default, and an absolute https
// URL with a host and without user information, query or fragment. It is
// the rule the settings route stores the value by, checked again at use
// because a stored value is not the forge's to trust.
func CheckAPIURL(setting string) error {
	return workspace.ValidateForgeURL(setting)
}

// ResolveCredential reads the credential of the target from the secrets of
// the workspace slug, anew on every call so that a changed secret counts at
// its next use. Each secret counts without the white space around it. For
// origin: a non-empty GIT_PAT is a token; otherwise GIT_USERNAME and
// GIT_PASSWORD, both set and not empty, are basic with the password as
// token; otherwise none. For upstream the UPSTREAM_ secrets are
// tried in the same order first, then the origin's. A secret that cannot be
// read is an error, never no credential, so that a broken secret store does
// not turn into an anonymous request.
func ResolveCredential(ctx context.Context, secrets workspace.SecretReader, slug string, target Target) (Credential, error) {
	if target == TargetUpstream {
		c, found, err := readCredential(ctx, secrets, slug, secretUpstreamGitPAT, secretUpstreamGitUsername, secretUpstreamGitPassword)
		if err != nil || found {
			return c, err
		}
	}
	c, found, err := readCredential(ctx, secrets, slug, workspace.SecretGitPAT, workspace.SecretGitUsername, workspace.SecretGitPassword)
	if err != nil || found {
		return c, err
	}
	return Credential{Kind: CredentialNone}, nil
}

// readCredential reads one token secret and one user name and password
// pair, and reports whether they make a credential. Each value is taken
// without the white space around it, as issuex sends a token, so that the
// token a forge may echo is the one its error message is scrubbed of.
func readCredential(ctx context.Context, secrets workspace.SecretReader, slug, patName, userName, passwordName string) (Credential, bool, error) {
	var values [3]string
	for i, name := range []string{patName, userName, passwordName} {
		v, _, err := secrets.Get(ctx, secret.ScopeWorkspace, slug, name)
		if err != nil {
			return Credential{}, false, fmt.Errorf("read the forge credential of %s: %w", slug, err)
		}
		v = strings.TrimSpace(v)
		if i == 0 && v != "" {
			return Credential{Kind: CredentialPAT, Token: v}, true, nil
		}
		values[i] = v
	}
	if values[1] != "" && values[2] != "" {
		return Credential{Kind: CredentialBasic, Token: values[2]}, true, nil
	}
	return Credential{}, false, nil
}

// Resolve derives everything a forge request for the target of the
// workspace ws needs: the repository its remote URL names (git_url for
// origin, upstream_url for upstream), the forge, the API URL and the
// credential. A request that cannot succeed is a *ResolveError, checked in
// this order: the target's API URL setting is invalid
// (forge_api_url_invalid); the URL names no repository, or the forge cannot
// be decided, its forge setting naming no registered forge included
// (forge_unknown), so that the forge setting rescues neither of the
// failures before it; the API URL setting is "" and the forge's
// registration gives no default (forge_api_url_invalid). The
// credential is read only then; a secret that cannot be read is another
// error. Which workspace's record, settings and secrets apply, such as a
// fork's parent's, is the caller's choice.
func Resolve(ctx context.Context, secrets workspace.SecretReader, ws workspace.Workspace, target Target, settings Settings) (Resolution, error) {
	repo, _, kind, rerr := locate(ws, target, settings)
	if rerr != nil {
		return Resolution{}, rerr
	}
	api := APIURL(kind, settings.For(target), repo.Host)
	if api == "" {
		return Resolution{}, &ResolveError{Type: ErrorTypeAPIURLInvalid,
			Message: fmt.Sprintf("the forge %s gives no default API URL; set %s to its API URL", kind, target.SettingName())}
	}
	cred, err := ResolveCredential(ctx, secrets, ws.Slug, target)
	if err != nil {
		return Resolution{}, err
	}
	return Resolution{Target: target, Repository: repo, Kind: kind, APIURL: api, Credential: cred}, nil
}
