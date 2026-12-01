package forge

import (
	"maps"
	"net/url"
	"slices"
	"strconv"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/textcut"
)

// An event travels to every reader of the workspace and to event webhooks,
// so it carries identifiers and links only: what an event of each kind
// holds is built here, from the few values of a forge-neutral event, and
// nothing else of the payload reaches it. The names, the metadata and the
// cuts are the hub's, whatever forge sent the delivery.

// maxTitleBytes is the most bytes of an issue title an event keeps.
const maxTitleBytes = 256

// maxLabels is the most label names an issue event lists.
const maxLabels = 100

// maxLabelBytes is the most bytes of a label name an event keeps: every
// event of an issue lists its labels, and a delivery relays up to 100
// label events, so without it one delivery could write a hundred times its
// size. 1024 bytes keeps whole every name a forge creates (GitLab allows
// 255 characters, GitHub 50).
const maxLabelBytes = 1024

// maxLabelEvents is the most label events one delivery relays, so that a
// delivery yields a bounded number of events.
const maxLabelEvents = 100

// hookActions are the actions of each kind of forge-neutral event the hub
// has an event for; an event of another kind or action is not relayed. A
// push has no action.
var hookActions = map[issuex.EventKind][]string{
	issuex.EventIssue:       {"opened", "edited", "closed", "reopened", "labeled", "unlabeled"},
	issuex.EventComment:     {"created"},
	issuex.EventPullRequest: {"opened", "reopened", "synchronize", "closed", "merged"},
	issuex.EventPush:        {""},
}

// hookEvents are the hub events of a delivery's forge-neutral events, in
// their order, each with the sender as its actor: an event the hub has no
// name for is dropped, and the label events past the first maxLabelEvents
// too. False when an event the hub names lacks what identifies it (an
// issue's, comment's or pull request's number, a push's ref, a label
// event's label), which makes the delivery malformed.
func hookEvents(events []issuex.Event, sender string) ([]HookEvent, bool) {
	var out []HookEvent
	labels := 0
	for _, e := range events {
		if !slices.Contains(hookActions[e.Kind], e.Action) {
			continue
		}
		ev, ok := hookEvent(e)
		if !ok {
			return nil, false
		}
		if e.Kind == issuex.EventIssue && (e.Action == "labeled" || e.Action == "unlabeled") {
			if labels == maxLabelEvents {
				continue
			}
			labels++
		}
		ev.Actor = sender
		out = append(out, ev)
	}
	return out, true
}

// hookEvent is the hub event of a forge-neutral event of a kind and action
// the hub names; false when it lacks what identifies it. An issue event
// carries the issue's number, link and labels, with its title or, for a
// label event, the label; a comment event its link and whether it is on a
// pull request, never its text; a pull request event its link, branches
// and whether it merged; a push the revisions before and after it.
func hookEvent(e issuex.Event) (HookEvent, bool) {
	number := int64(e.Number)
	id := strconv.FormatInt(number, 10)
	switch e.Kind {
	case issuex.EventIssue:
		labelEvent := e.Action == "labeled" || e.Action == "unlabeled"
		if number < 1 || labelEvent && e.Label == "" {
			return HookEvent{}, false
		}
		m := map[string]any{"number": number, "url": cleanURL(e.URL), "labels": labelNames(e.Labels)}
		if labelEvent {
			m["label"] = textcut.Bytes(e.Label, maxLabelBytes)
		} else {
			m["title"] = textcut.Bytes(e.Title, maxTitleBytes)
		}
		return HookEvent{Type: "parley.forge.issue." + e.Action, ResourceType: "issue", ResourceID: id, Metadata: m}, true
	case issuex.EventComment:
		return HookEvent{Type: "parley.forge.comment.created", ResourceType: "comment", ResourceID: id,
			Metadata: map[string]any{"number": number, "comment_url": cleanURL(e.URL), "pull_request": e.OnPullRequest}}, number >= 1
	case issuex.EventPullRequest:
		return HookEvent{Type: "parley.forge.pull_request." + e.Action, ResourceType: "pull_request", ResourceID: id,
			Metadata: map[string]any{"number": number, "url": cleanURL(e.URL), "head": e.HeadBranch, "base": e.BaseBranch,
				"merged": e.Action == "merged"}}, number >= 1
	default:
		return HookEvent{Type: "parley.forge.push", ResourceType: "ref", ResourceID: e.Ref,
			Metadata: map[string]any{"ref": e.Ref, "before": e.Before, "after": e.After}}, e.Ref != ""
	}
}

// input is the hub event of the draft, relayed for the workspace slug from
// the delivery deliveryID of the forge kind, its registered name, for the
// target repository: the forge is its actor, with no id, and its metadata
// names the forge, the target, the delivery and the forge login of its
// sender beside the draft's own. The event log sets its action, the last
// segment of its type.
func (ev HookEvent) input(slug string, kind ForgeKind, target Target, deliveryID string) event.Input {
	m := maps.Clone(ev.Metadata)
	if m == nil {
		m = map[string]any{}
	}
	m["forge"], m["target"], m["delivery_id"], m["actor"] = string(kind), string(target), deliveryID, ev.Actor
	return event.Input{Type: ev.Type, Workspace: &slug, ActorType: event.ActorForge,
		ResourceType: ev.ResourceType, ResourceID: ev.ResourceID, Metadata: m}
}

// labelNames are the first maxLabels of an issue's label names, in their
// order, each cut to maxLabelBytes. Never nil, so that it is a JSON list.
func labelNames(names []string) []string {
	out := make([]string, 0, min(len(names), maxLabels))
	for _, name := range names[:min(len(names), maxLabels)] {
		out = append(out, textcut.Bytes(name, maxLabelBytes))
	}
	return out
}

// cleanURL is raw as an absolute URL with a host and without its userinfo,
// which may hold a credential; "" when raw is anything else.
func cleanURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return ""
	}
	u.User = nil
	return u.String()
}
