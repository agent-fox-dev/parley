package cli

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// inboxPath is the route of what has a reason addressed to the caller.
const inboxPath = "/api/v1/user/inbox"

func TestInbox_SendsAParameterForEachFlagGiven(t *testing.T) {
	t.Parallel()
	hub := newStubHub(t).answer(http.MethodGet, inboxPath, http.StatusOK, hubAnswer)
	for _, tt := range []struct {
		args []string
		want url.Values
	}{
		{nil, nil},
		{
			[]string{"--as", "author", "--as", "owner", "--workspace", "demo", "--session", "s1", "--now", "--limit", "10", "--cursor", "abc"},
			url.Values{"as": {"author", "owner"}, "workspace": {"demo"}, "session_id": {"s1"}, "now": {"true"}, "limit": {"10"}, "cursor": {"abc"}},
		},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			code, stdout, stderr, sent := runOnHub(t, hub, slices.Concat([]string{"inbox"}, tt.args)...)

			wantResult(t, code, stdout, stderr, hubAnswer)
			wantQuery(t, wantOnlyRequest(t, sent, http.MethodGet, inboxPath).query, tt.want)
		})
	}
}

func TestInbox_RefusesABadCommandLineBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	hub := newStubHub(t).answer(http.MethodGet, inboxPath, http.StatusOK, hubAnswer)
	for _, tt := range []struct {
		args []string
		// says is what the message names.
		says string
	}{
		{[]string{"--as", "author", "--as", "boss"}, "author or reviewer or approver or owner or reporter"},
		{[]string{"demo"}, "inbox"},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			code, stdout, stderr, sent := runOnHub(t, hub, slices.Concat([]string{"inbox"}, tt.args)...)

			wantClientFailure(t, code, stdout, stderr, "usage_error")
			if !strings.Contains(stderr, tt.says) || len(sent) != 0 {
				t.Errorf("stderr = %s with %d requests sent, want it to name %q and none sent", stderr, len(sent), tt.says)
			}
		})
	}
}
