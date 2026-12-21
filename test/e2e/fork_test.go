package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/parley/internal/cli"
	"github.com/agent-fox-dev/parley/internal/fork"
	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
	"github.com/agent-fox-dev/parley/internal/hub"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/spawn"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// forkHub is a workspace hub holding demo, cloned by its workers from an
// origin whose main has three commits, in the organization acme of the
// developer and of a second member, who has an API key. Its fork sweep runs
// one pass at the start and then one at each tick the test sends on ticks.
type forkHub struct {
	*workspaceHub
	comp      *hub.Composition
	member    string
	memberKey string
	ticks     chan time.Time
}

// startForkHub starts the hub and creates demo, and each of more, as the
// developer in acme, waiting until the hub has cloned them.
func startForkHub(t *testing.T, more ...string) *forkHub {
	t.Helper()
	return startForkHubAt(t, nil, more...)
}

// startForkHubAt is startForkHub with now as the hub's clock, nil for
// time.Now.
func startForkHubAt(t *testing.T, now func() time.Time, more ...string) *forkHub {
	t.Helper()
	return startForkHubWith(t, now, nil, more...)
}

// startForkHubWith is startForkHubAt with compose, when not nil, run on the
// hub's composition after the harness's own changes.
func startForkHubWith(t *testing.T, now func() time.Time, compose func(*hub.Composition), more ...string) *forkHub {
	t.Helper()
	return startForkHubExtra(t, now, hubExtra{}, compose, more...)
}

// startForkHubExtra is startForkHubWith with extra.
func startForkHubExtra(t *testing.T, now func() time.Time, extra hubExtra, compose func(*hub.Composition), more ...string) *forkHub {
	t.Helper()
	origin := newOrigin(t)
	h := &forkHub{ticks: make(chan time.Time)}
	h.workspaceHub = startWorkspaceHubExtra(t, origin, "demo", now, extra, func(c *hub.Composition) {
		h.comp = c
		c.AdjustForks(func(d *fork.Deps) {
			d.SweepTicks = func() (<-chan time.Time, func()) { return h.ticks, func() {} }
		})
		if compose != nil {
			compose(c)
		}
	})
	acme := h.CreateOrg(t, "acme")
	h.member = h.CreateUser(t, "member")
	h.memberKey = h.IssueKey(t, h.member)
	h.AddMember(t, acme, h.user)
	h.AddMember(t, acme, h.member)
	for _, slug := range append([]string{"demo"}, more...) {
		if status, body := h.Call(t, http.MethodPost, "/api/v1/workspaces", h.key,
			map[string]any{"slug": slug, "git_url": origin.URL(), "org_id": "acme"}); status != http.StatusCreated {
			t.Fatalf("create %s = %d %s, want 201", slug, status, body)
		}
		h.waitStatus(t, slug, workspace.StatusReady)
	}
	return h
}

// runAs runs parley against the hub with credential.
func (h *forkHub) runAs(t *testing.T, credential string, args ...string) ran {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), append([]string{"--endpoint-url", h.URL(""), "--api-key", credential}, args...), &stdout, &stderr)
	return ran{code, stdout.String(), stderr.String()}
}

// repo is the directory of the hub's repository of the workspace slug.
func (h *forkHub) repo(slug string) string { return h.comp.Workspaces().RepoPath(slug) }

// objectCounts are the loose objects and the packed ones of the repository
// dir.
func objectCounts(t *testing.T, dir string) (loose, packed string) {
	t.Helper()
	counts := gitrepotest.ObjectCounts(t, dir)
	return counts["count"], counts["in-pack"]
}

// str is the string at the path of members in the JSON object v.
func str(v map[string]any, members ...string) string {
	for _, m := range members[:len(members)-1] {
		v, _ = v[m].(map[string]any)
	}
	s, _ := v[members[len(members)-1]].(string)
	return s
}

func TestForkWithTokenEndToEnd(t *testing.T) {
	parallel(t)
	h := startForkHub(t, "other")
	agent, agentKey := h.member, h.memberKey
	parentDir := h.repo("demo")
	parentRefs := gitrepotest.Refs(t, parentDir, "")

	r := h.runAs(t, agentKey, "fork", "create", "demo", "--name", "task1", "--token-permissions", "git:read,git:write,workspaces:read")
	if r.code != 0 || r.stderr == "" {
		t.Fatalf("fork create exited %d with stderr %q, want 0 and the shown-once warning", r.code, r.stderr)
	}
	f := r.json(t)
	slug, secret, tokenID := str(f, "workspace", "slug"), str(f, "token", "token"), str(f, "token", "token_id")
	if slug != "demo--task1" || str(f, "workspace", "status") != "ready" || str(f, "workspace", "owner_id") != agent {
		t.Errorf("printed slug %q, status %q, owner %q; want demo--task1, ready, %s", slug, str(f, "workspace", "status"), str(f, "workspace", "owner_id"), agent)
	}
	if remote := str(f, "remote"); remote == "" || remote != str(f, "workspace", "hub_url") {
		t.Errorf("remote = %q, want the fork's hub_url %q", remote, str(f, "workspace", "hub_url"))
	}
	if secret == "" || strings.Contains(r.stderr, secret) {
		t.Fatalf("token %q printed, stderr %q; want a secret on stdout alone", secret, r.stderr)
	}

	for path, want := range map[string]int{"/api/v1/workspaces/" + slug: http.StatusOK, "/api/v1/workspaces/other": http.StatusNotFound} {
		if status, body := h.Call(t, http.MethodGet, path, secret, nil); status != want {
			t.Errorf("GET %s with the fork's token = %d %s, want %d", path, status, body, want)
		}
	}

	dir := h.repo(slug)
	if loose, packed := objectCounts(t, dir); loose != "0" || packed != "0" {
		t.Errorf("the fork's repository holds %s loose and %s packed objects, want none", loose, packed)
	}
	head := str(f, "workspace", "head_sha")
	if commits := strings.Fields(gitrepotest.Git(t, dir, "rev-list", head)); len(commits) != 3 {
		t.Errorf("the fork lists %d commits of %s, want the parent's 3", len(commits), head)
	}
	// A client holding the parent's main commits one changed file on top of
	// it and pushes the commit to the new branch work of the fork.
	gitrepotest.PushCommit(t, parentDir, dir, "work", "work\n")
	if loose, packed := objectCounts(t, dir); loose != "3" || packed != "0" {
		t.Errorf("after the push the fork holds %s loose and %s packed objects, want the pushed commit's 3 (commit, tree, blob)", loose, packed)
	}
	if got := gitrepotest.Refs(t, parentDir, ""); !maps.Equal(got, parentRefs) {
		t.Errorf("the parent's refs = %v, want them unchanged: %v", got, parentRefs)
	}

	events := h.events(t, "parley.workspace.fork", slug)
	if len(events) != 1 {
		t.Fatalf("fork events of %s = %d, want 1", slug, len(events))
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(events[0]), &meta); err != nil || str(meta, "token_id") != tokenID {
		t.Errorf("the fork event's metadata = %s, want token_id %q", events[0], tokenID)
	}

	list := h.must(t, "fork", "list", "demo")
	slugs, access := itemValues(t, list, "slug"), itemValues(t, list, "access")
	if i := slices.Index(slugs, any(slug)); i < 0 || access[i] != "owner" {
		t.Errorf("the developer's fork list has slugs %v with access %v, want %s with owner", slugs, access, slug)
	}
}

func TestMemberForkFollowsParent(t *testing.T) {
	parallel(t)
	h := startForkHub(t)
	ctx := context.Background()

	status, body := h.Call(t, http.MethodPost, "/api/v1/workspaces/demo/forks", h.memberKey, map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("the member's fork of demo = %d %s, want 201", status, body)
	}
	created := decoded(t, body)
	slug, old := str(created, "workspace", "slug"), str(created, "workspace", "fork_point", "sha")
	if str(created, "workspace", "owner_id") != h.member || str(created, "workspace", "access") != "owner" || str(created, "workspace", "org_slug") != "acme" {
		t.Errorf("the fork has owner %q, access %q, org %q; want %s, owner, acme",
			str(created, "workspace", "owner_id"), str(created, "workspace", "access"), str(created, "workspace", "org_slug"), h.member)
	}

	parentDir := h.repo("demo")
	moved := gitrepotest.Git(t, parentDir, "commit-tree", "main^{tree}", "-p", "main", "-m", "later")
	gitrepotest.Git(t, parentDir, "update-ref", "refs/heads/main", moved)

	status, body = h.Call(t, http.MethodGet, "/api/v1/workspaces/"+slug, h.memberKey, nil)
	w := decoded(t, body)
	if status != http.StatusOK || str(w, "head_sha") != moved || str(w, "fork_point", "sha") != old || old == moved {
		t.Errorf("GET %s = %d with head_sha %q, fork_point.sha %q; want 200, %s and %s", slug, status, str(w, "head_sha"), str(w, "fork_point", "sha"), moved, old)
	}

	refs, err := h.comp.Forks().Refs(ctx, slug)
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := refs.Branch("main"); !ok || !b.Tracking || b.SHA != moved {
		t.Errorf("the fork's main = %+v (found %v), want a tracking branch at %s", b, ok, moved)
	}
	err = h.comp.Forks().CheckBranchWrite(ctx, slug, "main")
	if refusal, ok := errors.AsType[*server.Error](err); !ok || refusal.Type() != "tracking_branch" {
		t.Errorf("a write check of the fork's main = %v, want tracking_branch", err)
	}

	status, body = h.Call(t, http.MethodPatch, "/api/v1/workspaces/demo", h.memberKey, map[string]any{"description": "x"})
	if status != http.StatusForbidden || str(decoded(t, body), "error", "error_type") != "forbidden" {
		t.Errorf("the member's update of demo = %d %s, want 403 forbidden", status, body)
	}
}

// startFrontedForkHub is startForkHub behind a reverse proxy whose URL is
// the hub's external_url, so that the git URLs the hub gives are ones a
// client reaches. The proxy listens before the hub starts, since the hub
// reads its external_url at the start. It returns the hub and the proxy's
// URL.
func startFrontedForkHub(t *testing.T) (*forkHub, string) {
	t.Helper()
	var to atomic.Pointer[httputil.ReverseProxy]
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { to.Load().ServeHTTP(w, r) }))
	t.Cleanup(front.Close)
	h := startForkHubExtra(t, nil, hubExtra{Server: "external_url = " + quote(front.URL)}, nil)
	target, err := url.Parse(h.URL(""))
	if err != nil {
		t.Fatal(err)
	}
	to.Store(httputil.NewSingleHostReverseProxy(target))
	return h, front.URL
}

// A developer clones a fork with parley fork clone and pushes from the
// clone with plain git: the clone authenticates through the helper the
// command set in it, and its commits carry the developer's profile, not
// whatever identity the machine's git configuration holds.
func TestForkClone_ADeveloperPushesFromTheCloneAsTheirProfile(t *testing.T) {
	parallel(t)
	h, front := startFrontedForkHub(t)
	if status, body := h.Call(t, http.MethodPost, "/api/v1/workspaces/demo/forks", h.key, map[string]any{"name": "t1"}); status != http.StatusCreated {
		t.Fatalf("create the fork = %d %s, want 201", status, body)
	}
	// No credential helper, no identity and no PATH entry for parley come
	// from anywhere but the clone.
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"PARLEY_CONFIG_DIR=" + t.TempDir(), "PARLEY_ENDPOINT_URL=" + front, "PARLEY_API_KEY=" + h.key,
	}
	dir := filepath.Join(t.TempDir(), "work")
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := spawn.Command(name, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s = %v: %s", filepath.Base(name), strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	var printed struct {
		Remote string `json:"remote"`
		Author struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"author"`
	}
	if out := run(credentialHelper(t), "fork", "clone", "demo--t1", dir); json.Unmarshal([]byte(out), &printed) != nil {
		t.Fatalf("parley fork clone printed %q, not one JSON object", out)
	}
	_, body := h.Call(t, http.MethodGet, "/api/v1/user", h.key, nil)
	profile := hubtest.Decode(t, body)
	if printed.Remote != front+"/git/acme/demo--t1.git" || printed.Author.Name != profile["username"] || printed.Author.Email != profile["email"] {
		t.Errorf("printed %+v, want the remote %s/git/acme/demo--t1.git and the author %v <%v>", printed, front, profile["username"], profile["email"])
	}

	run("git", "-C", dir, "switch", "--quiet", "-c", "feat")
	run("git", "-C", dir, "commit", "--quiet", "--allow-empty", "-m", "Add feat")
	run("git", "-C", dir, "push", "--quiet", "origin", "feat")
	want := printed.Author.Name + " <" + printed.Author.Email + ">"
	if got := gitrepotest.Git(t, h.repo("demo--t1"), "log", "-1", "--format=%an <%ae>", "refs/heads/feat"); got != want {
		t.Errorf("the pushed commit's author is %q, want %q", got, want)
	}
}
