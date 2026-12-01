package forge

import (
	"strings"

	"github.com/agent-fox-dev/aflib/issuex"
	"github.com/agent-fox-dev/parley/internal/textcut"
)

// Outcome is what the hub made of one webhook delivery.
type Outcome string

// The outcomes of a delivery. A reduction ends in one of the first four;
// OutcomeDuplicate is the answer to a delivery id already recorded, which
// is decided before any reduction.
const (
	OutcomeRelayed            Outcome = "relayed"
	OutcomeIgnored            Outcome = "ignored"
	OutcomeRepositoryMismatch Outcome = "repository_mismatch"
	OutcomeMalformed          Outcome = "malformed"
	OutcomeDuplicate          Outcome = "duplicate"
)

// maxActionBytes is the most bytes of a delivery's action the hub keeps, so
// that a record has a bounded size whatever a forge names an action.
const maxActionBytes = 64

// Repos are the repositories, as owner/name, a workspace receives
// deliveries for: its origin's and, for a carry-patch workspace, its
// upstream's. "" names none.
type Repos struct {
	Origin   string
	Upstream string
}

// HookEvent is the draft of one hub event a delivery relays.
type HookEvent struct {
	// Type is the event type, parley.forge.<...>.
	Type         string
	ResourceType string
	// ResourceID is never empty: a delivery whose event lacks its number
	// or ref is malformed.
	ResourceID string
	// Metadata holds exactly the keys of the event's kind (see
	// hook_event.go), from the forge-neutral event; never free text such as
	// a body, a comment or a commit message.
	Metadata map[string]any
	// Actor is the forge login of the delivery's sender, "" when the
	// forge names none.
	Actor string
}

// Reduction is what a delivery's payload comes to: its action and the
// target it names, its outcome, and the events to relay, which only the
// outcome OutcomeRelayed has.
type Reduction struct {
	// Action is the action of the first forge-neutral event the forge
	// reduces the payload to, cut to 64 bytes; "" when there is none.
	Action string
	// Target is the workspace's repository the payload names, nil when it
	// names neither; it is set whatever the outcome.
	Target  *Target
	Outcome Outcome
	Events  []HookEvent
}

// Reduce decides what the hub makes of a verified delivery of the forge
// kind, the registered name of the forge that took it: event is the
// delivery's event name, body its raw payload, and repos the workspace's
// repositories. What the payload says is the forge's webhook scheme's to
// read; a kind with no scheme reads no repository and no event. It does no
// I/O.
func Reduce(kind ForgeKind, event string, body []byte, repos Repos) Reduction {
	scheme := webhookOf(kind)
	full, err := scheme.Reduce(event, body)
	if err != nil {
		// The scheme drops the repository with the events when its events
		// are malformed; read without them, a malformed delivery keeps its
		// target.
		bare := *scheme
		bare.Events = nil
		base, err := bare.Reduce(event, body)
		if err != nil {
			return Reduction{Outcome: OutcomeMalformed}
		}
		return Reduction{Target: repos.match(base.Repository), Outcome: OutcomeMalformed}
	}
	red := Reduction{Target: repos.match(full.Repository)}
	if len(full.Events) > 0 {
		red.Action = textcut.Bytes(full.Events[0].Action, maxActionBytes)
	}

	events, ok := hookEvents(full.Events, full.Sender)
	switch {
	case !ok:
		red.Outcome = OutcomeMalformed
	case len(events) == 0:
		red.Outcome = OutcomeIgnored
	case full.Repository == "":
		red.Outcome = OutcomeMalformed
	case red.Target == nil:
		red.Outcome = OutcomeRepositoryMismatch
	default:
		red.Outcome, red.Events = OutcomeRelayed, events
	}
	return red
}

// webhookOf is the webhook scheme of the forge kind, an empty one when no
// forge registered under its name has one.
func webhookOf(kind ForgeKind) *issuex.WebhookScheme {
	if f, ok := registration(kind); ok && f.Webhook != nil {
		return f.Webhook
	}
	return &issuex.WebhookScheme{}
}

// match is the target whose repository is path, ignoring case: the origin
// first, then the upstream; nil when neither is.
func (r Repos) match(path string) *Target {
	switch {
	case path == "":
		return nil
	case r.Origin != "" && strings.EqualFold(path, r.Origin):
		return new(TargetOrigin)
	case r.Upstream != "" && strings.EqualFold(path, r.Upstream):
		return new(TargetUpstream)
	}
	return nil
}
