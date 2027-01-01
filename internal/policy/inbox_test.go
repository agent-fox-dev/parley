package policy_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/identity"
)

// inboxPath is the route of what has a reason addressed to the caller.
const inboxPath = "/api/v1/user/inbox"

// inboxPolicy has one rule for each way a change waits, by directory.
const inboxPolicy = `{"rules": [
	{"name": "ci", "paths": ["ci/**"], "require": {"checks": ["ci"]}},
	{"name": "own", "paths": ["own/**"], "require": {"approvals": 1, "approvers": ["owner"]}},
	{"name": "member", "paths": ["member/**"], "require": {"approvals": 1, "approvers": ["member"]}},
	{"name": "named", "paths": ["named/**"], "require": {"approvals": 1, "approvers": ["user:mel"]}},
	{"name": "two", "paths": ["two/**"], "require": {"approvals": 2, "approvers": ["owner", "member"]}},
	{"name": "sec", "paths": ["sec/**"], "require": {"agents": ["sec"]}},
	{"name": "block", "paths": ["block/**"], "require": {"block": true}}
]}`

// ciAndOwner asks a check below ci and the owner's approval below own.
const ciAndOwner = `{"rules": [
	{"name": "ci", "paths": ["ci/**"], "require": {"checks": ["ci"]}},
	{"name": "own", "paths": ["own/**"], "require": {"approvals": 1, "approvers": ["owner"]}}
]}`

// inboxEntry is an entry of GET /user/inbox.
type inboxEntry struct {
	Workspace string           `json:"workspace"`
	Number    int64            `json:"number"`
	As        []string         `json:"as"`
	Who       string           `json:"who"`
	Now       bool             `json:"now"`
	Reasons   []map[string]any `json:"reasons"`
}

// String is the entry in one line: its workspace, roles, whether it is the
// caller's move now, and the kinds of its reasons.
func (e inboxEntry) String() string {
	when := "later"
	if e.Now {
		when = "now"
	}
	var kinds []string
	for _, r := range e.Reasons {
		kinds = append(kinds, r["kind"].(string))
	}
	return strings.Join([]string{e.Workspace, strings.Join(e.As, ","), when, strings.Join(kinds, ",")}, " ")
}

// inbox reads, with credential, the page of the inbox that query ("" for
// none) selects, and returns its entries and its next cursor, "" for none.
func (w *world) inbox(t *testing.T, credential, query string) ([]inboxEntry, string) {
	t.Helper()
	status, body := w.Call(t, http.MethodGet, inboxPath+"?"+query, credential, nil)
	var page struct {
		Items      []inboxEntry `json:"items"`
		NextCursor *string      `json:"next_cursor"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &page) != nil || page.Items == nil {
		t.Fatalf("GET %s?%s = %d %s, want 200 with a page", inboxPath, query, status, body)
	}
	if page.NextCursor == nil {
		return page.Items, ""
	}
	return page.Items, *page.NextCursor
}

// wantInbox reports an error unless the inbox of credential, narrowed by
// query, holds the changes of want, by number, each as its line.
func (w *world) wantInbox(t *testing.T, when, credential, query string, want map[int64]string) {
	t.Helper()
	entries, _ := w.inbox(t, credential, query)
	got := map[int64]string{}
	for _, e := range entries {
		got[e.Number] = e.String()
	}
	if len(entries) != len(want) || !reflect.DeepEqual(got, want) {
		t.Errorf("%s, the inbox (%s) is %v, want %v", when, query, got, want)
	}
}

// byMel makes the change mel's, from their task fork of api.
func (w *world) byMel(in *change.OpenInput) {
	in.SourceWorkspace = "api--m1"
	in.Caller = change.Caller{UserID: w.mel, Username: "mel", Credential: change.Credential{Type: change.CredentialAPIKey, ID: "k2"}}
}

// openOn opens mel's change from a branch of their task fork of api, made on
// the commit head of the change below, and returns its number.
func (w *world) openOn(t *testing.T, branch, head string, below int64) int64 {
	t.Helper()
	fork := w.workspaces.RepoPath("api--m1")
	gitrepotest.Git(t, fork, "fetch", "-q", w.api, "+refs/heads/*:refs/parent/*")
	commit(t, fork, branch, head, map[string]string{branch + "/a.txt": branch + "\n"})
	return w.open(t, "api", branch, w.byMel, func(in *change.OpenInput) { in.DependsOn = &below }).Number
}

// openChecked opens a change of api that adds the file path, from a branch
// of its name, and waits until its mergeability is known.
func (w *world) openChecked(t *testing.T, path string, adjust ...func(*change.OpenInput)) int64 {
	t.Helper()
	n := w.openTouching(t, strings.ReplaceAll(path, "/", "-"), path, adjust...)
	w.checked(t, "api", n)
	return n
}

// landByAuthor sets land.by_author of api.
func (w *world) landByAuthor(t *testing.T, on bool) {
	t.Helper()
	body := map[string]any{"settings": map[string]any{"land.by_author": on}}
	if status, answer := w.Call(t, http.MethodPatch, "/api/v1/workspaces/api", w.danaKey, body); status != http.StatusOK {
		t.Fatalf("PATCH the settings of api = %d %s, want 200", status, answer)
	}
}

func TestInbox_AddressesEachReasonToWhoCanActOnIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, inboxPolicy)
	failed := w.openChecked(t, "ci/failed", w.byMel)
	w.report(t, failed, "ci", map[string]any{"status": "failed"})
	free := w.openChecked(t, "free", w.byMel)
	own := w.openChecked(t, "own/a", w.byMel)
	member := w.openChecked(t, "member/a")
	named := w.openChecked(t, "named/a")
	two := w.openChecked(t, "two/a")
	w.give(t, two, w.danaKey, approves)
	review := w.openChecked(t, "sec/a", w.byMel)
	blocked := w.openChecked(t, "block/a", w.byMel)
	// A check that has not reported comes before the person.
	later := w.openIn(t, "api", "api--m1", "later", map[string]string{"ci/l": "l\n", "own/l": "l\n"}, w.byMel)
	w.checked(t, "api", later)

	w.wantInbox(t, "for the member", w.melKey, "", map[int64]string{
		failed: "api author now check_failed", free: "api author now land",
		member: "api approver now approval", named: "api approver now approval", two: "api approver now approval"})
	dana := map[int64]string{
		own: "api approver now approval", member: "api approver now approval", blocked: "api owner now blocked", later: "api approver later approval"}
	w.wantInbox(t, "for the owner", w.danaKey, "", dana)
	w.wantInbox(t, "for the agent", sec, "", map[int64]string{review: "api reviewer now verdict"})
	w.wantInbox(t, "for who reads nothing", w.ozKey, "", map[int64]string{})

	w.landByAuthor(t, false)
	mine := w.openChecked(t, "mine")
	dana[free], dana[mine] = "api owner now land", "api author,owner now land"
	w.wantInbox(t, "with land.by_author off, for the owner", w.danaKey, "", dana)
	w.wantInbox(t, "with land.by_author off, for the author", w.melKey, "as=author", map[int64]string{failed: "api author now check_failed"})

	w.give(t, own, w.danaKey, approves)
	dana[own] = "api owner now land"
	w.wantInbox(t, "once the owner approved", w.danaKey, "", dana)

	w.remove(t, agentsPath("api", "sec"), w.danaKey)
	w.wantInbox(t, "once the agent is not assigned", sec, "", map[int64]string{})

	if status, body := w.Call(t, http.MethodPost, "/api/v1/workspaces/api/archive", w.danaKey, nil); status != http.StatusOK {
		t.Fatalf("archive api = %d %s, want 200", status, body)
	}
	w.wantInbox(t, "once the workspace is archived", w.danaKey, "", map[int64]string{})
}

func TestInbox_AddressesTheLandOfAStackToWhoMayLandAllOfIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	head := commit(t, w.api, "danas", w.base, map[string]string{"danas": "1\n"})
	danas := w.open(t, "api", "danas").Number
	mixed := w.openOn(t, "mixed", head, danas)
	head = commit(t, w.workspaces.RepoPath("api--m1"), "mels", w.base, map[string]string{"mels": "1\n"})
	mels := w.open(t, "api", "mels", w.byMel).Number
	onMels := w.openOn(t, "on-mels", head, mels)
	for _, n := range []int64{danas, mixed, mels, onMels} {
		w.checked(t, "api", n)
	}
	w.wantInbox(t, "for the author of a change on another's", w.melKey, "", map[int64]string{
		mels: "api author now land", onMels: "api author now land"})
	w.wantInbox(t, "for the owner", w.danaKey, "", map[int64]string{
		danas: "api author now land", mixed: "api owner now land"})
}

func TestInbox_KeepsAQuestionUntilAPersonWhoseApprovalCountsAnswersIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"rules": [{"name": "sec", "paths": ["sec/**"], "require": {"agents": ["sec"], "approvals": 1, "approvers": ["owner"]}}]}`)
	n := w.openChecked(t, "sec/a", w.byMel)
	id := w.ask(t, n, sec, "May it?")
	w.wantInbox(t, "for the owner", w.danaKey, "", map[int64]string{n: "api approver now approval,question"})
	w.give(t, n, w.danaKey, approves)
	w.wantInbox(t, "once the owner approved without an answer", w.danaKey, "", map[int64]string{n: "api approver now question"})
	w.wantInbox(t, "for the author, who may not answer", w.melKey, "", map[int64]string{})
	w.wantInbox(t, "for the agent that asked", sec, "", map[int64]string{})
	entries, _ := w.inbox(t, w.danaKey, "")
	want := map[string]any{"kind": "question", "who": "person", "agent": "sec", "approval_id": id, "question": "May it?",
		"approvers": []any{"owner"}, "rules": []any{"sec"}}
	if len(entries) != 1 || len(entries[0].Reasons) != 1 || !reflect.DeepEqual(entries[0].Reasons[0], want) {
		t.Errorf("the entries are %+v, want one with the reason %v", entries, want)
	}
	w.give(t, n, w.danaKey, answering(approves, id))
	w.wantInbox(t, "once it is answered", w.danaKey, "", map[int64]string{})
}

func TestInbox_KeepsAQuestionForTheApproversOfTheRulesThatStillWait(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, sec := w.agent(t, w.dana, "sec")
	w.putPolicy(t, `{"rules": [
  {"name": "mine", "paths": ["a/**"], "require": {"agents": ["sec"], "approvers": ["owner"]}},
  {"name": "theirs", "paths": ["b/**"], "require": {"agents": ["sec"], "approvers": ["user:mel"]}}]}`)
	n := w.openPushedFiles(t, "both", map[string]string{"a/x": "x", "b/x": "x"}).number
	w.checked(t, "api", n)
	id := w.ask(t, n, sec, "May it?")
	waits := map[int64]string{n: "api approver now question"}
	w.wantInbox(t, "for the owner before any answer", w.danaKey, "as=approver", waits)
	w.wantInbox(t, "for mel before any answer", w.melKey, "as=approver", waits)
	w.give(t, n, w.danaKey, answering(approves, id))
	w.wantInbox(t, "for the owner, who answered for their rule", w.danaKey, "as=approver", map[int64]string{})
	w.wantInbox(t, "for mel, whose rule still waits", w.melKey, "as=approver", waits)
}

func TestInbox_ShowsTheChangeWithItsReasons(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, ciAndOwner)
	commit(t, w.api, "work", w.base, map[string]string{"ci/a": "a\n", "own/a": "a\n"})
	n := w.open(t, "api", "work", func(in *change.OpenInput) { in.Title = new("Work") }).Number
	w.checked(t, "api", n)
	w.report(t, n, "ci", map[string]any{"status": "failed"})
	ch := w.answered(t, "api", n)
	want := map[string]any{
		"workspace": "api", "number": float64(n), "ref": ch["ref"], "title": "Work", "version": 1.0, "head_sha": ch["head_sha"],
		"author": ch["author"], "session_id": nil, "as": []any{"author", "approver"}, "who": "author", "now": true,
		"reasons": []any{
			map[string]any{"kind": "check_failed", "who": "author", "name": "ci", "rules": []any{"ci"}},
			map[string]any{"kind": "approval", "who": "person", "rule": "own", "missing": 1.0, "approvers": []any{"owner"}},
		},
	}
	if got := w.get(t, inboxPath, w.danaKey).json["items"]; !reflect.DeepEqual(got, []any{want}) {
		t.Errorf("the inbox is\n%v, want\n%v", got, []any{want})
	}
}

func TestInbox_KeepsWhatItsFiltersAskFor(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, ciAndOwner)
	w.putPolicyIn(t, "web", ciAndOwner)
	session := func(key, slug string) string {
		status, body := w.Call(t, http.MethodPost, "/api/v1/sessions", key, map[string]any{"workspace_slug": slug})
		var s struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(body, &s) != nil || s.ID == "" {
			t.Fatalf("POST /sessions = %d %s, want a session", status, body)
		}
		return s.ID
	}
	in := func(id string) func(*change.OpenInput) {
		return func(in *change.OpenInput) { in.SessionID = &id }
	}
	danas, mels := session(w.danaKey, "api"), session(w.melKey, "api--m1")
	// Dana's own change waits for the check and then for dana as the owner.
	commit(t, w.api, "both", w.base, map[string]string{"ci/a": "a\n", "own/a": "a\n"})
	both := w.open(t, "api", "both", in(danas)).Number
	w.checked(t, "api", both)
	w.report(t, both, "ci", map[string]any{"status": "failed"})
	later := w.openIn(t, "api", "api--m1", "later", map[string]string{"ci/l": "l\n", "own/l": "l\n"}, w.byMel, in(mels))
	w.checked(t, "api", later)
	web := w.openIn(t, "web", "web", "work", map[string]string{"own/w": "w\n"})
	w.checked(t, "web", web)

	lines := func(entries []inboxEntry) []string {
		out := []string{}
		for _, e := range entries {
			out = append(out, e.String())
		}
		return out
	}
	const (
		bothLine, laterLine, webLine = "api author,approver now check_failed,approval", "api approver later approval", "web approver now approval"
	)
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"", []string{bothLine, laterLine, webLine}},
		{"as=author", []string{"api author now check_failed"}},
		{"as=approver", []string{"api approver later approval", laterLine, webLine}},
		{"as=approver&as=author", []string{bothLine, laterLine, webLine}},
		{"as=reviewer", []string{}},
		{"workspace=web", []string{webLine}},
		{"session_id=" + mels, []string{laterLine}},
		{"now=true", []string{bothLine, webLine}},
		{"now=false", []string{bothLine, laterLine, webLine}},
		{"now=true&as=approver", []string{webLine}},
		{"now=true&workspace=api", []string{bothLine}},
	} {
		if got, _ := w.inbox(t, w.danaKey, tc.query); !slices.Equal(lines(got), tc.want) {
			t.Errorf("the inbox (%s) is %q, want %q", tc.query, lines(got), tc.want)
		}
	}

	_, hidden := w.Call(t, http.MethodGet, inboxPath+"?workspace=api", w.ozKey, nil)
	if _, missing := w.Call(t, http.MethodGet, inboxPath+"?workspace=nosuch", w.ozKey, nil); string(hidden) != string(missing) {
		t.Errorf("a workspace the caller cannot read is answered %s, one that does not exist %s", hidden, missing)
	}
}

func TestInbox_PagesFromTheOldestCurrentVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	type key struct {
		slug   string
		number int64
	}
	var want []key
	for i, slug := range []string{"web", "api", "web", "api", "api"} {
		n := w.openIn(t, slug, slug, string(rune('a'+i)), map[string]string{string(rune('a' + i)): "x\n"})
		w.checked(t, slug, n)
		want = append(want, key{slug, n})
	}
	// A new version makes the first change the last.
	head := commit(t, w.api, "b", "b", map[string]string{"b": "again\n"})
	w.record(t, "b", head, change.KindCommit, w.danaCaller())
	w.checked(t, "api", want[1].number)
	want = []key{want[0], want[2], want[3], want[4], want[1]}

	var got []key
	var sizes []int
	for cursor := ""; len(sizes) < 5; {
		page, next := w.inbox(t, w.danaKey, "limit=2"+cursor)
		sizes = append(sizes, len(page))
		for _, e := range page {
			got = append(got, key{e.Workspace, e.Number})
		}
		if next == "" {
			break
		}
		cursor = "&cursor=" + url.QueryEscape(next)
	}
	if !slices.Equal(got, want) || !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Errorf("the pages hold %v in sizes %v, want %v in 2, 2 and 1", got, sizes, want)
	}
}

func TestInbox_RefusesWhoHasNoInboxAndWhatItDoesNotTake(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for _, tc := range []struct {
		name, credential, query string
		status                  int
		errorType, message      string
	}{
		{"the admin token", w.Token, "", http.StatusForbidden, "forbidden", ""},
		{"a token that does not read changes", w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"git:read"}}), "",
			http.StatusForbidden, "insufficient_scope", ""},
		{"a limit of 0", w.danaKey, "limit=0", http.StatusBadRequest, "invalid_request", ""},
		{"an unknown cursor", w.danaKey, "cursor=x", http.StatusBadRequest, "invalid_request", ""},
		{"an unknown role", w.danaKey, "as=author&as=boss", http.StatusBadRequest, "invalid_request", "author, reviewer, approver, owner"},
		{"an unknown now", w.danaKey, "now=maybe", http.StatusBadRequest, "invalid_request", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := w.get(t, inboxPath+"?"+tc.query, tc.credential)
			e, _ := r.json["error"].(map[string]any)
			if message, _ := e["message"].(string); r.status != tc.status || r.errorType() != tc.errorType || !strings.Contains(message, tc.message) {
				t.Errorf("GET = %d %s, want %d %s naming %q", r.status, r.body, tc.status, tc.errorType, tc.message)
			}
		})
	}
}

func TestInbox_AnswersABoundTokenWhatItsBindingReaches(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.putPolicy(t, ciAndOwner)
	from := func(source string) func(*change.OpenInput) {
		return func(in *change.OpenInput) { in.SourceWorkspace = source }
	}
	api := map[int64]string{}
	var ofFork int64
	for _, source := range []string{"api", "api--f1", "api--m1"} {
		commit(t, w.workspaces.RepoPath(source), source, w.base, map[string]string{"ci/" + source: "x\n", "own/" + source: "x\n"})
		n := w.open(t, "api", source, from(source)).Number
		w.checked(t, "api", n)
		w.report(t, n, "ci", map[string]any{"status": "failed"})
		api[n] = "api author,approver now check_failed,approval"
		if source == "api--f1" {
			ofFork = n
		}
	}
	w.checked(t, "web", w.openIn(t, "web", "web", "work", map[string]string{"free": "x\n"}))

	bound := w.IssuePAT(t, identity.PATSpec{UserID: w.dana, Permissions: []string{"changes:read"}, Workspace: "api"})
	w.wantInbox(t, "bound to the repository", bound, "", api)
	w.wantInbox(t, "bound to the repository", bound, "workspace=web", map[int64]string{})
	fork := map[int64]string{ofFork: "api author now check_failed"}
	w.wantInbox(t, "bound to the fork", w.danaF1, "", fork)
	w.wantInbox(t, "bound to the fork", w.danaF1, "workspace=api", fork)
	w.wantInbox(t, "bound to the fork", w.danaF1, "as=approver", map[int64]string{})
	w.wantInbox(t, "bound to the fork", w.danaF1, "workspace=web", map[int64]string{})
}

func TestInbox_AddressesAnAnswerToWhoReportedTheObligation(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, rev := w.agent(t, w.dana, "rev")
	w.putPolicy(t, `{"default": {"obligations": "confirmed"}}`)
	agents, owners := w.openChecked(t, "agents", w.byMel), w.openChecked(t, "owners", w.byMel)
	report := func(number int64, credential string) {
		t.Helper()
		if r := w.send(t, http.MethodPut, obligationsPath(number)+"/k", credential, map[string]any{"instruction": "do it"}, nil); r.status != http.StatusCreated {
			t.Fatalf("report on %d = %d %s, want 201", number, r.status, r.body)
		}
	}
	report(agents, rev)
	report(owners, w.danaKey)
	w.wantInbox(t, "open, for the author", w.melKey, "", map[int64]string{agents: "api author now obligation", owners: "api author now obligation"})
	w.wantInbox(t, "open, for the owner", w.danaKey, "", map[int64]string{})
	w.wantInbox(t, "open, for the agent", rev, "", map[int64]string{})

	w.answers(t, agents, "k")
	w.answers(t, owners, "k")
	w.wantInbox(t, "answered, for the author", w.melKey, "", map[int64]string{})
	w.wantInbox(t, "answered, for the owner", w.danaKey, "", map[int64]string{owners: "api owner,reporter now obligation_confirm"})
	w.wantInbox(t, "answered, for the agent", rev, "as=reporter", map[int64]string{agents: "api reporter now obligation_confirm"})
	w.wantInbox(t, "answered, for the agent as a reviewer", rev, "as=reviewer", map[int64]string{})

	if r := w.send(t, http.MethodPost, obligationsPath(agents)+"/k/confirm", rev, nil, nil); r.status != http.StatusOK {
		t.Fatalf("confirm = %d %s, want 200", r.status, r.body)
	}
	w.wantInbox(t, "confirmed, for the agent", rev, "", map[int64]string{})
}
