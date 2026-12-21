package cli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/gitrepo/gitrepotest"
)

// forksPath is the route parley fork create posts to and parley fork list
// reads for the workspace demo, as sent.
const forksPath = "/api/v1/workspaces/demo/forks"

// forkCommand is parley fork sub followed by args.
func forkCommand(sub string, args ...string) []string {
	return append([]string{"fork", sub}, args...)
}

// The tests of this file set environment variables, so they must not run in
// parallel.

func TestForkCreate_FlagsToBody(t *testing.T) {
	const session = "6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b"
	tests := []struct {
		args          []string
		rawPath, body string
	}{
		{[]string{"demo"}, forksPath, `{}`},
		{
			[]string{"demo", "--name", "t1", "--ref", "release", "--ttl", "2h", "--purpose", "fix", "--session", session},
			forksPath, `{"name":"t1","ref":"release","ttl":"2h","purpose":"fix","session_id":"` + session + `"}`,
		},
		{[]string{"demo", "--no-auto-change"}, forksPath, `{"auto_change":false}`},
		{
			[]string{"demo", "--token-permissions", "git:read,git:write", "--token-paths", "src/**,docs/**"},
			forksPath, `{"token":{"permissions":["git:read","git:write"],"paths":["src/**","docs/**"]}}`,
		},
		{[]string{"demo", "--token-permissions", "git:read"}, forksPath, `{"token":{"permissions":["git:read"]}}`},
		{
			[]string{"demo", "--sandbox-profile", "default", "--", "make", "test"},
			forksPath, `{"sandbox":{"profile":"default","command":["make","test"]}}`,
		},
		{[]string{"demo", "--sandbox-profile", "default"}, forksPath, `{"sandbox":{"profile":"default"}}`},
		{[]string{"demo", "--name", ""}, forksPath, `{"name":""}`},
		{[]string{"a/b"}, "/api/v1/workspaces/a%2Fb/forks", `{}`},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			wantSends(t, forkCommand("create", tt.args...), sentRequest{http.MethodPost, tt.rawPath, "", tt.body})
		})
	}
}

func TestForkCreate_WarnsAboutSecret(t *testing.T) {
	const secret = "parley_pat_SECRET"
	withToken := `{"workspace":{"slug":"demo--t1"},"remote":null,"token":{"token_id":"k","token":"` + secret + `"}}`
	withoutToken := `{"workspace":{"slug":"demo--t1"},"remote":null}`
	tests := []struct {
		name, answer string
		args         []string
		warns        bool
	}{
		{"a token with its secret", withToken, []string{"demo", "--token-permissions", "git:read"}, true},
		{"no token", withoutToken, []string{"demo"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := newStubHub(t).answer(http.MethodPost, forksPath, http.StatusCreated, tt.answer)

			code, stdout, stderr := runAgainst(t, hub, forkCommand("create", tt.args...)...)

			if code != 0 {
				t.Errorf("exit status = %d, want 0 (stderr %q)", code, stderr)
			}
			if want := indented(t, tt.answer); stdout != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
			switch {
			case tt.warns && (stderr == "" || strings.Contains(stderr, secret)):
				t.Errorf("stderr = %q, want a warning without the secret", stderr)
			case !tt.warns && stderr != "":
				t.Errorf("stderr = %q, want it empty", stderr)
			}
		})
	}
}

func TestForkCreate_UsageErrors(t *testing.T) {
	tests := []struct {
		args []string
		// says is what the message must name.
		says string
	}{
		{[]string{"demo", "--token-paths", "src/**"}, "--token-permissions"},
		{[]string{"demo", "--", "make"}, "--sandbox-profile"},
		{[]string{}, "<parent>"},
		{[]string{"demo", "extra"}, `"extra"`},
		{[]string{"--sandbox-profile", "default", "--", "make"}, "<parent>"},
		{[]string{"demo", "extra", "--sandbox-profile", "default", "--", "make"}, `"extra"`},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			hub := newStubHub(t)

			code, stdout, stderr := runAgainst(t, hub, forkCommand("create", tt.args...)...)

			if message := wantClientFailure(t, code, stdout, stderr, "usage_error"); !strings.Contains(message, tt.says) {
				t.Errorf("message = %q, want it to name %s", message, tt.says)
			}
			if n := len(hub.recorded()); n != 0 {
				t.Errorf("the hub got %d requests, want none", n)
			}
		})
	}
}

func TestForkList_FlagsToQuery(t *testing.T) {
	const session = "6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b"
	tests := []struct {
		args           []string
		rawPath, query string
	}{
		{[]string{"demo"}, forksPath, ""},
		{[]string{"demo", "--mine"}, forksPath, "owner=me"},
		{[]string{"demo", "--session", session, "--limit", "10", "--cursor", "abc"}, forksPath, "cursor=abc&limit=10&session_id=" + session},
		{[]string{"a/b"}, "/api/v1/workspaces/a%2Fb/forks", ""},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			wantSends(t, forkCommand("list", tt.args...), sentRequest{http.MethodGet, tt.rawPath, tt.query, ""})
		})
	}

	t.Run("a refusal of the hub", func(t *testing.T) {
		hub := newStubHub(t)

		code, stdout, stderr := runAgainst(t, hub, forkCommand("list", "nope")...)

		if code != 1 || errorTypeOf([]byte(stderr)) != "not_found" || stdout != "" {
			t.Errorf("exit status %d, stdout %q, stderr %q; want 1, nothing and the hub's not_found", code, stdout, stderr)
		}
		if sent := hub.recorded(); len(sent) != 1 || sent[0].rawPath != "/api/v1/workspaces/nope/forks" {
			t.Errorf("the hub got %v, want one GET /api/v1/workspaces/nope/forks", sent)
		}
	})
}

func TestFork_WithoutACommandPrintsItsHelp(t *testing.T) {
	code, stdout, stderr := runCLI(t, "fork")

	if code != 0 || stderr != "" {
		t.Errorf("exit status %d, stderr %q; want 0 and nothing", code, stderr)
	}
	for _, sub := range []string{"create", "list", "extend", "delete"} {
		if !slices.ContainsFunc(nonEmptyLines(stdout), func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), sub+" ") }) {
			t.Errorf("stdout does not list %s:\n%s", sub, stdout)
		}
	}
}

// forkPath is the route parley fork extend and parley fork delete call for
// the fork demo--t1.
const forkPath = "/api/v1/workspaces/demo--t1"

func TestForkExtendDelete_SendTheRouteOnceAndPrintTheAnswer(t *testing.T) {
	fork := `{"slug": "demo--t1", "kind": "fork", "expires_at": "2026-11-16T10:00:00Z"}`
	tests := []struct {
		name            string
		args            []string
		method, rawPath string
		// body is the JSON document the request must carry, "" for none.
		body            string
		status          int
		answer, printed string
	}{
		{"extend", forkCommand("extend", "demo--t1", "--ttl", "2d"), http.MethodPatch, forkPath, `{"ttl":"2d"}`, http.StatusOK, fork, fork},
		{"extend with a ttl the hub judges", forkCommand("extend", "demo--t1", "--ttl", "soon"), http.MethodPatch, forkPath, `{"ttl":"soon"}`, http.StatusOK, fork, fork},
		{"delete", forkCommand("delete", "demo--t1"), http.MethodDelete, forkPath, "", http.StatusNoContent, "", `{"status":"deleted","slug":"demo--t1"}`},
		{
			"delete of a slug with a slash", forkCommand("delete", "a/b--t1"), http.MethodDelete, "/api/v1/workspaces/a%2Fb--t1", "",
			http.StatusNoContent, "", `{"status":"deleted","slug":"a/b--t1"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := url.PathUnescape(tt.rawPath)
			hub := newStubHub(t).answer(tt.method, path, tt.status, tt.answer)

			code, stdout, stderr := runAgainst(t, hub, tt.args...)

			if code != 0 || stderr != "" {
				t.Errorf("exit status = %d, stderr %q; want 0 and nothing", code, stderr)
			}
			if want := indented(t, tt.printed); stdout != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
			sent := hub.recorded()
			if len(sent) != 1 {
				t.Fatalf("the hub got %v, want one request", sent)
			}
			got := sent[0]
			if got.method != tt.method || got.rawPath != tt.rawPath || got.header.Get("Authorization") != "Bearer K" {
				t.Errorf("sent %s %s with Authorization %q, want %s %s and Bearer K", got.method, got.rawPath, got.header.Get("Authorization"), tt.method, tt.rawPath)
			}
			if tt.body == "" {
				if got.body != "" {
					t.Errorf("body = %q, want none", got.body)
				}
				return
			}
			wantJSONBody(t, got.body, tt.body)
		})
	}
}

func TestForkExtendCloneDelete_RefuseABadCommandLineBeforeAnyRequest(t *testing.T) {
	tests := []struct {
		args []string
		// says is what the message must name.
		says string
	}{
		{forkCommand("extend", "demo", "--ttl", "2d"), `"demo"`},
		{forkCommand("delete", "demo"), `"demo"`},
		{forkCommand("clone", "demo"), `"demo"`},
		{forkCommand("clone"), "<slug>"},
		{forkCommand("clone", "demo--t1", "dir", "more"), `"more"`},
		{forkCommand("extend", "--ttl", "2d"), "<slug>"},
		{forkCommand("delete"), "<slug>"},
		{forkCommand("delete", "demo--a", "demo--b"), `"demo--b"`},
		{forkCommand("extend", "demo--t1"), "--ttl"},
		{forkCommand("extend", "demo--t1", "--ttl", ""), "--ttl"},
		{forkCommand("delete", "demo--t1", "--confirm"), "--confirm"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			hub := newStubHub(t)

			code, stdout, stderr := runAgainst(t, hub, tt.args...)

			if message := wantClientFailure(t, code, stdout, stderr, "usage_error"); !strings.Contains(message, tt.says) {
				t.Errorf("message = %q, want it to name %s", message, tt.says)
			}
			if n := len(hub.recorded()); n != 0 {
				t.Errorf("the hub got %d requests, want none", n)
			}
		})
	}
}

func TestForkExtendDelete_PrintTheHubsRefusalAndFail(t *testing.T) {
	refusal := func(status int, typ string) string {
		return `{"error": {"code": ` + strconv.Itoa(status) + `, "message": "refused", "error_type": "` + typ + `"}}`
	}
	extend := forkCommand("extend", "demo--t1", "--ttl", "2d")
	tests := []struct {
		name   string
		args   []string
		method string
		status int
		typ    string
	}{
		{"extend of a fork whose parent is archived", extend, http.MethodPatch, http.StatusConflict, "parent_archived"},
		{"extend past the hub's limit", extend, http.MethodPatch, http.StatusBadRequest, "invalid_request"},
		{"delete of a fork that is gone", forkCommand("delete", "demo--t1"), http.MethodDelete, http.StatusNotFound, "not_found"},
		{"delete while the parent is busy", forkCommand("delete", "demo--t1"), http.MethodDelete, http.StatusConflict, "workspace_busy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer := refusal(tt.status, tt.typ)
			hub := newStubHub(t).answer(tt.method, forkPath, tt.status, answer)

			code, stdout, stderr := runAgainst(t, hub, tt.args...)

			if code != 1 || stdout != "" {
				t.Errorf("exit status %d, stdout %q; want 1 and nothing", code, stdout)
			}
			if want := indented(t, answer); stderr != want {
				t.Errorf("stderr = %q, want the hub's envelope %q", stderr, want)
			}
			if sent := hub.recorded(); len(sent) != 1 || sent[0].method != tt.method {
				t.Errorf("the hub got %v, want one %s", sent, tt.method)
			}
		})
	}
}

// userPath is the route of the caller's profile.
const userPath = "/api/v1/user"

// cloneHub is a stub hub that gives demo--t1 the git URL remote, null for
// "", and answers GET /user with profile.
func cloneHub(t *testing.T, remote, profile string) *stubHub {
	t.Helper()
	hubURL := "null"
	if remote != "" {
		hubURL = strconv.Quote(remote)
	}
	return newStubHub(t).
		answer(http.MethodGet, forkPath, http.StatusOK, `{"slug":"demo--t1","kind":"fork","hub_url":`+hubURL+`}`).
		answer(http.MethodGet, userPath, http.StatusOK, profile)
}

// localConfig is the value of key in the own configuration of the clone
// in dir, and whether it has one.
func localConfig(t *testing.T, dir, key string) (string, bool) {
	t.Helper()
	out, err := gitrepotest.Run(filepath.Join(dir, ".git"), "", "config", "--local", "--get", key)
	return strings.TrimSpace(out), err == nil
}

func TestForkClone_ClonesTheForkWithYourProfileAsItsAuthor(t *testing.T) {
	tests := []struct {
		name, profile string
		// author is the printed author; email "" is none.
		author, email string
	}{
		{"a full name and an e-mail address", `{"username":"ada","full_name":"Ada Lovelace","email":"ada@example.com"}`, "Ada Lovelace", "ada@example.com"},
		{"no full name", `{"username":"ada","full_name":"","email":"ada@example.com"}`, "ada", "ada@example.com"},
		{"an agent, which has no e-mail address", `{"username":"reviewer","full_name":"","email":""}`, "reviewer", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := filepath.Join(t.TempDir(), "demo--t1.git")
			gitrepotest.InitBare(t, remote, "main")
			head := gitrepotest.CommitOn(t, remote, "main", "", "Start", map[string]string{"a.txt": "a\n"})
			dir := filepath.Join(t.TempDir(), "work")
			hub := cloneHub(t, remote, tt.profile)

			code, stdout, stderr := runAgainst(t, hub, forkCommand("clone", "demo--t1", dir)...)

			if code != 0 || stderr != "" {
				t.Fatalf("exit status = %d, stderr %q; want 0 and nothing", code, stderr)
			}
			email := "null"
			if tt.email != "" {
				email = strconv.Quote(tt.email)
			}
			want, _ := json.Marshal(map[string]any{"workspace": "demo--t1", "remote": remote, "directory": dir,
				"author": map[string]any{"name": tt.author, "email": json.RawMessage(email)}})
			wantJSONBody(t, stdout, string(want))
			if got := strings.TrimSpace(gitrepotest.Git(t, filepath.Join(dir, ".git"), "rev-parse", "HEAD")); got != head {
				t.Errorf("the clone is at %s, want the fork's main %s", got, head)
			}
			if name, _ := localConfig(t, dir, "user.name"); name != tt.author {
				t.Errorf("user.name = %q, want %q", name, tt.author)
			}
			if got, set := localConfig(t, dir, "user.email"); got != tt.email || set != (tt.email != "") {
				t.Errorf("user.email = %q (set %v), want %q", got, set, tt.email)
			}
		})
	}
}

func TestForkClone_ClonesIntoTheSlugByDefault(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "demo--t1.git")
	gitrepotest.InitBare(t, remote, "main")
	gitrepotest.CommitOn(t, remote, "main", "", "Start", map[string]string{"a.txt": "a\n"})
	t.Chdir(t.TempDir())
	hub := cloneHub(t, remote, `{"username":"ada","email":"ada@example.com"}`)

	code, _, stderr := runAgainst(t, hub, forkCommand("clone", "demo--t1")...)

	if code != 0 {
		t.Fatalf("exit status = %d, stderr %q; want 0", code, stderr)
	}
	if _, err := os.Stat(filepath.Join("demo--t1", "a.txt")); err != nil {
		t.Errorf("the clone is not in ./demo--t1: %v", err)
	}
}

func TestForkClone_FailsWithoutAClone(t *testing.T) {
	profile := `{"username":"ada","email":"ada@example.com"}`
	refused := `{"error":{"code":403,"message":"the credential lacks users:read","error_type":"insufficient_scope"}}`
	tests := []struct {
		name string
		hub  func(t *testing.T, remote string) *stubHub
		// code is the exit status; for 2, typ is the client error's type
		// and says what its message names.
		code      int
		typ, says string
	}{
		{"a hub without an external URL", func(t *testing.T, _ string) *stubHub { return cloneHub(t, "", profile) }, 2, "client_error", "external_url"},
		{"a fork the hub does not know", func(t *testing.T, _ string) *stubHub {
			return newStubHub(t).answer(http.MethodGet, userPath, http.StatusOK, profile)
		}, 1, "", ""},
		{"a credential that cannot read the profile", func(t *testing.T, remote string) *stubHub {
			return cloneHub(t, remote, "").answer(http.MethodGet, userPath, http.StatusForbidden, refused)
		}, 1, "", ""},
		{"a remote git cannot clone", func(t *testing.T, remote string) *stubHub {
			return cloneHub(t, remote+"-missing", profile)
		}, 2, "client_error", "git clone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := filepath.Join(t.TempDir(), "demo--t1.git")
			gitrepotest.InitBare(t, remote, "main")
			dir := filepath.Join(t.TempDir(), "work")

			code, stdout, stderr := runAgainst(t, tt.hub(t, remote), forkCommand("clone", "demo--t1", dir)...)

			if tt.code == 2 {
				if message := wantClientFailure(t, code, stdout, stderr, tt.typ); !strings.Contains(message, tt.says) {
					t.Errorf("message = %q, want it to name %s", message, tt.says)
				}
			} else if code != tt.code || stdout != "" {
				t.Errorf("exit status %d, stdout %q; want %d and nothing", code, stdout, tt.code)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("the directory %s is there (%v), want none", dir, err)
			}
		})
	}
}
