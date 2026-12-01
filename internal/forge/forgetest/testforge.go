package forgetest

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/agent-fox-dev/aflib/issuex"
)

// TestForge is the name of a forge that importing the package registers in
// issuex, so that a test can name a registered forge other than GitHub and
// GitLab. It recognises every host and API URL that holds its name, its API
// URL on a host h is https://h/testforge/api, and it speaks GitHub's API,
// which the fake serves for it below TestForgePrefix. Its rules are its own
// (see Registration), and it supports every operation but listing the
// reviews of a pull request and opening one, so that what depends on a
// forge's registration is seen on a forge that is neither GitHub nor GitLab.
// Its webhook deliveries are those of TestForgeWebhook.
const TestForge = "testforge"

func init() {
	f := Registration(TestForge, issuex.OperationListReviews, issuex.OperationCreatePullRequest)
	f.Webhook = TestForgeWebhook()
	issuex.Register(f)
}

// The headers of a TestForge delivery: its token, which marks the delivery
// as TestForge's and must equal the webhook secret, its id and its event
// name.
const (
	TestForgeTokenHeader    = "X-Testforge-Token"
	TestForgeDeliveryHeader = "X-Testforge-Delivery"
	TestForgeEventHeader    = "X-Testforge-Event"
)

// TestForgeWebhook is the webhook scheme of TestForge: a delivery is
// recognised by TestForgeTokenHeader and authenticated by it alone, without
// its body, when it equals the secret; its id is TestForgeDeliveryHeader's
// and its event name TestForgeEventHeader's. Its body is the form
// TestForgePayload writes, whose events it gives whatever the event name.
func TestForgeWebhook() *issuex.WebhookScheme {
	return &issuex.WebhookScheme{
		Header:   TestForgeTokenHeader,
		ByHeader: true,
		Authenticates: func(value string, _ []byte, secret string) bool {
			return subtle.ConstantTimeCompare([]byte(value), []byte(secret)) == 1
		},
		IDHeaders:       []string{TestForgeDeliveryHeader},
		EventHeader:     TestForgeEventHeader,
		RepositoryField: "repository",
		SenderFields:    []string{"sender"},
		Events:          testForgeEvents,
	}
}

// TestForgeHeaders are the headers of a TestForge delivery id of the event,
// with token.
func TestForgeHeaders(id, event, token string) http.Header {
	return http.Header{
		TestForgeDeliveryHeader: {id},
		TestForgeEventHeader:    {event},
		TestForgeTokenHeader:    {token},
	}
}

// TestForgePayload is the body of a TestForge delivery about the repository
// path, caused by sender, of the events.
func TestForgePayload(repository, sender string, events ...issuex.Event) []byte {
	p := testForgePayload{Repository: repository, Sender: sender}
	for _, e := range events {
		p.Events = append(p.Events, testForgeEvent{
			Kind: string(e.Kind), Action: e.Action, Number: e.Number, URL: e.URL, Title: e.Title,
			Labels: e.Labels, Label: e.Label, OnPullRequest: e.OnPullRequest,
			HeadBranch: e.HeadBranch, BaseBranch: e.BaseBranch, Ref: e.Ref, Before: e.Before, After: e.After,
		})
	}
	body, err := json.Marshal(p)
	if err != nil {
		panic(fmt.Sprintf("forgetest: marshal a TestForge payload: %v", err))
	}
	return body
}

// testForgePayload is the body of a TestForge delivery: the repository's
// path, the sender's login and the forge-neutral events, each spelt out.
type testForgePayload struct {
	Repository string           `json:"repository,omitempty"`
	Sender     string           `json:"sender,omitempty"`
	Events     []testForgeEvent `json:"events,omitempty"`
}

type testForgeEvent struct {
	Kind          string   `json:"kind"`
	Action        string   `json:"action,omitempty"`
	Number        int      `json:"number,omitempty"`
	URL           string   `json:"url,omitempty"`
	Title         string   `json:"title,omitempty"`
	Labels        []string `json:"labels,omitempty"`
	Label         string   `json:"label,omitempty"`
	OnPullRequest bool     `json:"on_pull_request,omitempty"`
	HeadBranch    string   `json:"head_branch,omitempty"`
	BaseBranch    string   `json:"base_branch,omitempty"`
	Ref           string   `json:"ref,omitempty"`
	Before        string   `json:"before,omitempty"`
	After         string   `json:"after,omitempty"`
}

// testForgeEvents are the events a TestForge body spells out; a body whose
// events are not of that form is malformed.
func testForgeEvents(_ string, body []byte) ([]issuex.Event, error) {
	var p testForgePayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, &issuex.DeliveryError{Field: "events", Err: issuex.ErrDeliveryMalformed}
	}
	var events []issuex.Event
	for _, e := range p.Events {
		events = append(events, issuex.Event{
			Kind: issuex.EventKind(e.Kind), Action: e.Action, Number: e.Number, URL: e.URL, Title: e.Title,
			Labels: e.Labels, Label: e.Label, OnPullRequest: e.OnPullRequest,
			HeadBranch: e.HeadBranch, BaseBranch: e.BaseBranch, Ref: e.Ref, Before: e.Before, After: e.After,
		})
	}
	return events, nil
}

// GitHubWebhook is a copy of GitHub's webhook scheme, for a test that
// registers a forge which signs its deliveries as GitHub does.
func GitHubWebhook() *issuex.WebhookScheme { return gitHub().Webhook }

// Register registers in issuex the forge Registration gives for name and
// lacks, which has no webhook scheme. A name can be registered once in a
// process, and the registration cannot be undone, so a test that registers
// a forge of its own gives it a name no other test of the process gives.
func Register(name string, lacks ...issuex.Operation) { issuex.Register(Registration(name, lacks...)) }

// maxBodyLength is the longest text, in code points, a forge of Registration
// takes: far below GitHub's and GitLab's, so that a test can tell which
// limit holds.
const maxBodyLength = 1000

// Registration is a forge named name, which speaks GitHub's API and supports
// every operation of issuex but those in lacks. It recognises every host and
// API URL that holds name, and its API URL on a host h is
// https://h/<name>/api. Its rules are not GitHub's: it takes a text of at
// most 1,000 code points and does not take assignees by name, and it has no
// webhook scheme. A test changes it before registering it to register a
// forge that differs, such as one with GitHubWebhook's scheme.
func Registration(name string, lacks ...issuex.Operation) issuex.Forge {
	github := gitHub()
	holds := func(s string) bool { return strings.Contains(strings.ToLower(s), name) }
	return issuex.Forge{
		Name:             issuex.ForgeType(name),
		RecognisesHost:   holds,
		RecognisesAPIURL: holds,
		DefaultAPIURL:    func(host string) string { return "https://" + host + "/" + name + "/api" },
		MaxBodyLength:    maxBodyLength,
		AssigneesByName:  false,
		Operations:       slices.DeleteFunc(github.Operations, func(op issuex.Operation) bool { return slices.Contains(lacks, op) }),
		New:              github.New,
	}
}

// gitHub is the registration of GitHub, which issuex makes itself.
func gitHub() issuex.Forge {
	forges := issuex.Forges()
	i := slices.IndexFunc(forges, func(f issuex.Forge) bool { return f.Name == issuex.ForgeTypeGitHub })
	if i < 0 {
		panic(fmt.Sprintf("forgetest: issuex registers no forge %q", issuex.ForgeTypeGitHub))
	}
	return forges[i]
}
