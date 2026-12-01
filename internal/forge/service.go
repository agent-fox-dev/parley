package forge

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/scrub"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/store"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// The scopes a personal access token needs for the forge routes: reading
// the forge, and writing to it, which grants reading too.
const (
	ScopeRead  = "forge:read"
	ScopeWrite = "forge:write"
)

// AccessDecider decides a caller's access to a workspace, as the access
// rule does. The forge routes ask it about a task fork's parent, which the
// pipeline's access check, run on the fork, does not decide.
type AccessDecider interface {
	Decide(ctx context.Context, c access.Caller, slug string, need access.Need) (access.Decision, error)
}

// SettingsReader gives a workspace's settings with their defaults, as the
// workspace service's settings registry does.
type SettingsReader interface {
	EffectiveSettings(stored map[string]json.RawMessage, defaultBranch *string) map[string]any
}

// EventEmitter records a hub event in a store transaction of its own, as
// the event component's EmitNow does.
type EventEmitter interface {
	EmitNow(ctx context.Context, in event.Input) (event.Record, error)
}

// Deps are what the forge component reads: the workspace records, their
// settings and secrets, the access rule it asks about a fork's parent, the
// options of the issuex clients it builds for its calls and of the one
// transport they share, the event log a write is recorded in, the hub's
// scrubber, logger and clock, and the hub's external URL; and what the
// webhook routes change: the store, in whose transaction a webhook secret
// and its event are written together, the secret writer and the event
// log's transactional emitter.
type Deps struct {
	// Workspaces reads the workspace record of a slug.
	Workspaces func(ctx context.Context, slug string) (workspace.Workspace, bool, error)
	Settings   SettingsReader
	Secrets    workspace.SecretReader
	Access     AccessDecider
	// Client are the options of the forge requests: the transport and the
	// proxy built when the component is bound, and the clock, wait,
	// deadline, body limit and version of every client built on them.
	Client ClientOptions
	// Events records the event of every write that reached the forge.
	Events      EventEmitter
	Scrubber    *scrub.Scrubber
	Logger      *slog.Logger
	Now         func() time.Time
	ExternalURL string
	// Store is the transactional store the webhook routes write in.
	Store *store.Store
	// SecretWriter stores and removes the webhook secret.
	SecretWriter SecretWriter
	// Log records the webhook routes' events in their store transaction,
	// so that an event commits or rolls back with the change it reports
	// (docs/adr/05-deliver-events-by-reading-the-log-by-position.md).
	Log TxEmitter
}

// Component serves the hub's forge routes: their shared checks, and for
// each call an issuex client built over the one transport every forge
// request goes through.
// The hub creates its zero value when it is composed, builds the routes
// with it then, and binds it in a start hook, before the first request.
type Component struct {
	deps Deps
	// transport is the one transport of every forge request, and agent the
	// User-Agent they carry.
	transport http.RoundTripper
	agent     string

	mu           sync.Mutex
	lastDelivery LastDeliveryProvider
}

// Bind gives the component its dependencies, and builds from d.Client the
// transport every forge request goes through, which every issuex client of
// a call shares.
func (c *Component) Bind(d Deps) {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Client.Now == nil {
		d.Client.Now = d.Now
	}
	if d.Client.Deadline <= 0 {
		d.Client.Deadline = DefaultDeadline
	}
	if d.Client.MaxBody <= 0 {
		d.Client.MaxBody = DefaultMaxBody
	}
	c.deps = d
	c.transport = newTransport(d.Client)
	c.agent = userAgent(d.Client.Version)
}

// Routes are the forge component's routes, the reads, the writes, the
// webhook's and the delivery log's, which the hub registers. They may be built before the
// component is bound.
func (c *Component) Routes() []server.Route {
	read := func(pattern string, params func(*http.Request, *Call) error, ops []Operation,
		serve func(http.ResponseWriter, *http.Request, *Call) error) server.Route {
		return c.Route(Route{Method: http.MethodGet, Pattern: pattern, Scope: ScopeRead, Need: access.NeedRead, Params: params,
			Operations: sends(ops...), Serve: serve})
	}
	return append([]server.Route{
		c.Route(Route{Method: http.MethodGet, Pattern: "/workspaces/:slug/forge", Scope: ScopeRead, Need: access.NeedRead,
			NoTarget: true, Serve: c.serveStatus}),
		read("/workspaces/:slug/forge/repository", nil, []Operation{opGetRepository}, serveRepository),
		read("/workspaces/:slug/issues", readIssueList, []Operation{opListIssues}, serveIssues),
		// The thread reads the issue and then its comments.
		read("/workspaces/:slug/issues/:number", readIssueNumber, []Operation{opReadIssue, opListComments}, c.serveIssueThread),
		read(commentsPattern, readComments, []Operation{opListComments}, serveComments),
	}, slices.Concat(c.pullRoutes(), c.writeRoutes(), c.webhookRoutes(), c.deliveryRoutes())...)
}

// settings reads the forge settings of w. A stored value that is not a
// string is its JSON text, which the check at use refuses.
func (c *Component) settings(w workspace.Workspace) Settings {
	effective := c.deps.Settings.EffectiveSettings(w.Settings, w.DefaultBranch)
	read := func(name string) string {
		switch v := effective[name].(type) {
		case string:
			return v
		case json.RawMessage:
			return string(v)
		}
		return ""
	}
	return Settings{APIURL: read(SettingAPIURL), UpstreamAPIURL: read(SettingUpstreamAPIURL),
		Kind: read(SettingKind), UpstreamKind: read(SettingUpstreamKind)}
}

// LastDeliveryProvider reports the time of the newest webhook delivery
// recorded for the workspace slug, and whether there is one.
type LastDeliveryProvider func(ctx context.Context, slug string) (time.Time, bool, error)

// SetLastDeliveryProvider registers p as the source of the diagnostic
// document's webhook.last_delivery_at, replacing the one registered before;
// nil registers none. It may be called at any time.
func (c *Component) SetLastDeliveryProvider(p LastDeliveryProvider) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastDelivery = p
}

// lastDeliveryProvider is the provider registered, nil for none.
func (c *Component) lastDeliveryProvider() LastDeliveryProvider {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastDelivery
}
