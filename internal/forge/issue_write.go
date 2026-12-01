package forge

import (
	"cmp"
	"context"
	"fmt"
	"net/http"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/server"
)

// issueInput is the body of an issue create: each field is nil when it is
// not set.
type issueInput struct {
	Title     *string
	Body      *string
	Labels    *[]string
	Assignees *[]string
}

func (in issueInput) texts() []text { return []text{{"body", in.Body}} }

// readIssueCreate reads the body of an issue create: a title, required and
// not blank; a body, which is measured; labels and assignees, lists of
// names.
func readIssueCreate(r *http.Request, call *Call) error {
	m, err := readObject(r)
	if err != nil {
		return err
	}
	var in issueInput
	if err := cmp.Or(m.required("title", &in.Title), m.text("body", &in.Body),
		m.names("labels", &in.Labels), m.names("assignees", &in.Assignees)); err != nil {
		return err
	}
	call.Params = in
	return nil
}

// createIssue creates the issue the request's body describes and answers it
// as the forge returns it; its event has the new number and the issue's
// web URL.
func createIssue(ctx context.Context, call *Call) (written, error) {
	in := call.Params.(issueInput)
	ctx, client, err := call.Forge(ctx)
	if err != nil {
		return written{}, err
	}
	created, err := client.CreateIssue(ctx, call.Repo(), issuex.CreateIssueRequest{
		Title: *in.Title, Body: valueOf(in.Body), Labels: valueOf(in.Labels), Assignees: valueOf(assignees(call, in.Assignees)),
	})
	if err != nil {
		return written{}, err
	}
	issue := issueOf(created)
	return written{status: http.StatusCreated, body: issue,
		event: writeEvent{number: issue.Number, url: issue.URL}}, nil
}

// valueOf is the value p points to, or the zero value when p is nil.
func valueOf[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// issueUpdate is the body of an issue update, and the number of the issue
// it updates: each field is nil when it is not set.
type issueUpdate struct {
	number int64
	issueInput
	State *string
}

// readIssueUpdate reads the number and the body of an issue update: a
// title, not blank when it is set; a body, which may be empty to clear the
// issue's, and is measured; a state, open or closed; labels and assignees,
// lists of names, which may be empty to clear the issue's. An update must
// set at least one of them.
func readIssueUpdate(r *http.Request, call *Call) error {
	n, err := PathNumber(r)
	if err != nil {
		return err
	}
	m, err := readObject(r)
	if err != nil {
		return err
	}
	u := issueUpdate{number: n}
	if err := cmp.Or(m.filled("title", &u.Title), m.text("body", &u.Body), m.text("state", &u.State),
		m.names("labels", &u.Labels), m.names("assignees", &u.Assignees)); err != nil {
		return err
	}
	if u.State != nil && *u.State != IssueOpen && *u.State != IssueClosed {
		return server.InvalidRequest("state must be open or closed")
	}
	if len(u.fields(true)) == 0 {
		return server.InvalidRequest("an update must set at least one of title, body, state, labels and assignees")
	}
	call.Params = u
	return nil
}

// fields are the names of the fields of u that are sent to a forge, sorted:
// assignees only when the forge takes them by name (byName).
func (u issueUpdate) fields(byName bool) []string {
	var out []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"assignees", u.Assignees != nil && byName}, {"body", u.Body != nil}, {"labels", u.Labels != nil},
		{"state", u.State != nil}, {"title", u.Title != nil},
	} {
		if f.set {
			out = append(out, f.name)
		}
	}
	return out
}

// refuseAssigneesAlone refuses an update that sets only assignees on a
// forge f that does not take them by name, which would leave nothing to
// send.
func refuseAssigneesAlone(call *Call, f issuex.Forge) error {
	if !f.AssigneesByName && len(call.Params.(issueUpdate).fields(false)) == 0 {
		return server.InvalidRequest(fmt.Sprintf(
			"the forge %s does not take assignees by name: an update that sets only assignees has nothing to send", f.Name))
	}
	return nil
}

// assignees are the assignees of a write to the resolved forge of call:
// none when it does not take them by name, so that they are never sent to
// it as names.
func assignees(call *Call, in *[]string) *[]string {
	if f, ok := registration(call.Resolution.Kind); !ok || !f.AssigneesByName {
		return nil
	}
	return in
}

// updateIssue updates the issue the request names with the fields its body
// sets, an empty body, label list or assignee list clearing the issue's,
// and answers the issue as the forge returns it; its event has the number,
// the issue's web URL and the fields sent.
func updateIssue(ctx context.Context, call *Call) (written, error) {
	u := call.Params.(issueUpdate)
	u.Assignees = assignees(call, u.Assignees)
	ev := writeEvent{number: u.number, extra: map[string]any{"fields": u.fields(true)}}
	ctx, client, err := call.Forge(ctx)
	if err != nil {
		return written{event: ev}, err
	}
	updated, err := client.UpdateIssue(ctx, call.ref(u.number, false), issuex.UpdateIssueRequest{
		Title: u.Title, Body: u.Body, State: u.State, Labels: u.Labels, Assignees: u.Assignees,
	})
	if err != nil {
		return written{event: ev}, err
	}
	issue := issueOf(updated)
	ev.url = issue.URL
	return written{status: http.StatusOK, body: issue, event: ev}, nil
}

// ref is the issue number of the call's repository in issuex's terms, a
// pull request when pull is true.
func (c *Call) ref(number int64, pull bool) issuex.IssueRef {
	return issuex.IssueRef{Repo: c.Repo(), Number: int(number), IsPullRequest: pull}
}

// issueClose is the number of the issue a close closes, and the comment it
// posts first, nil for none.
type issueClose struct {
	number  int64
	Comment *string
}

func (in issueClose) texts() []text { return []text{{"comment", in.Comment}} }

// readIssueClose reads the number and the body of a close, which may be
// absent or empty: a comment, a string, which is posted when it is not
// blank and then measured.
func readIssueClose(r *http.Request, call *Call) error {
	n, err := PathNumber(r)
	if err != nil {
		return err
	}
	m, err := readObjectOrNone(r)
	if err != nil {
		return err
	}
	in := issueClose{number: n}
	if err := m.text("comment", &in.Comment); err != nil {
		return err
	}
	if in.Comment != nil && blank(*in.Comment) {
		in.Comment = nil
	}
	call.Params = in
	return nil
}

// closeOperations are the operations a close sends: a comment only when it
// has one, then the update that closes the issue.
func closeOperations(call *Call) []Operation {
	if call.Params.(issueClose).Comment != nil {
		return []Operation{opAddComment, opUpdateIssue}
	}
	return []Operation{opUpdateIssue}
}

// closeIssue posts the close's comment, when it has one, and only once the
// forge took it closes the issue, so that a reason is never missing from a
// closed issue; it answers the issue as the forge returns it. Closing a
// closed issue closes it again. Its event has the number, the comment's web
// URL as comment_url whenever the comment was posted, also when the close
// then failed, and the issue's web URL.
func closeIssue(ctx context.Context, call *Call) (written, error) {
	in := call.Params.(issueClose)
	ev := writeEvent{number: in.number}
	ctx, client, err := call.Forge(ctx)
	if err != nil {
		return written{event: ev}, err
	}
	ref := call.ref(in.number, false)
	if in.Comment != nil {
		url, err := client.AddComment(ctx, ref, *in.Comment)
		if err != nil {
			return written{event: ev}, err
		}
		ev.extra = map[string]any{"comment_url": url}
	}
	closed, err := client.UpdateIssue(ctx, ref, issuex.UpdateIssueRequest{State: new(IssueClosed)})
	if err != nil {
		return written{event: ev}, err
	}
	issue := issueOf(closed)
	ev.url = issue.URL
	return written{status: http.StatusOK, body: issue, event: ev}, nil
}

// commentInput is the number of the issue or pull request a comment is
// posted on, and its body.
type commentInput struct {
	number int64
	Body   *string
}

func (in commentInput) texts() []text { return []text{{"body", in.Body}} }

// readComment reads the number and the body of a comment: a body, required,
// not blank and measured, which is posted exactly as given.
func readComment(r *http.Request, call *Call) error {
	n, err := PathNumber(r)
	if err != nil {
		return err
	}
	m, err := readObject(r)
	if err != nil {
		return err
	}
	in := commentInput{number: n}
	if err := m.required("body", &in.Body); err != nil {
		return err
	}
	call.Params = in
	return nil
}

// commented is the answer to a comment: the comment's web URL.
type commented struct {
	URL string `json:"url"`
}

// postComment posts the comment the request describes on the issue, or in
// the conversation of the pull request when pull is true, and answers its
// web URL, which is its event's url too.
func postComment(ctx context.Context, call *Call, pull bool) (written, error) {
	in := call.Params.(commentInput)
	ev := writeEvent{number: in.number}
	ctx, client, err := call.Forge(ctx)
	if err != nil {
		return written{event: ev}, err
	}
	url, err := client.AddComment(ctx, call.ref(in.number, pull), *in.Body)
	if err != nil {
		return written{event: ev}, err
	}
	ev.url = url
	return written{status: http.StatusCreated, body: commented{url}, event: ev}, nil
}

// commentOnIssue posts a comment on an issue.
func commentOnIssue(ctx context.Context, call *Call) (written, error) {
	return postComment(ctx, call, false)
}
