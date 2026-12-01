package forge

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/buildinfo"
)

// sentKey is the context key of a call's count of the requests handed to
// the forge transport.
type sentKey struct{}

// counting is the hub's forge transport: it counts every request whose
// context carries a call's count, a redirect's hop and a request whose
// connection then fails included, before handing it on. It has no
// CloseIdleConnections, so that a client built on it cannot close the
// connections every other client shares.
type counting struct{ next http.RoundTripper }

func (t counting) RoundTrip(r *http.Request) (*http.Response, error) {
	if n, ok := r.Context().Value(sentKey{}).(*atomic.Int64); ok {
		n.Add(1)
	}
	return t.next.RoundTrip(r)
}

// newTransport is the transport every forge request of the hub goes
// through, built once from o: o.Transport, or a copy of
// http.DefaultTransport when it is nil; a *http.Transport is copied and
// given the proxy o.Env names, never the process's (ADR 06), and another
// round tripper is used as it is.
func newTransport(o ClientOptions) http.RoundTripper {
	transport := o.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if t, ok := transport.(*http.Transport); ok {
		t = t.Clone()
		t.Proxy = proxyFunc(o.Env)
		transport = t
	}
	return counting{next: transport}
}

// userAgent is the User-Agent of the hub's forge requests: parleyd/ and
// version, or the build's version when it is "".
func userAgent(version string) string {
	if version == "" {
		version = buildinfo.Get().Version
	}
	return "parleyd/" + version
}

// newClient builds the issuex client of the resolution res, from res and
// the hub's outbound settings alone: the forge, its API URL and the token
// of the credential, none for CredentialNone, sent through the shared
// transport with the hub's user agent, clock, wait, deadline and body
// limit. Nothing is read from the environment and nothing is sent.
func (c *Component) newClient(res Resolution) (issuex.Client, error) {
	o := c.deps.Client
	token := res.Credential.Token
	if res.Credential.Kind == CredentialNone {
		token = ""
	}
	return issuex.New(issuex.Config{
		Forge:            issuex.ForgeType(res.Kind),
		APIURL:           res.APIURL,
		Token:            token,
		UserAgent:        c.agent,
		Transport:        c.transport,
		Now:              o.Now,
		Wait:             o.Wait,
		Timeout:          o.Deadline,
		MaxResponseBytes: o.MaxBody,
		Repo:             repoOf(res.Repository),
	})
}

// repoOf is the repository r in issuex's terms.
func repoOf(r Repository) issuex.Repo {
	return issuex.Repo{Owner: r.Owner, Name: r.Name, Host: r.Host}
}

// Forge is the issuex client of the call's resolution, built anew so that
// it holds the credential the secrets hold now, and the context to call it
// with: ctx's values without its cancellation, so that a request is not cut
// off half way when its caller leaves, carrying the call's count of the
// requests sent. A client that cannot be built is the hub's own error,
// which names no credential.
func (c *Call) Forge(ctx context.Context) (context.Context, issuex.Client, error) {
	client, err := c.forge.newClient(c.Resolution)
	if err != nil {
		return nil, nil, fmt.Errorf("build the forge client: %w", err)
	}
	return c.sending(ctx), client, nil
}

// sending is ctx without its cancellation, carrying the call's count of
// the requests sent.
func (c *Call) sending(ctx context.Context) context.Context {
	return context.WithValue(context.WithoutCancel(ctx), sentKey{}, &c.sent)
}

// Repo is the target's repository in issuex's terms.
func (c *Call) Repo() issuex.Repo { return repoOf(c.Resolution.Repository) }
