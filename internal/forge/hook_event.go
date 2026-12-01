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
// the hub names; false when it lacks what identifies it.
func hookEvent(e issuex.Event) (HookEvent, bool) {
	number := int64(e.Number)
	switch e.Kind {
	case issuex.EventIssue:
		if number < 1 || (e.Action == "labeled" || e.Action == "unlabeled") && e.Label == "" {
			return HookEvent{}, false
		}
		return issueEvent(e.Action, number, issueFields{title: e.Title, url: e.URL, labels: labelNames(e.Labels)}, e.Label), true
	case issuex.EventComment:
		return commentEvent(number, e.URL, e.OnPullRequest), number >= 1
	case issuex.EventPullRequest:
		return pullEvent(e.Action, number, e.URL, e.HeadBranch, e.BaseBranch), number >= 1
	default:
		return pushEvent(e.Ref, e.Before, e.After), e.Ref != ""
	}
}

// issueFields are what a forge says of an issue beside its number.
type issueFields struct {
	title, url string
	labels     []string
}

// issueEvent is the event parley.forge.issue.<action> of the issue: its
// number, link and labels, with its title, or with the label of a label
// event.
func issueEvent(action string, number int64, f issueFields, label string) HookEvent {
	m := map[string]any{"number": number, "url": cleanURL(f.url), "labels": f.labels}
	if action == "labeled" || action == "unlabeled" {
		m["label"] = textcut.Bytes(label, maxLabelBytes)
	} else {
		m["title"] = textcut.Bytes(f.title, maxTitleBytes)
	}
	return HookEvent{Type: "parley.forge.issue." + action, ResourceType: "issue", ResourceID: strconv.FormatInt(number, 10), Metadata: m}
}

// commentEvent is the event of a comment created on the issue or pull
// request of the number: its link and which of the two it is on, never its
// text.
func commentEvent(number int64, commentURL string, onPull bool) HookEvent {
	return HookEvent{Type: "parley.forge.comment.created", ResourceType: "comment", ResourceID: strconv.FormatInt(number, 10),
		Metadata: map[string]any{"number": number, "comment_url": cleanURL(commentURL), "pull_request": onPull}}
}

// pullEvent is the event parley.forge.pull_request.<kind> of the pull
// request: its number, link and branches, and whether it merged.
func pullEvent(kind string, number int64, link, head, base string) HookEvent {
	return HookEvent{Type: "parley.forge.pull_request." + kind, ResourceType: "pull_request", ResourceID: strconv.FormatInt(number, 10),
		Metadata: map[string]any{"number": number, "url": cleanURL(link), "head": head, "base": base, "merged": kind == "merged"}}
}

// pushEvent is the event of a push to the ref, with the revisions before
// and after it.
func pushEvent(ref, before, after string) HookEvent {
	return HookEvent{Type: "parley.forge.push", ResourceType: "ref", ResourceID: ref,
		Metadata: map[string]any{"ref": ref, "before": before, "after": after}}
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
