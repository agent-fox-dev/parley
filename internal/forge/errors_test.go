package forge_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/forge"
	"github.com/agent-fox-dev/parley/internal/forge/forgetest"
	"github.com/agent-fox-dev/parley/internal/hubtest"
	"github.com/agent-fox-dev/parley/internal/scrub"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// closedURL is an https URL on a loopback port nothing listens on.
func closedURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "https://" + addr
}

// notTLSURL is an https URL on a listener that answers every connection
// with bytes that are no TLS handshake, until the test ends.
func notTLSURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
			conn.Close()
		}
	}()
	return "https://" + l.Addr().String()
}

func TestMapError_BuildsTheMessageFromTheForgesAnswer(t *testing.T) {
	t.Parallel()
	answered := func(status int, body string) *issuex.Error {
		return &issuex.Error{Kind: issuex.KindStatus, Method: http.MethodGet, Path: "/x", Status: status, Body: []byte(body)}
	}
	cases := []struct {
		name           string
		err            error
		wantMessage    string // the whole message, or with a trailing * its prefix
		wantUnanswered bool   // the message describes a missing answer
	}{
		{"GitHub's message", answered(404, `{"message":"Not Found"}`), "the forge answered 404: Not Found", false},
		{"GitLab's message", answered(404, `{"message":"404 Project Not Found"}`),
			"the forge answered 404: 404 Project Not Found", false},
		{"GitLab's error", answered(400, `{"error":"state does not have a valid value"}`),
			"the forge answered 400: state does not have a valid value", false},
		{"a message that is no string", answered(400, `{"message": {"title": ["is too long"]}}`),
			`the forge answered 400: {"title":["is too long"]}`, false},
		{"an empty message beside an error", answered(400, `{"message":"","error":"invalid scope"}`),
			"the forge answered 400: invalid scope", false},
		{"an empty message alone", answered(400, `{"message":""}`), "the forge answered 400", false},
		{"a body that is no JSON", answered(500, "oops"), "the forge answered 500*", false},
		{"a wrapped failure", fmt.Errorf("read the issue: %w", answered(410, `{"message":"Gone"}`)),
			"the forge answered 410: Gone", false},
		{"no answer before the deadline", &issuex.Error{Kind: issuex.KindTimeout, Method: http.MethodGet, Path: "/x"},
			"the forge did not answer within the request's deadline", true},
		{"a connection refused", &issuex.Error{Kind: issuex.KindUnreachable, Method: http.MethodGet, Path: "/x"},
			"the forge could not be reached", true},
		{"a rate limit", &issuex.Error{Kind: issuex.KindRateLimited, Method: http.MethodGet, Path: "/x",
			Status: 429, Body: []byte(`{"message":"slow down"}`)}, "the forge answered 429: slow down", false},
	}
	for _, c := range cases {
		got, ok := forge.MapError(c.err, scrub.New(), "")
		if !ok {
			t.Errorf("%s: MapError found no forge failure", c.name)
			continue
		}
		switch prefix, isPrefix := strings.CutSuffix(c.wantMessage, "*"); {
		case c.wantUnanswered && strings.Contains(got.Message, "the forge answered"):
			t.Errorf("%s: message %q, want a description of the missing answer", c.name, got.Message)
		case isPrefix && !strings.HasPrefix(got.Message, prefix), !isPrefix && got.Message != c.wantMessage:
			t.Errorf("%s: message %q, want %q", c.name, got.Message, c.wantMessage)
		}
	}
}

func TestForgeRoute_AnswersAnErrorThatIsNoForgeFailureAsInternal(t *testing.T) {
	t.Parallel()
	const token = "s3cr3t-token-value"
	if e, ok := forge.MapError(errors.New("x"), scrub.New(), token); ok {
		t.Errorf("MapError mapped an error that is no forge failure to %+v", e)
	}
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "lost", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	w.putSecret(t, "lost", "GIT_PAT", token)

	status, body, sent := w.get(t, "lost", "/forge-probe?fail", w.Token)

	if e := errorOf(t, body); status != http.StatusInternalServerError || e.Type != "internal" || sent != 0 {
		t.Errorf("a probe that fails: %d %s after %d forge requests, want 500 internal after none", status, body, sent)
	}
	if logLine(w, "lost", errProbe.Error()) == "" {
		t.Errorf("the hub's log has no line with the slug and the cause:\n%s", w.Log.String())
	}
}

// refusingForge is a forge whose registration lists updating an issue but
// whose client refuses it at the call as issuex does an operation the forge
// does not support, registered once in the process by registerRefusingForge.
const refusingForge = "refusefrg"

var registerRefusingForge = sync.OnceFunc(func() {
	f := forgetest.Registration(refusingForge)
	build := f.New
	f.New = func(cfg issuex.Config) (issuex.Client, error) {
		c, err := build(cfg)
		return refusingUpdates{c}, err
	}
	issuex.Register(f)
})

// refusingUpdates is a client that refuses every issue update as
// unsupported, sending nothing.
type refusingUpdates struct{ issuex.Client }

func (refusingUpdates) UpdateIssue(context.Context, issuex.IssueRef, issuex.UpdateIssueRequest) (issuex.Issue, error) {
	return issuex.Issue{}, fmt.Errorf("update the issue: %w", issuex.ErrUnsupportedForge)
}

func TestForgeRoute_AnswersAnOperationIssuexRefusesAsUnsupported(t *testing.T) {
	t.Parallel()
	registerRefusingForge()
	w := newWorld(t)
	w.addWorkspace(t, workspace.Workspace{Slug: "refused", GitURL: new("https://github.com/acme/widgets.git"), Settings: w.github()})
	w.addWorkspace(t, workspace.Workspace{Slug: "rf", GitURL: new("https://code.example.com/acme/widgets.git"),
		Settings: settings(forge.SettingKind, refusingForge, forge.SettingAPIURL, w.fake.TestForgeURL())})
	for _, slug := range []string{"refused", "rf"} {
		w.putSecret(t, slug, "GIT_PAT", slug+"-token")
	}
	w.fake.AddIssue(tfRepo, forgetest.Issue{Number: 1, Title: "t", State: "open"})

	cases := []struct {
		name, slug, method, path, forge string
		body                            any
		// sent is how many requests reach the forge before the refusal,
		// and event the error_type of the write's event, "" for none.
		sent  int
		event string
	}{
		{"a read", "refused", http.MethodGet, "/forge-probe?unsupported", string(forge.KindGitHub), nil, 0, ""},
		{"a write refused before anything was sent", "rf", http.MethodPost, "/issues/1/close", refusingForge, nil, 0, ""},
		{"a write refused after its comment was sent", "rf", http.MethodPost, "/issues/1/close", refusingForge,
			map[string]any{"comment": "done"}, 1, forge.ErrorTypeUnsupported},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := w.rec.count()
			status, body, sent := w.send(t, c.method, c.slug, c.path, w.Token, c.body)
			if e := errorOf(t, body); status != http.StatusUnprocessableEntity || e.Type != forge.ErrorTypeUnsupported ||
				!strings.Contains(e.Message, c.forge) || sent != c.sent {
				t.Errorf("%s %s%s = %d %s after %d forge requests, want 422 %s naming %s after %d",
					c.method, c.slug, c.path, status, body, sent, forge.ErrorTypeUnsupported, c.forge, c.sent)
			}
			events := w.rec.since(n)
			switch {
			case c.event == "" && len(events) != 0:
				t.Errorf("%s %s%s recorded %d events, want none", c.method, c.slug, c.path, len(events))
			case c.event != "" && (len(events) != 1 || events[0].meta(t)["error_type"] != c.event):
				t.Errorf("%s %s%s recorded %v, want one event with error_type %s", c.method, c.slug, c.path, events, c.event)
			}
		})
	}
}

func TestForgeRoute_AnswersAForgeFailureAsItsHubError(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	other := forgetest.New(t)
	apiURLs := map[string]string{
		"gh": w.fake.GitHubURL(), "gl": w.fake.GitLabURL(),
		"closed": closedURL(t) + "/github", "nxdomain": "https://forge.invalid/github", "nottls": notTLSURL(t) + "/github",
	}
	for slug, apiURL := range apiURLs {
		w.addWorkspace(t, workspace.Workspace{Slug: slug, GitURL: new("https://github.com/acme/widgets.git"),
			Settings: settings(forge.SettingAPIURL, apiURL)})
	}
	padded := func(object string, size int) string { return object + strings.Repeat(" ", size-len(object)) }
	type row struct {
		name, slug, path string
		answers          []forgetest.Answer
		status           int
		errorType        string // "" for a success
		sent             int    // the requests the fake receives; 0 for any
		unanswered       bool   // no forge answered
	}
	var rows []row
	for _, slug := range []string{"gh", "gl"} {
		for _, s := range []struct {
			forge, status int
			errorType     string
		}{
			{404, 404, forge.ErrorTypeNotFound},
			{401, 502, forge.ErrorTypeUnauthenticated},
			{403, 502, forge.ErrorTypeForbidden},
			{400, 422, forge.ErrorTypeRejected},
			{410, 422, forge.ErrorTypeRejected},
			{422, 422, forge.ErrorTypeRejected},
			{500, 502, forge.ErrorTypeError},
			{503, 502, forge.ErrorTypeError},
		} {
			rows = append(rows, row{fmt.Sprintf("%s answers %d", slug, s.forge), slug, commentsPath,
				[]forgetest.Answer{{Status: s.forge, Body: `{"message":"no"}`}}, s.status, s.errorType, 1, false})
		}
	}
	rows = append(rows,
		row{"nothing listens on the port", "closed", repositoryPath, nil, 502, forge.ErrorTypeUnreachable, 0, true},
		row{"the host name does not resolve", "nxdomain", repositoryPath, nil, 502, forge.ErrorTypeUnreachable, 0, true},
		row{"the TLS handshake fails", "nottls", repositoryPath, nil, 502, forge.ErrorTypeUnreachable, 0, true},
		row{"a body past 8 MiB", "gh", repositoryPath, []forgetest.Answer{{Body: padded("{}", forge.DefaultMaxBody+1)}},
			502, forge.ErrorTypeError, 1, false},
		row{"a body that is no JSON", "gh", repositoryPath, []forgetest.Answer{{Body: "<html>"}}, 502, forge.ErrorTypeError, 1, false},
		row{"an array for an object", "gh", repositoryPath, []forgetest.Answer{{Body: "[]"}}, 502, forge.ErrorTypeError, 1, false},
		row{"a 404 past 8 MiB", "gh", repositoryPath, []forgetest.Answer{{Status: 404, Body: padded(`{"message":"no"}`, forge.DefaultMaxBody+1)}},
			404, forge.ErrorTypeNotFound, 1, false},
		row{"a rate limit past 8 MiB", "gh", repositoryPath, []forgetest.Answer{{Status: 429, Body: padded("{}", forge.DefaultMaxBody+1)}},
			429, forge.ErrorTypeRateLimited, 1, false},
		row{"a rate limit past 8 MiB waited out", "gh", repositoryPath, []forgetest.Answer{
			{Status: 429, Header: http.Header{"Retry-After": {"0"}}, Body: padded("{}", forge.DefaultMaxBody+1)}, {}}, 200, "", 2, false},
		row{"an object of exactly 8 MiB", "gh", repositoryPath,
			[]forgetest.Answer{{Body: padded(`{"full_name":"acme/widgets"}`, forge.DefaultMaxBody)}}, 200, "", 1, false},
		row{"a redirect to another port", "gh", issuePath, []forgetest.Answer{{Redirect: other.URL + "/x"}},
			502, forge.ErrorTypeError, 1, false},
		row{"a redirect to plain http on the same host", "gh", issuePath,
			[]forgetest.Answer{{Redirect: "http://" + strings.TrimPrefix(w.fake.URL, "https://") + "/x"}},
			502, forge.ErrorTypeError, 1, false},
	)
	eleven := make([]forgetest.Answer, 11)
	for i := range eleven {
		eleven[i] = forgetest.Answer{Redirect: "/again"}
	}
	rows = append(rows, row{"an eleventh redirect", "gh", issuePath, append(eleven, forgetest.Answer{}),
		502, forge.ErrorTypeError, 11, false})

	for _, c := range rows {
		w.fake.Script(c.answers...)
		status, body, sent := w.get(t, c.slug, c.path, w.Token)
		if status != c.status || c.sent != 0 && sent != c.sent {
			t.Errorf("%s: %d %.200s after %d forge requests, want %d after %d", c.name, status, body, sent, c.status, c.sent)
			continue
		}
		if c.errorType == "" {
			continue
		}
		e := errorOf(t, body)
		if e.Type != c.errorType || e.Code != c.status {
			t.Errorf("%s: error %s with code %d, want %s with %d", c.name, e.Type, e.Code, c.errorType, c.status)
		}
		if answered := strings.HasPrefix(e.Message, "the forge answered"); c.unanswered && answered {
			t.Errorf("%s: message %q, want a description of the missing answer", c.name, e.Message)
		}
	}
	if n := other.Count(); n != 0 {
		t.Errorf("the redirect's other host received %d requests", n)
	}
}

func TestForgeRoute_LetsNoForgeCredentialOut(t *testing.T) {
	t.Parallel()
	// padded is stored with white space around it, and sent, so kept out,
	// without it.
	const token, padded = "s3cr3t-token-value", "p4dd3d-token-value"
	w := newWorldWith(t, hubtest.Config{TOML: "[logging]\nlevel = \"debug\"\n"}, nil)
	for _, ws := range []struct{ slug, apiURL, secret string }{
		{"w", w.fake.GitHubURL(), token},
		{"closed", closedURL(t) + "/github", token},
		{"padded", w.fake.GitHubURL(), " " + padded + "\n"},
	} {
		w.addWorkspace(t, workspace.Workspace{Slug: ws.slug, GitURL: new("https://github.com/acme/widgets.git"),
			Settings: settings(forge.SettingAPIURL, ws.apiURL)})
		w.putSecret(t, ws.slug, "GIT_PAT", ws.secret)
	}
	for _, ws := range []struct{ slug, token string }{{"w", token}, {"padded", padded}} {
		messages := []struct {
			name, message string
			check         func(message string) bool
		}{
			{"the token", "bad credentials for " + ws.token,
				func(m string) bool { return strings.Contains(m, scrub.Marker) }},
			{"the token as a URL's userinfo", "see https://user:" + ws.token + "@forge.example.com/x",
				func(m string) bool {
					return strings.Contains(m, "https://forge.example.com/x") && !strings.Contains(m, "user:")
				}},
			{"5,000 letters", strings.Repeat("a", 5000),
				func(m string) bool { return len(m) <= scrub.MaxLen }},
		}
		for _, c := range messages {
			refusal := forgetest.Answer{Status: 422, Body: fmt.Sprintf(`{"message":%q}`, c.message)}
			w.fake.Script(refusal)
			status, body, _ := w.get(t, ws.slug, issuePath, w.Token)
			if status != http.StatusUnprocessableEntity || strings.Contains(string(body), ws.token) {
				t.Errorf("%s of %s: %d %.300s, want 422 without the token", c.name, ws.slug, status, body)
			} else if m := errorOf(t, body).Message; !c.check(m) {
				t.Errorf("%s of %s: message %.300q", c.name, ws.slug, m)
			}

			// The same message for the comments of an issue thread.
			w.fake.Script(forgetest.Answer{Body: `{"number":1}`}, refusal)
			status, body, _ = w.get(t, ws.slug, issuePath, w.Token)
			var thread struct {
				CommentsError *hubError `json:"comments_error"`
			}
			if status != http.StatusOK || strings.Contains(string(body), ws.token) || json.Unmarshal(body, &thread) != nil || thread.CommentsError == nil {
				t.Errorf("%s of %s for the comments: %d %.300s, want 200 with comments_error and without the token", c.name, ws.slug, status, body)
			} else if m := thread.CommentsError.Message; !c.check(m) {
				t.Errorf("%s of %s for the comments: comments_error.message %.300q", c.name, ws.slug, m)
			}
		}
	}

	unauthenticated := func(token string) forgetest.Answer {
		return forgetest.Answer{Status: 401, Body: `{"message":"Bad credentials: Authorization: Bearer ` + token + `"}`}
	}
	w.fake.Script(forgetest.Answer{Body: `{"number":1}`}, forgetest.Answer{Body: "[]"}, unauthenticated(token), unauthenticated(padded))
	reads := []struct {
		slug, token string
		status      int
	}{
		{"w", token, http.StatusOK}, {"w", token, http.StatusBadGateway}, {"padded", padded, http.StatusBadGateway},
		{"closed", token, http.StatusBadGateway},
	}
	for _, r := range reads {
		if status, body, _ := w.get(t, r.slug, issuePath, w.Token); status != r.status || strings.Contains(string(body), r.token) {
			t.Errorf("a read of %s: %d %.300s, want %d without the token", r.slug, status, body, r.status)
		}
	}
	log := w.Log.String()
	if strings.Contains(log, token) || strings.Contains(log, padded) {
		t.Errorf("the hub's log holds a forge token:\n%s", log)
	}
	for _, failure := range []string{forge.ErrorTypeUnauthenticated, forge.ErrorTypeUnreachable} {
		if !strings.Contains(log, failure) {
			t.Errorf("the hub's log has no line of the %s failure:\n%s", failure, log)
		}
	}
}
