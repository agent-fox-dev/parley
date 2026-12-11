package hub

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/agent-fox-dev/parley/internal/identity"
)

// composeIdentity adds the identity records to the transactional store,
// installs the identity service as the pipeline's authenticator, so that
// every non-public route under /api/v1 is authenticated, installs the scope
// check, which holds a PAT to the scope each route of every part declares,
// adds the service's admin check to the access checks, and registers the
// service's routes: GET
// /auth/providers, POST /auth/callback and the user, org and membership
// routes of Service.Routes. The service gets its store, clock and
// configuration in a start hook, which runs before the hub serves its first
// request, with the client that reads a user's identity from the configured
// providers at login. The hook reads the discovery documents of the OpenID
// Connect providers that need one; the providers whose document could not be
// used are a start report, so that a start that fails in a later hook still
// writes its one error line and nothing else
// (docs/adr/06-load-the-secret-keys-before-the-stores-open.md). The service is kept on the composition, where later
// parts register their removers.
func composeIdentity(c *Composition) {
	svc := &identity.Service{}
	c.identity = svc
	c.AddSchemaStep(identity.SchemaStep)
	c.AddSchemaStep(identity.PersonalOrgStep)
	c.AddSchemaStep(identity.AgentUsersStep)
	var undiscovered []identity.DiscoveryFailure
	c.AddStartHook("identity", func(ctx context.Context, rt *Runtime) error {
		providers := identity.NewProviders(rt.Config.OAuth.Providers, identity.DiscoveryOptions{
			Client: http.DefaultClient, Now: rt.Now, Logger: rt.Logger,
		})
		// A provider that does not answer delays the start by one timeout
		// and never fails it: callers with a key or a token need no
		// provider.
		undiscovered = providers.Discover(ctx)
		svc.Bind(identity.Deps{
			Store:       rt.Store,
			Now:         rt.Now,
			Providers:   providers,
			ExternalURL: rt.Config.Server.ExternalURL,
			Client:      identity.NewOAuthClient(http.DefaultClient, identity.DefaultProviderTimeout),
		})
		return nil
	})
	c.addStartReport(func(logger *slog.Logger) {
		for _, f := range undiscovered {
			logger.Warn("the discovery document of an identity provider cannot be used", "provider", f.Provider, "reason", f.Reason)
		}
	})
	c.SetAuthenticator(svc.Authenticate)
	c.SetScopeCheck(identity.ScopeCheck)
	c.AddAccessCheck(svc.AdminCheck)
	for _, r := range svc.Routes() {
		c.AddRoute(r)
	}
}
