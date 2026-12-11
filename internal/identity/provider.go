package identity

import (
	"net/url"

	"github.com/agent-fox-dev/parley/internal/config"
)

// oauthProvider is what the hub needs to know about an identity provider
// beyond its configuration. The endpoints are not here: internal/config
// resolves them, from the configuration file or the provider's public ones.
type oauthProvider struct {
	// scope is the scopes the hub asks for, space-separated.
	scope string
	// authorizeParams are query parameters the provider's authorize endpoint
	// needs besides client_id and scope.
	authorizeParams url.Values
}

// oauthProviders are the providers the hub knows by name.
var oauthProviders = map[string]oauthProvider{
	"github": {scope: "user:email"},
	// Google requires response_type on its authorize endpoint.
	"google": {scope: "openid email profile", authorizeParams: url.Values{"response_type": {"code"}}},
}

// oidcProvider is what the hub asks of every OpenID Connect provider an
// operator names: the scopes that make the userinfo endpoint answer the
// claims the hub reads, in the authorization code flow.
var oidcProvider = oauthProvider{scope: "openid email profile", authorizeParams: url.Values{"response_type": {"code"}}}

// flowOf is what the hub asks of p at its authorize endpoint: by its type
// for an OpenID Connect provider, by its name for the others.
func flowOf(p config.Provider) oauthProvider {
	if p.Type == config.TypeOIDC {
		return oidcProvider
	}
	return oauthProviders[p.Name]
}

// authorizeURL is where a client sends the browser to sign in with p: the
// provider's authorize endpoint with the hub's client id and scopes, beside
// the query parameters the endpoint already carries. The client secret
// never goes into it.
func authorizeURL(p config.Provider) (string, error) {
	u, err := url.Parse(p.AuthorizeURL)
	if err != nil {
		return "", err
	}
	flow := flowOf(p)
	q := u.Query()
	q.Set("client_id", p.ClientID)
	q.Set("scope", flow.scope)
	for k, vs := range flow.authorizeParams {
		q[k] = vs
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}
