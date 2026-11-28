package cli

import (
	"net/http"
	"strings"
	"testing"
)

// The test sets environment variables, so it must not run in parallel.
func TestAgentCommands_SendOneRequestAndPrintTheAnswer(t *testing.T) {
	tests := []struct {
		args []string
		want sentRequest
	}{
		{[]string{"agent", "create", "sec-review"}, sentRequest{method: http.MethodPost, rawPath: "/api/v1/user/agents",
			body: `{"username":"sec-review"}`}},
		{[]string{"agent", "create", "sec-review", "--full-name", "Security review"}, sentRequest{method: http.MethodPost, rawPath: "/api/v1/user/agents",
			body: `{"username":"sec-review","full_name":"Security review"}`}},
		{[]string{"agent", "create", "sec-review", "--full-name", ""}, sentRequest{method: http.MethodPost, rawPath: "/api/v1/user/agents",
			body: `{"username":"sec-review","full_name":""}`}},
		{[]string{"agent", "list"}, sentRequest{method: http.MethodGet, rawPath: "/api/v1/user/agents"}},
		{[]string{"agent", "show", "sec-review"}, sentRequest{method: http.MethodGet, rawPath: "/api/v1/user/agents/sec-review"}},
		{[]string{"agent", "show", "a/b"}, sentRequest{method: http.MethodGet, rawPath: "/api/v1/user/agents/a%2Fb"}},
		{[]string{"agent", "delete", "sec-review"}, sentRequest{method: http.MethodDelete, rawPath: "/api/v1/user/agents/sec-review"}},
		{[]string{"agent", "token", "list", "sec-review"}, sentRequest{method: http.MethodGet, rawPath: "/api/v1/user/agents/sec-review/tokens"}},
		{[]string{"agent", "token", "list", "a/b"}, sentRequest{method: http.MethodGet, rawPath: "/api/v1/user/agents/a%2Fb/tokens"}},
		{[]string{"agent", "token", "revoke", "sec-review", "k3x9q2mz"}, sentRequest{method: http.MethodDelete, rawPath: "/api/v1/user/agents/sec-review/tokens/k3x9q2mz"}},
		{[]string{"agent", "token", "revoke", "a/b", "k?1"}, sentRequest{method: http.MethodDelete, rawPath: "/api/v1/user/agents/a%2Fb/tokens/k%3F1"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			wantSends(t, tt.args, tt.want)
		})
	}
}

// The test sets environment variables, so it must not run in parallel.
func TestAgentTokenCreate_SendsTheTokenAndWarnsItsValueIsShownOnce(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		rawPath, body string
	}{
		{"with every flag",
			[]string{"sec-review", "--name", "ci", "--permissions", "git:read,changes:approve", "--paths", "docs/**,src/*.go", "--paths", "README.md", "--expires", "30"},
			"/api/v1/user/agents/sec-review/tokens",
			`{"name":"ci","permissions":["git:read","changes:approve"],"paths":["docs/**","src/*.go","README.md"],"expires":30}`},
		{"without --paths and --expires",
			[]string{"sec-review", "--name", "ci", "--permissions", "git:read"},
			"/api/v1/user/agents/sec-review/tokens",
			`{"name":"ci","permissions":["git:read"],"expires":90}`},
		{"of an agent whose username holds a slash",
			[]string{"a/b", "--name", "ci", "--permissions", "git:read"},
			"/api/v1/user/agents/a%2Fb/tokens",
			`{"name":"ci","permissions":["git:read"],"expires":90}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := newStubHub(t).answer(http.MethodPost, strings.ReplaceAll(tt.rawPath, "%2F", "/"), http.StatusCreated, mintedToken)

			code, stdout, stderr := runAgainst(t, hub, append([]string{"agent", "token", "create"}, tt.args...)...)

			if code != 0 {
				t.Errorf("exit status = %d, want 0 (stderr %q)", code, stderr)
			}
			if want := indented(t, mintedToken); stdout != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
			if !strings.Contains(stderr, showOnceWarning) {
				t.Errorf("stderr = %q, want the show-once warning", stderr)
			}
			sent := hub.recorded()
			if len(sent) != 1 {
				t.Fatalf("the hub got %d requests, want 1", len(sent))
			}
			if sent[0].method != http.MethodPost || sent[0].rawPath != tt.rawPath {
				t.Errorf("sent %s %s, want POST %s", sent[0].method, sent[0].rawPath, tt.rawPath)
			}
			if auth := sent[0].header.Get("Authorization"); auth != "Bearer K" {
				t.Errorf("Authorization = %q, want %q", auth, "Bearer K")
			}
			if ct := sent[0].header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			wantJSONBody(t, sent[0].body, tt.body)
		})
	}
}

// The test sets environment variables, so it must not run in parallel.
func TestAgentCommands_RefuseABadCommandLineAndSendNothing(t *testing.T) {
	mint := []string{"agent", "token", "create", "rev"}
	tests := []struct {
		args []string
		// command is the command the usage error names, and mentions what
		// it says is wrong.
		command, mentions string
	}{
		{[]string{"agent", "create"}, "parley agent create", "<username>"},
		{[]string{"agent", "create", "a", "b"}, "parley agent create", `"b"`},
		{[]string{"agent", "list", "x"}, "parley agent list", `"x"`},
		{[]string{"agent", "show"}, "parley agent show", "<username>"},
		{[]string{"agent", "delete"}, "parley agent delete", "<username>"},
		{append(mint, "--name", "ci"), "parley agent token create", "--permissions"},
		{append(mint, "--permissions", "git:read"), "parley agent token create", "--name"},
		{[]string{"agent", "token", "create", "--name", "ci", "--permissions", "git:read"}, "parley agent token create", "<username>"},
		// A token of an agent is bound to no workspace, so the flag of
		// parley tokens create is unknown here.
		{append(mint, "--name", "ci", "--permissions", "git:read", "--workspace", "demo"), "unknown flag", "--workspace"},
		{[]string{"agent", "token", "list"}, "parley agent token list", "<username>"},
		{[]string{"agent", "token", "revoke", "rev"}, "parley agent token revoke", "<token_id>"},
		{[]string{"agent", "token", "revoke", "rev", "k3x9q2mz", "x"}, "parley agent token revoke", `"x"`},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			hub := newStubHub(t)

			code, stdout, stderr := runAgainst(t, hub, tt.args...)

			message := wantClientFailure(t, code, stdout, stderr, usageErrorType)
			if !strings.Contains(message, tt.command) || !strings.Contains(message, tt.mentions) {
				t.Errorf("message = %q, want it to name %q and %s", message, tt.command, tt.mentions)
			}
			if n := len(hub.recorded()); n != 0 {
				t.Errorf("the hub got %d requests, want none", n)
			}
		})
	}
}
