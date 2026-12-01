package forge

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"time"

	"github.com/agent-fox-dev/parley/internal/server/timefmt"
)

// github is GitHub's REST API (v3).
type github struct{}

// githubRepo is the API path of the repository r.
func githubRepo(r Repository) string {
	return "/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name)
}

type githubIssue struct {
	Number  int64   `json:"number"`
	Title   string  `json:"title"`
	Body    *string `json:"body"`
	State   string  `json:"state"`
	HTMLURL string  `json:"html_url"`
	User    struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	// PullRequest is present on an issue that is a pull request.
	PullRequest json.RawMessage `json:"pull_request"`
}

func (g githubIssue) isPR() bool {
	return len(g.PullRequest) > 0 && string(g.PullRequest) != "null"
}

func (g githubIssue) issue() Issue {
	i := Issue{
		Number: g.Number, Title: g.Title, State: IssueOpen, URL: g.HTMLURL, Author: Author{Login: g.User.Login},
		Labels: make([]string, 0, len(g.Labels)), CreatedAt: timefmt.Optional(g.CreatedAt), UpdatedAt: timefmt.Optional(g.UpdatedAt),
		ClosedAt: timefmt.Optional(g.ClosedAt), IsPR: g.isPR(),
	}
	if g.Body != nil {
		i.Body = *g.Body
	}
	if g.State == IssueClosed {
		i.State = IssueClosed
	}
	for _, l := range g.Labels {
		i.Labels = append(i.Labels, l.Name)
	}
	return i
}

// githubIssuePath is the API path of the issue number of the repository r.
func githubIssuePath(r Repository, number int64) string {
	return githubRepo(r) + "/issues/" + strconv.FormatInt(number, 10)
}

func (github) issue(ctx context.Context, call *Call, number int64) (Issue, error) {
	var g githubIssue
	if err := getJSON(ctx, call, githubIssuePath(call.Resolution.Repository, number), &g); err != nil {
		return Issue{}, err
	}
	return g.issue(), nil
}

type githubComment struct {
	ID   int64   `json:"id"`
	Body *string `json:"body"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	HTMLURL   string     `json:"html_url"`
}

// comment is the comment g as the hub answers it.
func (g githubComment) comment() Comment {
	c := Comment{ID: g.ID, Author: Author{Login: g.User.Login}, CreatedAt: timefmt.Optional(g.CreatedAt),
		UpdatedAt: timefmt.Optional(g.UpdatedAt), URL: g.HTMLURL}
	if g.Body != nil {
		c.Body = *g.Body
	}
	return c
}

type githubBranch struct {
	SHA string `json:"sha"`
	Ref string `json:"ref"`
}

type githubPull struct {
	Number  int64   `json:"number"`
	Title   string  `json:"title"`
	Body    *string `json:"body"`
	State   string  `json:"state"`
	HTMLURL string  `json:"html_url"`
	Draft   bool    `json:"draft"`
	Merged  bool    `json:"merged"`
	User    struct {
		Login string `json:"login"`
	} `json:"user"`
	Head      githubBranch `json:"head"`
	Base      githubBranch `json:"base"`
	CreatedAt *time.Time   `json:"created_at"`
	UpdatedAt *time.Time   `json:"updated_at"`
	ClosedAt  *time.Time   `json:"closed_at"`
	MergedAt  *time.Time   `json:"merged_at"`
}

// pull is the pull request g as the hub answers it.
func (g githubPull) pull() PullRequest {
	p := PullRequest{
		Number: g.Number, Title: g.Title, State: IssueOpen, URL: g.HTMLURL, Draft: g.Draft,
		// GitHub leaves merged out of some answers; merged_at is set on a
		// merged pull request in every one.
		Merged:  g.Merged || g.MergedAt != nil,
		HeadSHA: g.Head.SHA, HeadBranch: g.Head.Ref, BaseBranch: g.Base.Ref, Author: Author{Login: g.User.Login},
		CreatedAt: timefmt.Optional(g.CreatedAt), UpdatedAt: timefmt.Optional(g.UpdatedAt), ClosedAt: timefmt.Optional(g.ClosedAt), MergedAt: timefmt.Optional(g.MergedAt),
	}
	if g.Body != nil {
		p.Body = *g.Body
	}
	switch {
	case p.Merged:
		p.State = PullMerged
	case g.State == IssueClosed:
		p.State = IssueClosed
	}
	return p
}
