package hub

import (
	"context"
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
// providers at login. The service is kept on the composition, where later
// parts register their removers.
func composeIdentity(c *Composition) {
	svc := &identity.Service{}
	c.identity = svc
	c.AddSchemaStep(identity.SchemaStep)
	c.AddSchemaStep(identity.PersonalOrgStep)
	c.AddSchemaStep(identity.AgentUsersStep)
	c.AddStartHook("identity", func(_ context.Context, rt *Runtime) error {
		svc.Bind(identity.Deps{
			Store:       rt.Store,
			Now:         rt.Now,
			Providers:   rt.Config.OAuth.Providers,
			ExternalURL: rt.Config.Server.ExternalURL,
			Client:      identity.NewOAuthClient(rt.Config.OAuth.Providers, http.DefaultClient, identity.DefaultProviderTimeout),
		})
		return nil
	})
	c.SetAuthenticator(svc.Authenticate)
	c.SetScopeCheck(identity.ScopeCheck)
	c.AddAccessCheck(svc.AdminCheck)
	for _, r := range svc.Routes() {
		c.AddRoute(r)
	}
}
