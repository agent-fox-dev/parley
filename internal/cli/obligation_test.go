package cli

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// obligationsOf7 is the path of the obligations of change 7 of w1, as sent.
const obligationsOf7 = "/api/v1/workspaces/w1/changes/7/obligations"

// obligationHub answers the routes of the obligations of change 7 of w1.
func obligationHub(t *testing.T) *stubHub {
	t.Helper()
	return newStubHub(t).
		answer(http.MethodGet, obligationsOf7, http.StatusOK, hubAnswer).
		answer(http.MethodPut, obligationsOf7+"/k", http.StatusCreated, hubAnswer).
		answer(http.MethodPost, obligationsOf7+"/k/answer", http.StatusOK, hubAnswer).
		answer(http.MethodPost, obligationsOf7+"/k/confirm", http.StatusOK, hubAnswer).
		answer(http.MethodPost, obligationsOf7+"/k/dismiss", http.StatusOK, hubAnswer)
}

func TestObligation_CommandsSendTheRouteWithTheMembersAndParametersTheirFlagsName(t *testing.T) {
	t.Parallel()
	hub := obligationHub(t)
	for _, tt := range []struct {
		args         []string
		method, path string
		query        url.Values
		body         string
	}{
		{[]string{"list", "w1", "7"}, http.MethodGet, "", nil, ""},
		{[]string{"list", "w1", "7", "--state", "open", "--state", "answered", "--due"}, http.MethodGet, "", url.Values{"state": {"open", "answered"}, "due": {"true"}}, ""},
		{[]string{"report", "w1", "7", "k", "--instruction", "do it"}, http.MethodPut, "/k", nil, `{"instruction":"do it"}`},
		{[]string{"report", "w1", "7", "k", "--instruction", "do it", "--from", "12", "--path", "a/**", "--path", "b,c", "--reopen"}, http.MethodPut, "/k", nil,
			`{"instruction":"do it","from":12,"paths":["a/**","b,c"],"reopen":true}`},
		{[]string{"answer", "w1", "7", "k", "--comment", "done"}, http.MethodPost, "/k/answer", nil, `{"comment":"done"}`},
		{[]string{"confirm", "w1", "7", "k"}, http.MethodPost, "/k/confirm", nil, ""},
		{[]string{"dismiss", "w1", "7", "k", "--reason", "no"}, http.MethodPost, "/k/dismiss", nil, `{"reason":"no"}`},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			code, stdout, stderr, sent := runOnHub(t, hub, slices.Concat([]string{"obligation"}, tt.args)...)

			wantResult(t, code, stdout, stderr, hubAnswer)
			got := wantOnlyRequest(t, sent, tt.method, obligationsOf7+tt.path)
			wantQuery(t, got.query, tt.query)
			if tt.body != "" {
				wantJSONBody(t, got.body, tt.body)
			} else if got.body != "" {
				t.Errorf("body = %q, want none", got.body)
			}
		})
	}
}

func TestObligation_RefusesABadCommandLineBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	hub := obligationHub(t)
	for _, tt := range []struct {
		args []string
		// says is what the message names.
		says string
	}{
		{[]string{"report", "w1", "7", "k"}, "instruction"},
		{[]string{"report", "w1", "7", "k", "--instruction", ""}, "--instruction"},
		{[]string{"report", "w1", "7", "k", "--instruction", "i", "--from", "0"}, "--from"},
		{[]string{"report", "w1", "7", "k", "--instruction", "i", "--from", "main"}, "--from"},
		{[]string{"report", "w1", "7", "k", "--instruction", "i", "--from", ""}, "--from"},
		{[]string{"answer", "w1", "7", "k"}, "comment"},
		{[]string{"answer", "w1", "7", "k", "--comment", ""}, "--comment"},
		{[]string{"dismiss", "w1", "7", "k"}, "reason"},
		{[]string{"dismiss", "w1", "7", "k", "--reason", ""}, "--reason"},
		{[]string{"list", "w1", "7", "--state", "done"}, "--state"},
		{[]string{"list", "w1", "7", "--state", ""}, "--state"},
		{[]string{"list", "w1", "x"}, "positive integer"},
		{[]string{"confirm", "w1", "7"}, "key"},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			code, stdout, stderr, sent := runOnHub(t, hub, slices.Concat([]string{"obligation"}, tt.args)...)

			wantClientFailure(t, code, stdout, stderr, "usage_error")
			if !strings.Contains(stderr, tt.says) {
				t.Errorf("stderr = %q, want it to name %s", stderr, tt.says)
			}
			if len(sent) != 0 {
				t.Errorf("the hub got %v, want no request", sent)
			}
		})
	}
}
