package forge_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/agent-fox-dev/aflib/issuex"
	"github.com/agent-fox-dev/parley/internal/forge"
	"github.com/agent-fox-dev/parley/internal/forge/forgetest"
)

// widgets are the repositories of a carry-patch workspace whose origin is
// acme/widgets and whose upstream is up/widgets.
var widgets = forge.Repos{Origin: "acme/widgets", Upstream: "up/widgets"}

// testForge is the registered name of the forge forgetest registers, whose
// deliveries spell out their forge-neutral events.
const testForge = forge.ForgeKind(forgetest.TestForge)

// ghPayload is a GitHub payload with the action and repository.full_name
// given, and the other members of extra; a nil value leaves its member out.
func ghPayload(action, fullName any, extra map[string]any) []byte {
	p := map[string]any{}
	if action != nil {
		p["action"] = action
	}
	if fullName != nil {
		p["repository"] = map[string]any{"full_name": fullName}
	}
	for k, v := range extra {
		p[k] = v
	}
	return []byte(jsonOf(p))
}

// glPayload is a GitLab payload with object_attributes.action and
// project.path_with_namespace given, and the other members of extra, whose
// object_attributes are added to the action; a nil value leaves its member
// out.
func glPayload(action, path any, extra map[string]any) []byte {
	attrs := map[string]any{}
	if action != nil {
		attrs["action"] = action
	}
	p := map[string]any{}
	for k, v := range extra {
		p[k] = v
	}
	if more, ok := extra["object_attributes"].(map[string]any); ok {
		for k, v := range more {
			attrs[k] = v
		}
	}
	p["object_attributes"] = attrs
	if path != nil {
		p["project"] = map[string]any{"path_with_namespace": path}
	}
	return []byte(jsonOf(p))
}

// hookBody is a payload of the forge kind, GitHub or GitLab, for
// acme/widgets with the action given and the other members of extra.
func hookBody(kind forge.ForgeKind, action any, extra map[string]any) []byte {
	if kind == forge.KindGitLab {
		return glPayload(action, "acme/widgets", extra)
	}
	return ghPayload(action, "acme/widgets", extra)
}

// tfIssue is a forge-neutral issue event of the action for issue 7.
func tfIssue(action string) issuex.Event {
	return issuex.Event{Kind: issuex.EventIssue, Action: action, Number: 7}
}

// labelChanges is a GitLab Issue Hook's changes.labels with the titles
// given.
func labelChanges(previous, current []string) map[string]any {
	list := func(titles []string) []any {
		out := make([]any, 0, len(titles))
		for _, t := range titles {
			out = append(out, map[string]any{"title": t})
		}
		return out
	}
	return map[string]any{"labels": map[string]any{"previous": list(previous), "current": list(current)}}
}

// numberedTitles are the titles of n labels, the prefix and a number
// padded to the width of n-1, so that their byte order is their order.
func numberedTitles(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%0*d", prefix, len(fmt.Sprint(n-1)), i)
	}
	return out
}

// described names each event by the last segment of its type, its
// resource id and its label, if any.
func described(evs []forge.HookEvent) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, fmt.Sprintf("%s(%s %v)", e.Type[strings.LastIndex(e.Type, ".")+1:], e.ResourceID, e.Metadata["label"]))
	}
	return out
}

func targetName(t *forge.Target) string {
	if t == nil {
		return "null"
	}
	return string(*t)
}

func TestReduce_AnswersABodyThatIsNotOneJSONObjectAsMalformed(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "[]", `"x"`, "42", "null", "{", "{} {}", "{} x", "payload=%7B%7D"} {
		red := forge.Reduce(forge.KindGitHub, "issues", []byte(body), forge.Repos{Origin: "acme/widgets"})
		if red.Outcome != forge.OutcomeMalformed || red.Action != "" || red.Target != nil || len(red.Events) != 0 {
			t.Errorf("Reduce(%q) = outcome %q, action %q, target %s, %d events; want malformed, \"\", null, none",
				body, red.Outcome, red.Action, targetName(red.Target), len(red.Events))
		}
	}
}

func TestReduce_ReadsTheActionAndTheTargetOfAnyObject(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 100)
	// The action is that of the delivery's first forge-neutral event, so a
	// body its forge reduces to no event, such as one that lacks the
	// issue's number, names none, whatever action it spells.
	labeled := map[string]any{"issue": map[string]any{"number": 7}, "label": map[string]any{"name": "bug"}}
	cases := []struct {
		name   string
		kind   forge.ForgeKind
		event  string
		body   []byte
		repos  forge.Repos
		action string
		target string
	}{
		{"github origin", forge.KindGitHub, "issues", ghPayload("labeled", "acme/widgets", nil), widgets, "", "origin"},
		{"github origin in another case", forge.KindGitHub, "issues", ghPayload("opened", "ACME/Widgets", nil), widgets, "", "origin"},
		{"github upstream", forge.KindGitHub, "issues", ghPayload("opened", "up/widgets", nil), widgets, "", "upstream"},
		{"github other repository", forge.KindGitHub, "issues", ghPayload("opened", "other/x", nil), widgets, "", "null"},
		{"github full_name missing", forge.KindGitHub, "issues", ghPayload("opened", nil, nil), widgets, "", "null"},
		{"github full_name not a string", forge.KindGitHub, "issues", ghPayload("opened", 7, nil), widgets, "", "null"},
		{"github repository not an object", forge.KindGitHub, "issues",
			[]byte(`{"action":"opened","repository":"acme/widgets"}`), widgets, "", "null"},
		{"gitlab upstream in another case", forge.KindGitLab, "Issue Hook", glPayload("open", "Up/Widgets", nil), widgets, "", "upstream"},
		{"gitlab group path", forge.KindGitLab, "Issue Hook", glPayload("open", "group/sub/widgets", nil),
			forge.Repos{Origin: "group/sub/widgets"}, "", "origin"},
		{"gitlab reads no top-level action", forge.KindGitLab, "Issue Hook",
			[]byte(`{"action":"open","project":{"path_with_namespace":"acme/widgets"}}`), widgets, "", "origin"},
		{"no upstream", forge.KindGitHub, "issues", ghPayload("opened", "up/widgets", nil),
			forge.Repos{Origin: "acme/widgets"}, "", "null"},
		{"origin equal to upstream", forge.KindGitHub, "issues", ghPayload("opened", "acme/widgets", nil),
			forge.Repos{Origin: "acme/widgets", Upstream: "acme/widgets"}, "", "origin"},
		{"action absent", forge.KindGitHub, "issues", ghPayload(nil, "acme/widgets", nil), widgets, "", "origin"},
		{"action not a string", forge.KindGitHub, "issues", ghPayload(5, "acme/widgets", nil), widgets, "", "origin"},
		{"long action", forge.KindGitHub, "issues", ghPayload(long, "acme/widgets", nil), widgets, "", "origin"},
		{"long action cut before a character", forge.KindGitHub, "issues",
			ghPayload(strings.Repeat("a", 63)+"é", "acme/widgets", nil), widgets, "", "origin"},
		{"github labeled issue", forge.KindGitHub, "issues", ghPayload("labeled", "acme/widgets", labeled), widgets, "labeled", "origin"},
		{"github pull request closed merged", forge.KindGitHub, "pull_request",
			ghPayload("closed", "acme/widgets", map[string]any{"pull_request": map[string]any{"number": 7, "merged": true}}), widgets, "merged", "origin"},
		{"gitlab issue opened", forge.KindGitLab, "Issue Hook",
			glPayload("open", "Up/Widgets", map[string]any{"object_attributes": map[string]any{"iid": 12}}), widgets, "opened", "upstream"},
		{"testforge origin", testForge, "issue", forgetest.TestForgePayload("acme/widgets", "kim", tfIssue("opened")), widgets, "opened", "origin"},
		{"testforge upstream in another case", testForge, "issue", forgetest.TestForgePayload("UP/widgets", "kim", tfIssue("closed")),
			widgets, "closed", "upstream"},
		{"testforge other repository", testForge, "issue", forgetest.TestForgePayload("other/x", "kim", tfIssue("opened")), widgets, "opened", "null"},
		{"testforge no repository", testForge, "issue", forgetest.TestForgePayload("", "kim", tfIssue("opened")), widgets, "opened", "null"},
		{"testforge long action", testForge, "issue", forgetest.TestForgePayload("acme/widgets", "kim", tfIssue(long)), widgets, long[:64], "origin"},
		{"testforge long action cut before a character", testForge, "issue",
			forgetest.TestForgePayload("acme/widgets", "kim", tfIssue(strings.Repeat("a", 63)+"é")), widgets, strings.Repeat("a", 63), "origin"},
	}
	for _, tc := range cases {
		red := forge.Reduce(tc.kind, tc.event, tc.body, tc.repos)
		if red.Action != tc.action || targetName(red.Target) != tc.target {
			t.Errorf("%s: action %q, target %s; want %q, %s", tc.name, red.Action, targetName(red.Target), tc.action, tc.target)
		}
	}

	// An event the hub relays nothing of still has its target.
	red := forge.Reduce(forge.KindGitHub, "ping", ghPayload(nil, "acme/widgets", map[string]any{"zen": "Keep it simple."}), widgets)
	if red.Outcome != forge.OutcomeIgnored || targetName(red.Target) != "origin" || len(red.Events) != 0 {
		t.Errorf("ping: outcome %q, target %s, %d events; want ignored, origin, none", red.Outcome, targetName(red.Target), len(red.Events))
	}
}

func TestReduce_DecidesTheOutcomeByTheFirstMatchingRow(t *testing.T) {
	t.Parallel()
	issue := func(number any) map[string]any { return map[string]any{"issue": map[string]any{"number": number}} }
	opened := []forge.HookEvent{{Type: "parley.forge.issue.opened", ResourceType: "issue", ResourceID: "7"}}
	cases := []struct {
		name    string
		kind    forge.ForgeKind
		event   string
		body    []byte
		outcome forge.Outcome
		events  []forge.HookEvent
	}{
		{"no mapping", forge.KindGitHub, "ping", ghPayload(nil, nil, nil), forge.OutcomeIgnored, nil},
		{"no mapping for the action", forge.KindGitHub, "issues", ghPayload("assigned", nil, issue(7)), forge.OutcomeIgnored, nil},
		{"required number missing", forge.KindGitHub, "issues", ghPayload("opened", "other/x", nil), forge.OutcomeMalformed, nil},
		{"required number a string", forge.KindGitHub, "issues", ghPayload("opened", "acme/widgets", issue("7")), forge.OutcomeMalformed, nil},
		{"required number 0", forge.KindGitHub, "issues", ghPayload("opened", "acme/widgets", issue(0)), forge.OutcomeMalformed, nil},
		{"required number not an integer", forge.KindGitHub, "issues", ghPayload("opened", "acme/widgets", issue(1.5)), forge.OutcomeMalformed, nil},
		{"required string empty", forge.KindGitHub, "push", ghPayload(nil, "acme/widgets", map[string]any{"ref": ""}), forge.OutcomeMalformed, nil},
		{"required string not a string", forge.KindGitHub, "push", ghPayload(nil, "acme/widgets", map[string]any{"ref": 7}), forge.OutcomeMalformed, nil},
		{"events without a repository", forge.KindGitHub, "issues", ghPayload("opened", nil, issue(7)), forge.OutcomeMalformed, nil},
		{"events of another repository", forge.KindGitHub, "issues", ghPayload("opened", "other/x", issue(7)), forge.OutcomeRepositoryMismatch, nil},
		{"relayed", forge.KindGitHub, "issues", ghPayload("opened", "acme/widgets", issue(7)), forge.OutcomeRelayed, opened},
		{"relayed for the upstream", forge.KindGitHub, "push", ghPayload(nil, "up/widgets", map[string]any{"ref": "refs/heads/main"}), forge.OutcomeRelayed,
			[]forge.HookEvent{{Type: "parley.forge.push", ResourceType: "ref", ResourceID: "refs/heads/main"}}},
		{"testforge without events", testForge, "issue", forgetest.TestForgePayload("acme/widgets", "kim"), forge.OutcomeIgnored, nil},
		{"testforge events without a repository", testForge, "issue", forgetest.TestForgePayload("", "kim", tfIssue("opened")), forge.OutcomeMalformed, nil},
		{"testforge events of another repository", testForge, "issue", forgetest.TestForgePayload("other/x", "kim", tfIssue("opened")),
			forge.OutcomeRepositoryMismatch, nil},
		{"testforge relayed", testForge, "issue", forgetest.TestForgePayload("ACME/widgets", "kim", tfIssue("opened")), forge.OutcomeRelayed, opened},
		{"testforge events not a list", testForge, "issue", []byte(`{"repository":"acme/widgets","events":{"kind":"issue"}}`), forge.OutcomeMalformed, nil},
		{"testforge issue number 0", testForge, "issue",
			forgetest.TestForgePayload("acme/widgets", "kim", issuex.Event{Kind: issuex.EventIssue, Action: "opened"}), forge.OutcomeMalformed, nil},
		{"testforge label event without its label", testForge, "issue", forgetest.TestForgePayload("acme/widgets", "kim", tfIssue("labeled")),
			forge.OutcomeMalformed, nil},
		{"testforge push without its ref", testForge, "push",
			forgetest.TestForgePayload("acme/widgets", "kim", issuex.Event{Kind: issuex.EventPush, After: "A"}), forge.OutcomeMalformed, nil},
	}
	for _, tc := range cases {
		red := forge.Reduce(tc.kind, tc.event, tc.body, widgets)
		if red.Outcome != tc.outcome || len(red.Events) != len(tc.events) {
			t.Errorf("%s: outcome %q with %d events; want %q with %d", tc.name, red.Outcome, len(red.Events), tc.outcome, len(tc.events))
			continue
		}
		for i, e := range red.Events {
			if e.Type != tc.events[i].Type || e.ResourceType != tc.events[i].ResourceType || e.ResourceID != tc.events[i].ResourceID {
				t.Errorf("%s: event %d = %+v, want %+v", tc.name, i, e, tc.events[i])
			}
		}
	}

	// A merge request update without a new revision relays nothing, which
	// is ignored even of no repository.
	update := map[string]any{"object_attributes": map[string]any{"iid": 9}}
	red := forge.Reduce(forge.KindGitLab, "Merge Request Hook", glPayload("update", nil, update), widgets)
	if red.Outcome != forge.OutcomeIgnored || len(red.Events) != 0 {
		t.Errorf("no events: outcome %q with %d events; want ignored with none", red.Outcome, len(red.Events))
	}
}

func TestReduce_RelaysTheEventOfAListedEventAndAction(t *testing.T) {
	t.Parallel()
	issue := map[string]any{"issue": map[string]any{"number": 7}}
	labeled := map[string]any{"issue": map[string]any{"number": 7}, "label": map[string]any{"name": "bug"}}
	pull := func(merged any) map[string]any {
		p := map[string]any{"number": 7}
		if merged != nil {
			p["merged"] = merged
		}
		return map[string]any{"pull_request": p}
	}
	iid := func(n any) map[string]any { return map[string]any{"object_attributes": map[string]any{"iid": n}} }
	note := func(kind, on string, n any) map[string]any {
		return map[string]any{"object_attributes": map[string]any{"noteable_type": kind}, on: map[string]any{"iid": n}}
	}
	ev := func(typ, resourceType, id string, metadata map[string]any) forge.HookEvent {
		return forge.HookEvent{Type: typ, ResourceType: resourceType, ResourceID: id, Metadata: metadata}
	}
	gh, gl := forge.KindGitHub, forge.KindGitLab
	cases := []struct {
		kind   forge.ForgeKind
		event  string
		action any
		extra  map[string]any
		want   forge.HookEvent
	}{
		{gh, "issues", "opened", issue, ev("parley.forge.issue.opened", "issue", "7", nil)},
		{gh, "issues", "edited", issue, ev("parley.forge.issue.edited", "issue", "7", nil)},
		{gh, "issues", "closed", issue, ev("parley.forge.issue.closed", "issue", "7", nil)},
		{gh, "issues", "reopened", issue, ev("parley.forge.issue.reopened", "issue", "7", nil)},
		{gh, "issues", "labeled", labeled, ev("parley.forge.issue.labeled", "issue", "7", map[string]any{"label": "bug"})},
		{gh, "issues", "unlabeled", labeled, ev("parley.forge.issue.unlabeled", "issue", "7", map[string]any{"label": "bug"})},
		{gh, "issue_comment", "created", issue, ev("parley.forge.comment.created", "comment", "7", map[string]any{"pull_request": false})},
		{gh, "issue_comment", "created", map[string]any{"issue": map[string]any{"number": 7, "pull_request": map[string]any{"url": "https://x"}}},
			ev("parley.forge.comment.created", "comment", "7", map[string]any{"pull_request": true})},
		// The forge tells a pull request's comment by any value of
		// issue.pull_request but null.
		{gh, "issue_comment", "created", map[string]any{"issue": map[string]any{"number": 7, "pull_request": "https://x"}},
			ev("parley.forge.comment.created", "comment", "7", map[string]any{"pull_request": true})},
		{gh, "pull_request", "opened", pull(nil), ev("parley.forge.pull_request.opened", "pull_request", "7", nil)},
		{gh, "pull_request", "reopened", pull(nil), ev("parley.forge.pull_request.reopened", "pull_request", "7", nil)},
		{gh, "pull_request", "synchronize", pull(nil), ev("parley.forge.pull_request.synchronize", "pull_request", "7", nil)},
		{gh, "pull_request", "closed", pull(true), ev("parley.forge.pull_request.merged", "pull_request", "7", nil)},
		{gh, "pull_request", "closed", pull(false), ev("parley.forge.pull_request.closed", "pull_request", "7", nil)},
		{gh, "pull_request", "closed", pull(nil), ev("parley.forge.pull_request.closed", "pull_request", "7", nil)},
		{gh, "pull_request", "closed", pull("yes"), ev("parley.forge.pull_request.closed", "pull_request", "7", nil)},
		{gh, "push", nil, map[string]any{"ref": "refs/heads/main"}, ev("parley.forge.push", "ref", "refs/heads/main", nil)},
		{gl, "Issue Hook", "open", iid(12), ev("parley.forge.issue.opened", "issue", "12", nil)},
		{gl, "Issue Hook", "close", iid(12), ev("parley.forge.issue.closed", "issue", "12", nil)},
		{gl, "Issue Hook", "reopen", iid(12), ev("parley.forge.issue.reopened", "issue", "12", nil)},
		{gl, "Note Hook", "", note("Issue", "issue", 5), ev("parley.forge.comment.created", "comment", "5", map[string]any{"pull_request": false})},
		{gl, "Note Hook", "create", note("MergeRequest", "merge_request", 9), ev("parley.forge.comment.created", "comment", "9",
			map[string]any{"pull_request": true})},
		{gl, "Merge Request Hook", "open", iid(9), ev("parley.forge.pull_request.opened", "pull_request", "9", nil)},
		{gl, "Merge Request Hook", "close", iid(9), ev("parley.forge.pull_request.closed", "pull_request", "9", nil)},
		{gl, "Merge Request Hook", "reopen", iid(9), ev("parley.forge.pull_request.reopened", "pull_request", "9", nil)},
		{gl, "Merge Request Hook", "merge", iid(9), ev("parley.forge.pull_request.merged", "pull_request", "9", nil)},
		{gl, "Merge Request Hook", "update", map[string]any{"object_attributes": map[string]any{"iid": 9, "oldrev": "abc"}},
			ev("parley.forge.pull_request.synchronize", "pull_request", "9", nil)},
		// The forge takes any oldrev but null for a new revision, the empty
		// one included.
		{gl, "Merge Request Hook", "update", map[string]any{"object_attributes": map[string]any{"iid": 9, "oldrev": ""}},
			ev("parley.forge.pull_request.synchronize", "pull_request", "9", nil)},
		{gl, "Push Hook", "", map[string]any{"ref": "refs/heads/main"}, ev("parley.forge.push", "ref", "refs/heads/main", nil)},
		{gl, "Tag Push Hook", "", map[string]any{"ref": "refs/tags/v1"}, ev("parley.forge.push", "ref", "refs/tags/v1", nil)},
	}
	for _, tc := range cases {
		red := forge.Reduce(tc.kind, tc.event, hookBody(tc.kind, tc.action, tc.extra), widgets)
		if red.Outcome != forge.OutcomeRelayed || len(red.Events) != 1 || !sameDraft(red.Events[0], tc.want) {
			t.Errorf("%s %s %v %s: outcome %q, events %+v; want relayed [%+v]", tc.kind, tc.event, tc.action, jsonOf(tc.extra), red.Outcome, red.Events, tc.want)
		}
	}
}

func TestReduce_AnswersAMissingOrMistypedRequiredFieldAsMalformed(t *testing.T) {
	t.Parallel()
	attrs := func(members map[string]any) map[string]any { return map[string]any{"object_attributes": members} }
	label := map[string]any{"name": "bug"}
	gh, gl := forge.KindGitHub, forge.KindGitLab
	cases := []struct {
		kind          forge.ForgeKind
		event, action string
		extra         map[string]any
	}{
		{gh, "issues", "opened", nil},
		{gh, "issues", "closed", map[string]any{"issue": map[string]any{"number": 0}}},
		{gh, "issues", "edited", map[string]any{"issue": map[string]any{"number": 1.5}}},
		{gh, "issues", "reopened", map[string]any{"issue": map[string]any{"number": "7"}}},
		{gh, "issues", "labeled", map[string]any{"issue": map[string]any{"number": 7}}},
		{gh, "issues", "labeled", map[string]any{"issue": map[string]any{"number": 7}, "label": map[string]any{"name": ""}}},
		{gh, "issues", "unlabeled", map[string]any{"issue": map[string]any{"number": 7}, "label": map[string]any{"name": 3}}},
		{gh, "issues", "labeled", map[string]any{"label": label}},
		{gh, "issue_comment", "created", map[string]any{"issue": map[string]any{"pull_request": map[string]any{}}}},
		{gh, "pull_request", "opened", map[string]any{"issue": map[string]any{"number": 7}}},
		{gh, "pull_request", "closed", map[string]any{"pull_request": map[string]any{"merged": true}}},
		{gh, "push", "", nil},
		{gh, "push", "", map[string]any{"ref": ""}},
		{gh, "push", "", map[string]any{"ref": 1}},
		{gl, "Issue Hook", "open", nil},
		{gl, "Issue Hook", "close", attrs(map[string]any{"iid": "12"})},
		{gl, "Issue Hook", "reopen", attrs(map[string]any{"iid": 0})},
		{gl, "Issue Hook", "update", map[string]any{"changes": map[string]any{"title": map[string]any{}}}},
		{gl, "Issue Hook", "update", map[string]any{"object_attributes": map[string]any{"iid": 12}, "changes": labelChanges(nil, []string{""})}},
		{gl, "Note Hook", "", map[string]any{"object_attributes": map[string]any{"noteable_type": "Issue"}}},
		{gl, "Note Hook", "", map[string]any{"object_attributes": map[string]any{"noteable_type": "Issue"}, "merge_request": map[string]any{"iid": 9}}},
		{gl, "Note Hook", "", map[string]any{"object_attributes": map[string]any{"noteable_type": "MergeRequest"}, "merge_request": map[string]any{"iid": "9"}}},
		{gl, "Merge Request Hook", "open", nil},
		{gl, "Merge Request Hook", "merge", attrs(map[string]any{"iid": 1.5})},
		{gl, "Merge Request Hook", "update", attrs(map[string]any{"oldrev": "abc"})},
		{gl, "Push Hook", "", nil},
		{gl, "Push Hook", "", map[string]any{"ref": ""}},
		{gl, "Tag Push Hook", "", map[string]any{"ref": 1}},
	}
	for _, tc := range cases {
		red := forge.Reduce(tc.kind, tc.event, hookBody(tc.kind, tc.action, tc.extra), widgets)
		if red.Outcome != forge.OutcomeMalformed || len(red.Events) != 0 {
			t.Errorf("%s %s %s %s: outcome %q with %d events; want malformed with none", tc.kind, tc.event, tc.action, jsonOf(tc.extra), red.Outcome, len(red.Events))
		}
	}
}

func TestReduce_IgnoresAnUnlistedEventOrAction(t *testing.T) {
	t.Parallel()
	// Every member a GitHub row requires, so that a payload with it lacks
	// nothing a row could read.
	everything := map[string]any{
		"issue":        map[string]any{"number": 7, "pull_request": map[string]any{"url": "https://x"}},
		"pull_request": map[string]any{"number": 7, "merged": true},
		"label":        map[string]any{"name": "bug"},
		"ref":          "refs/heads/main",
	}
	github := []struct {
		event  string
		action any
	}{
		{"ping", nil},
		{"issue_comment", "edited"},
		{"issue_comment", "deleted"},
		{"issues", "assigned"},
		{"issues", "deleted"},
		{"issues", "Opened"},
		{"issues", nil},
		{"Issues", "opened"},
		{"pull_request", "labeled"},
		{"pull_request", "edited"},
		{"pull_request_review", "submitted"},
		{"star", "created"},
		{"Push", nil},
	}
	for _, tc := range github {
		body := ghPayload(tc.action, "acme/widgets", everything)
		if red := forge.Reduce(forge.KindGitHub, tc.event, body, widgets); red.Outcome != forge.OutcomeIgnored || len(red.Events) != 0 {
			t.Errorf("github %s %v: outcome %q with %d events; want ignored with none", tc.event, tc.action, red.Outcome, len(red.Events))
		}
	}

	gitlab := []struct {
		event         string
		action, notes any
	}{
		{"Issue Hook", nil, nil},
		{"Issue Hook", "Open", nil},
		{"Issue Hook", "opened", nil},
		{"issue hook", "open", nil},
		{"Merge Request Hook", "approved", nil},
		{"Merge Request Hook", "unapproved", nil},
		{"Note Hook", nil, "Commit"},
		{"Note Hook", "create", "Snippet"},
		{"Note Hook", nil, "issue"},
		{"Note Hook", nil, nil},
		{"Note Hook", nil, 1},
		{"Pipeline Hook", nil, nil},
		{"Job Hook", nil, nil},
		{"Wiki Page Hook", "create", nil},
		{"push hook", nil, nil},
	}
	for _, tc := range gitlab {
		oa := map[string]any{"iid": 9, "oldrev": "abc"}
		if tc.notes != nil {
			oa["noteable_type"] = tc.notes
		}
		body := glPayload(tc.action, "acme/widgets", map[string]any{"object_attributes": oa,
			"issue": map[string]any{"iid": 5}, "merge_request": map[string]any{"iid": 9}, "ref": "refs/heads/main"})
		if red := forge.Reduce(forge.KindGitLab, tc.event, body, widgets); red.Outcome != forge.OutcomeIgnored || len(red.Events) != 0 {
			t.Errorf("gitlab %s %v %v: outcome %q with %d events; want ignored with none", tc.event, tc.action, tc.notes, red.Outcome, len(red.Events))
		}
	}
}

func TestReduce_RelaysAGitLabIssueUpdateAsEditedThenUnlabeledThenLabeled(t *testing.T) {
	t.Parallel()
	update := func(changes map[string]any) map[string]any {
		return map[string]any{"object_attributes": map[string]any{"iid": 12}, "changes": changes}
	}
	edited := forge.HookEvent{Type: "parley.forge.issue.edited", ResourceType: "issue", ResourceID: "12"}
	labels := func(kind string, titles ...string) []forge.HookEvent {
		out := make([]forge.HookEvent, 0, len(titles))
		for _, title := range titles {
			out = append(out, forge.HookEvent{Type: "parley.forge.issue." + kind, ResourceType: "issue", ResourceID: "12",
				Metadata: map[string]any{"label": title}})
		}
		return out
	}
	cases := []struct {
		name    string
		changes map[string]any
		want    []forge.HookEvent
	}{
		{"title and labels", overlay(labelChanges([]string{"b", "a"}, []string{"a", "d", "c"}), map[string]any{"title": map[string]any{"previous": "x", "current": "y"}}),
			append(append([]forge.HookEvent{edited}, labels("unlabeled", "b")...), labels("labeled", "c", "d")...)},
		{"description only", map[string]any{"description": map[string]any{"previous": "x", "current": "y"}}, []forge.HookEvent{edited}},
		{"titles ordered by their bytes", labelChanges([]string{"b", "B", "é", "a"}, []string{"z", "Z"}),
			append(labels("unlabeled", "B", "a", "b", "é"), labels("labeled", "Z", "z")...)},
		{"80 removed and 80 added", labelChanges(numberedTitles("p", 80), numberedTitles("c", 80)),
			append(labels("unlabeled", numberedTitles("p", 80)...), labels("labeled", numberedTitles("c", 80)[:20]...)...)},
		{"title and 150 added", overlay(labelChanges(nil, numberedTitles("c", 150)), map[string]any{"title": map[string]any{}}),
			append([]forge.HookEvent{edited}, labels("labeled", numberedTitles("c", 150)[:100]...)...)},
	}
	for _, tc := range cases {
		red := forge.Reduce(forge.KindGitLab, "Issue Hook", glPayload("update", "acme/widgets", update(tc.changes)), widgets)
		if red.Outcome != forge.OutcomeRelayed || !sameDrafts(red.Events, tc.want) {
			t.Errorf("%s: outcome %q, events %v; want relayed %v", tc.name, red.Outcome, described(red.Events), described(tc.want))
		}
	}
}

func TestReduce_IgnoresAnUpdateWithoutARelayedChange(t *testing.T) {
	t.Parallel()
	cases := []struct {
		event string
		extra map[string]any
	}{
		{"Issue Hook", map[string]any{"object_attributes": map[string]any{"iid": 12}, "changes": labelChanges([]string{"a"}, []string{"a"})}},
		{"Issue Hook", map[string]any{"object_attributes": map[string]any{"iid": 12}, "changes": map[string]any{}}},
		{"Issue Hook", map[string]any{"object_attributes": map[string]any{"iid": 12}, "changes": map[string]any{"updated_at": map[string]any{"current": "2026-11-18"}}}},
		{"Merge Request Hook", map[string]any{"object_attributes": map[string]any{"iid": 9}}},
		{"Issue Hook", map[string]any{"object_attributes": map[string]any{"iid": 12}, "changes": map[string]any{"title": nil}}},
		{"Issue Hook", map[string]any{"object_attributes": map[string]any{"iid": 12}, "changes": map[string]any{"description": nil}}},
		{"Merge Request Hook", map[string]any{}},
	}
	for _, tc := range cases {
		body := glPayload("update", "acme/widgets", tc.extra)
		if red := forge.Reduce(forge.KindGitLab, tc.event, body, widgets); red.Outcome != forge.OutcomeIgnored || len(red.Events) != 0 {
			t.Errorf("%s update %s: outcome %q with %d events; want ignored with none", tc.event, jsonOf(tc.extra), red.Outcome, len(red.Events))
		}
	}
}

func TestReduce_DropsAnEventTheHubHasNoNameFor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		events  []issuex.Event
		outcome forge.Outcome
		types   []string
	}{
		{"a named and an unnamed issue action", []issuex.Event{tfIssue("opened"), tfIssue("pinned")},
			forge.OutcomeRelayed, []string{"parley.forge.issue.opened"}},
		{"an unnamed issue action alone", []issuex.Event{tfIssue("pinned")}, forge.OutcomeIgnored, nil},
		{"an unnamed comment action before a named one",
			[]issuex.Event{{Kind: issuex.EventComment, Action: "edited", Number: 7}, {Kind: issuex.EventComment, Action: "created", Number: 7}},
			forge.OutcomeRelayed, []string{"parley.forge.comment.created"}},
		{"an unnamed kind", []issuex.Event{{Kind: "wiki", Action: "created", Number: 7}}, forge.OutcomeIgnored, nil},
		{"a push with an action", []issuex.Event{{Kind: issuex.EventPush, Action: "forced", Ref: "refs/heads/main"}}, forge.OutcomeIgnored, nil},
	}
	for _, tc := range cases {
		red := forge.Reduce(testForge, "issue", forgetest.TestForgePayload("acme/widgets", "kim", tc.events...), widgets)
		got := make([]string, 0, len(red.Events))
		for _, e := range red.Events {
			got = append(got, e.Type)
		}
		if red.Outcome != tc.outcome || strings.Join(got, " ") != strings.Join(tc.types, " ") {
			t.Errorf("%s: outcome %q with events %v; want %q with %v", tc.name, red.Outcome, got, tc.outcome, tc.types)
		}
	}
}
