package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/parley/internal/config"
)

// DefaultDiscoveryTimeout bounds one read of a provider's discovery
// document when DiscoveryOptions gives no timeout.
const DefaultDiscoveryTimeout = 10 * time.Second

// discoveryInterval is the least time between the starts of two reads of
// one provider's discovery document: a provider that is down is not asked
// at every request, and one that came back is usable within this time.
const discoveryInterval = 30 * time.Second

// maxDiscoveryRedirects is how many redirects a read of a discovery
// document follows.
const maxDiscoveryRedirects = 5

// discoveryPath is where an OpenID Connect provider publishes its
// discovery document, under its issuer.
const discoveryPath = "/.well-known/openid-configuration"

// DiscoveryOptions are what a Providers reads discovery documents with.
type DiscoveryOptions struct {
	// Client sends the requests; nil is http.DefaultClient.
	Client *http.Client
	// Timeout bounds one read of a document; 0 is DefaultDiscoveryTimeout.
	Timeout time.Duration
	// Now is the clock the time between two reads is counted on; nil is
	// time.Now.
	Now func() time.Time
	// Logger takes the warning of a read, after the first, that gave no
	// document the hub can use; nil discards it.
	Logger *slog.Logger
}

// DiscoveryFailure is a provider whose discovery document could not be used.
type DiscoveryFailure struct {
	// Provider is the provider's name.
	Provider string
	// Reason says what was wrong, in fixed words that hold nothing of the
	// provider's answer.
	Reason string
}

// Providers is the configured identity providers with the endpoints each is
// reached at. A provider is ready when all three of its endpoints are
// known: github, google and an OpenID Connect provider whose table writes
// them are ready from the start; any other OpenID Connect provider becomes
// ready when its discovery document was read and accepted, and stays so
// while the hub runs. The providers route, the callback and through it the
// identity client take a provider's endpoints from here, so that a provider
// that is down when the hub starts costs its own logins and nothing else.
// A Providers is safe for concurrent use.
type Providers struct {
	client  callClient
	now     func() time.Time
	logger  *slog.Logger
	mu      sync.Mutex
	entries []*providerEntry // in file order
}

// providerEntry is one provider and where its discovery stands. Its fields
// are guarded by the mutex of its Providers.
type providerEntry struct {
	// name is the provider's name; it never changes, so it is read
	// without the mutex.
	name string
	// provider is the configured provider, and once ready the provider
	// with every endpoint set.
	provider config.Provider
	ready    bool
	// reading says that a read of the document is running, and lastRead is
	// when the last one began; the zero time when there was none.
	reading  bool
	lastRead time.Time
}

// NewProviders returns the providers of a configuration. No discovery
// document is read before Discover or the first request that needs one.
func NewProviders(configured []config.Provider, o DiscoveryOptions) *Providers {
	if o.Client == nil {
		o.Client = http.DefaultClient
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultDiscoveryTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	// A redirect is followed only to where an endpoint may be: an issuer
	// that sends the hub to a plain http host elsewhere would let whoever
	// is on that hop name the token endpoint the client secret goes to.
	hc := *o.Client
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxDiscoveryRedirects || !config.OIDCEndpoint(req.URL.String()) {
			return errors.New("the issuer redirects to where a discovery document is not read from")
		}
		return nil
	}
	ps := &Providers{client: callClient{hc: &hc, timeout: o.Timeout}, now: o.Now, logger: o.Logger}
	for _, p := range configured {
		ready := p.AuthorizeURL != "" && p.TokenURL != "" && p.UserinfoURL != ""
		ps.entries = append(ps.entries, &providerEntry{name: p.Name, provider: p, ready: ready})
	}
	return ps
}

// Discover reads the discovery document of every provider that is not
// ready, all at the same time, and returns when the reads have ended, which
// takes at most one timeout however many providers do not answer. It
// returns the providers that are still not ready, each with the reason, in
// file order: the hub calls it once, when it starts, and starts all the
// same. A later request that needs such a provider reads its document
// again.
func (ps *Providers) Discover(ctx context.Context) []DiscoveryFailure {
	ps.mu.Lock()
	entries := slices.Clone(ps.entries)
	ps.mu.Unlock()
	reasons := make([]string, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		wg.Go(func() { _, reasons[i] = ps.resolve(ctx, e) })
	}
	wg.Wait()
	var failures []DiscoveryFailure
	for i, e := range entries {
		if reasons[i] != "" {
			failures = append(failures, DiscoveryFailure{Provider: e.name, Reason: reasons[i]})
		}
	}
	return failures
}

// known reports whether a provider named name is configured, ready or not.
func (ps *Providers) known(name string) bool {
	return ps.entry(name) != nil
}

// entry returns the provider named name, nil when none is configured.
func (ps *Providers) entry(name string) *providerEntry {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	i := slices.IndexFunc(ps.entries, func(e *providerEntry) bool { return e.name == name })
	if i < 0 {
		return nil
	}
	return ps.entries[i]
}

// ready returns the provider named name with its endpoints, and whether it
// is ready. For a provider that is not, it reads the discovery document
// first when a read is due, and logs why a document could not be used.
func (ps *Providers) ready(ctx context.Context, name string) (config.Provider, bool) {
	e := ps.entry(name)
	if e == nil {
		return config.Provider{}, false
	}
	p, reason := ps.resolve(ctx, e)
	ps.warn(e, reason)
	return p, p.Name != ""
}

// list returns the ready providers in file order, and whether every
// configured provider is among them. It reads the discovery document of
// each provider that is not ready and whose read is due, all at the same
// time, and logs why a document could not be used.
func (ps *Providers) list(ctx context.Context) (ready []config.Provider, all bool) {
	ps.mu.Lock()
	entries := slices.Clone(ps.entries)
	ps.mu.Unlock()
	resolved := make([]config.Provider, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		wg.Go(func() {
			var reason string
			resolved[i], reason = ps.resolve(ctx, e)
			ps.warn(e, reason)
		})
	}
	wg.Wait()
	for _, p := range resolved {
		if p.Name != "" {
			ready = append(ready, p)
		}
	}
	return ready, len(ready) == len(entries)
}

// warn logs the reason a read of e's discovery document gave nothing the
// hub can use; "" is no such read.
func (ps *Providers) warn(e *providerEntry, reason string) {
	if reason != "" {
		ps.logger.Warn("the discovery document of an identity provider cannot be used", "provider", e.name, "reason", reason)
	}
}

// resolve returns e's provider with its endpoints when it is ready, and the
// zero provider when it is not. For a provider that is not ready it reads
// the discovery document first, unless a read of it is running or the last
// one began less than discoveryInterval ago; the caller waits for the read
// it starts. reason is why a read this call made gave no document the hub
// can use, and "" when the call made none or the document was accepted.
func (ps *Providers) resolve(ctx context.Context, e *providerEntry) (p config.Provider, reason string) {
	ps.mu.Lock()
	now := ps.now()
	due := !e.reading && (e.lastRead.IsZero() || now.Sub(e.lastRead) >= discoveryInterval)
	if e.ready || !due {
		defer ps.mu.Unlock()
		if e.ready {
			return e.provider, ""
		}
		return config.Provider{}, ""
	}
	e.reading, e.lastRead = true, now
	configured := e.provider
	ps.mu.Unlock()

	// The read serves every request that waits for the provider, and the
	// next one is 30 s away, so it does not end with the request that
	// happened to start it; its own timeout bounds it.
	found, reason := ps.discover(context.WithoutCancel(ctx), configured)

	ps.mu.Lock()
	defer ps.mu.Unlock()
	e.reading = false
	if reason != "" {
		return config.Provider{}, reason
	}
	e.provider, e.ready = found, true
	return found, ""
}

// discover reads p's discovery document and returns p with the endpoints
// its table leaves out taken from the document. reason is "" when the
// document was accepted: status 200, a JSON object, the configured issuer,
// and every endpoint the table leaves out under the rule of a written one.
func (ps *Providers) discover(ctx context.Context, p config.Provider) (found config.Provider, reason string) {
	issuer := strings.TrimSuffix(p.Issuer, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+discoveryPath, nil)
	if err != nil {
		return config.Provider{}, "the issuer is not a valid URL"
	}
	req.Header.Set("Accept", "application/json")
	status, body, err := ps.client.call(req, "issuer")
	if err != nil {
		return config.Provider{}, "the issuer did not answer"
	}
	if status != http.StatusOK {
		return config.Provider{}, fmt.Sprintf("the issuer answered status %d", status)
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil || doc == nil {
		return config.Provider{}, "the document is not a JSON object"
	}
	text := func(name string) string {
		var s string
		_ = json.Unmarshal(doc[name], &s)
		return s
	}
	if strings.TrimSuffix(text("issuer"), "/") != issuer {
		return config.Provider{}, "the document names another issuer"
	}
	for _, endpoint := range []struct {
		name  string
		field *string
	}{
		{"authorization_endpoint", &p.AuthorizeURL},
		{"token_endpoint", &p.TokenURL},
		{"userinfo_endpoint", &p.UserinfoURL},
	} {
		if *endpoint.field != "" {
			continue
		}
		value := text(endpoint.name)
		switch {
		case value == "":
			return config.Provider{}, "the document has no " + endpoint.name
		case !config.OIDCEndpoint(value):
			return config.Provider{}, "the document's " + endpoint.name + " is neither an https URL nor an http URL on localhost or 127.0.0.1"
		}
		*endpoint.field = value
	}
	return p, ""
}
