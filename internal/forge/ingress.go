package forge

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/secret"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// IngressPattern is the pattern, in http.ServeMux syntax, the ingress is
// mounted under: outside the REST API, so that a delivery passes neither
// its authentication nor its rate limit nor its body limit, none of which
// a forge can satisfy.
const IngressPattern = "POST /hooks/forge/{slug}"

// maxDeliveryBytes is the largest delivery body the ingress reads.
const maxDeliveryBytes = 1 << 20

// maxDeliveryIDBytes is the longest delivery id a forge's webhook scheme
// takes, which the refusal of a longer one names.
const maxDeliveryIDBytes = 255

// The ingress's refusals. A workspace that cannot receive deliveries, for
// whatever reason, and a delivery that is not proven, for whatever reason,
// each get one fixed answer, so that the answer tells an unauthenticated
// caller nothing about the workspace or the secret.
var (
	errNoIngress       = server.NotFound("not found")
	errUnauthenticated = server.Unauthenticated("delivery signature missing or invalid")
	errDeliveryTooBig  = server.PayloadTooLarge(fmt.Sprintf("the delivery body is larger than %d bytes", maxDeliveryBytes))
	errDeliveryID      = server.InvalidRequest(fmt.Sprintf("the delivery id header is missing, empty, longer than %d characters "+
		"or holds a character outside space to ~", maxDeliveryIDBytes))
	errDeliveryEvent = server.InvalidRequest("the delivery's event name header is missing or empty")
	errMalformed     = server.InvalidRequest("the delivery's payload is not a JSON object of the form its event has")
)

// Ingress is the handler of the forge webhook deliveries of every
// workspace, which the hub mounts under IngressPattern. A delivery is the
// registered forge's whose webhook scheme recognises its headers, the
// workspace's own forges asked first, and is proven by that forge's rules
// against the workspace's webhook secret alone, read on every request. It
// answers in a fixed order: the workspace, the forge and its credential,
// the body, the delivery id and event name, then the outcome of recording
// it. It never calls the forge, and logs neither the body, the signature,
// the token nor the secret.
func (c *Component) Ingress() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outcome, err := c.ingest(r)
		if err == nil && outcome != OutcomeMalformed {
			server.WriteJSON(w, http.StatusAccepted, map[string]Outcome{"outcome": outcome})
			return
		}
		var e *server.Error
		switch {
		case err == nil:
			// A malformed delivery is refused, and its record kept, so
			// that the forge's redelivery is answered as a duplicate.
			e = errMalformed
		case errors.As(err, &e):
		case errors.Is(err, errWorkspaceGone):
			// Deleted after its record was read: answered as every
			// workspace without a webhook is.
			e = errNoIngress
		default:
			// The cause names the workspace and the step, never the
			// payload or the secret.
			if c.deps.Logger != nil {
				c.deps.Logger.LogAttrs(r.Context(), slog.LevelError, "internal error",
					slog.String("request_id", server.RequestID(r.Context())),
					slog.String("error", err.Error()))
			}
			e = server.Internal("internal error")
		}
		server.WriteError(w, e)
	})
}

// ingest decides a delivery and, once it is proven, records it, returning
// its outcome; a refusal is a *server.Error.
func (c *Component) ingest(r *http.Request) (Outcome, error) {
	ctx := r.Context()
	slug := r.PathValue("slug")
	ws, ok, err := c.deps.Workspaces(ctx, slug)
	if err != nil {
		return "", fmt.Errorf("read workspace %s: %w", slug, err)
	}
	// The secret is read for every slug, an unknown one and a fork's
	// included, so that the refusals cost the same reads and their time
	// does not tell an unauthenticated caller which workspaces exist. A
	// secret that cannot be read fails the delivery as the hub's fault: it
	// is never taken for a workspace without a webhook.
	key, found, err := c.deps.Secrets.Get(ctx, secret.ScopeWorkspace, slug, SecretWebhook)
	if err != nil {
		return "", fmt.Errorf("read the webhook secret of %s: %w", slug, err)
	}
	if !ok || ws.Kind == access.KindFork || !found || key == "" {
		return "", errNoIngress
	}

	f, ok := deliveryForge(ws, c.settings(ws), r.Header)
	if !ok {
		return "", errUnauthenticated
	}
	scheme := f.Webhook
	// A scheme that authenticates by its headers alone is verified before
	// the body is read, so that an unproven caller cannot make the hub read
	// a megabyte; what the headers say of the id and the event name is
	// answered only after the body, as for every scheme. Not when a forge
	// that signs the body recognises the headers too: the body is read for
	// it on a workspace of that forge, and a refusal before the body on
	// another workspace would tell the caller which forge the workspace is
	// on.
	if scheme.HeaderOnly() && !signedBody(r.Header) {
		if _, err := scheme.Verify(r.Header, nil, key); errors.Is(err, issuex.ErrDeliveryUnverified) {
			return "", errUnauthenticated
		}
	}

	body, err := readDelivery(r)
	if err != nil {
		return "", err
	}
	d, err := scheme.Verify(r.Header, body, key)
	var refused *issuex.DeliveryError
	switch {
	case err == nil:
	case errors.Is(err, issuex.ErrDeliveryUnverified):
		return "", errUnauthenticated
	case errors.As(err, &refused) && refused.Field == "event":
		return "", errDeliveryEvent
	default:
		return "", errDeliveryID
	}
	return c.RecordDelivery(ctx, slug, ForgeKind(f.Name), d.ID, d.Event, body)
}

// deliveryForge is the registered forge whose webhook scheme recognises the
// headers h of a delivery to ws. The forges resolved for the workspace's
// origin and, in carry-patch mode, its upstream are asked first, since
// several forges send the same header and only the workspace knows which
// one it is on; then every registered forge in registration order. A forge
// without a webhook scheme recognises nothing. False when none recognises
// the headers.
func deliveryForge(ws workspace.Workspace, settings Settings, h http.Header) (issuex.Forge, bool) {
	targets := []Target{TargetOrigin}
	if ws.Mode == workspace.ModeCarryPatch {
		targets = append(targets, TargetUpstream)
	}
	var first []ForgeKind
	for _, t := range targets {
		if kind, ok := targetForge(ws, t, settings); ok {
			first = append(first, kind)
		}
	}
	forges := registered()
	// A stable sort keeps registration order among the forges asked later.
	slices.SortStableFunc(forges, func(a, b issuex.Forge) int {
		return askedAt(first, ForgeKind(a.Name)) - askedAt(first, ForgeKind(b.Name))
	})
	for _, f := range forges {
		if f.Webhook.Recognises(h) {
			return f, true
		}
	}
	return issuex.Forge{}, false
}

// signedBody reports whether a registered forge whose webhook scheme
// proves a delivery by its body recognises the headers h.
func signedBody(h http.Header) bool {
	return slices.ContainsFunc(registered(), func(f issuex.Forge) bool {
		return f.Webhook.Recognises(h) && !f.Webhook.HeaderOnly()
	})
}

// askedAt is the place of kind among the forges asked first, past them
// when it is not one of them.
func askedAt(first []ForgeKind, kind ForgeKind) int {
	if i := slices.Index(first, kind); i >= 0 {
		return i
	}
	return len(first)
}

// readDelivery reads the body of a delivery, refusing one over
// maxDeliveryBytes without reading past the limit, or at all when its
// declared length is already over it.
func readDelivery(r *http.Request) ([]byte, error) {
	if r.ContentLength > maxDeliveryBytes {
		return nil, errDeliveryTooBig
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxDeliveryBytes+1))
	if err != nil {
		return nil, server.InvalidRequest("the delivery body could not be read")
	}
	if len(body) > maxDeliveryBytes {
		return nil, errDeliveryTooBig
	}
	return body, nil
}
