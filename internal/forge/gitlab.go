package forge

import (
	"net/url"
	"strconv"
	"time"

	"github.com/agent-fox-dev/parley/internal/server/timefmt"
)

// gitlab is GitLab's REST API (v4).
type gitlab struct{}

// gitlabProject is the API path of the project r: its whole path, the
// groups included, as one escaped segment, which a request sends as it is.
func gitlabProject(r Repository) string {
	return "/projects/" + url.PathEscape(r.Owner+"/"+r.Name)
}

type gitlabIssue struct {
	IID         int64   `json:"iid"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	State       string  `json:"state"`
	WebURL      string  `json:"web_url"`
	Author      struct {
		Username string `json:"username"`
	} `json:"author"`
	Labels    []string   `json:"labels"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at"`
}

func (g gitlabIssue) issue() Issue {
	i := Issue{
		Number: g.IID, Title: g.Title, State: IssueOpen, URL: g.WebURL, Author: Author{Login: g.Author.Username},
		Labels: append(make([]string, 0, len(g.Labels)), g.Labels...), CreatedAt: timefmt.Optional(g.CreatedAt),
		UpdatedAt: timefmt.Optional(g.UpdatedAt), ClosedAt: timefmt.Optional(g.ClosedAt),
	}
	if g.Description != nil {
		i.Body = *g.Description
	}
	// GitLab's opened and locked issues are both open.
	if g.State == IssueClosed {
		i.State = IssueClosed
	}
	return i
}

// gitlabIssuePath is the API path of the issue iid of the project r.
func gitlabIssuePath(r Repository, iid int64) string {
	return gitlabProject(r) + "/issues/" + strconv.FormatInt(iid, 10)
}

type gitlabNote struct {
	ID     int64   `json:"id"`
	Body   *string `json:"body"`
	Author struct {
		Username string `json:"username"`
	} `json:"author"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
}

// comment is the note g as the hub answers it, on the issue or merge request
// whose web page is at page: GitLab gives a note no web URL, so it is the
// note's anchor on that page.
func (g gitlabNote) comment(page string) Comment {
	c := Comment{ID: g.ID, Author: Author{Login: g.Author.Username}, CreatedAt: timefmt.Optional(g.CreatedAt),
		UpdatedAt: timefmt.Optional(g.UpdatedAt), URL: page + "#note_" + strconv.FormatInt(g.ID, 10)}
	if g.Body != nil {
		c.Body = *g.Body
	}
	return c
}

// gitlabPage is the web URL of the issue iid of the project of res, or of
// its merge request iid when mr is true.
func gitlabPage(res Resolution, iid int64, mr bool) string {
	kind := "/-/issues/"
	if mr {
		kind = "/-/merge_requests/"
	}
	return gitlabWebURL(res, kind+strconv.FormatInt(iid, 10))
}

// gitlabWebURL is the URL of the page path below the project of res on
// GitLab's web site, which a note does not give: the scheme and host of the
// API URL, then the project's path.
func gitlabWebURL(res Resolution, path string) string {
	u := url.URL{Path: "/" + res.Repository.Owner + "/" + res.Repository.Name + path}
	if api, err := url.Parse(res.APIURL); err == nil {
		u.Scheme, u.Host = api.Scheme, api.Host
	}
	return u.String()
}

// gitlabMRPath is the API path of the merge request iid of the project r.
func gitlabMRPath(r Repository, iid int64) string {
	return gitlabProject(r) + "/merge_requests/" + strconv.FormatInt(iid, 10)
}

type gitlabMergeRequest struct {
	IID         int64   `json:"iid"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	State       string  `json:"state"`
	WebURL      string  `json:"web_url"`
	Draft       bool    `json:"draft"`
	Author      struct {
		Username string `json:"username"`
	} `json:"author"`
	SHA          string     `json:"sha"`
	SourceBranch string     `json:"source_branch"`
	TargetBranch string     `json:"target_branch"`
	CreatedAt    *time.Time `json:"created_at"`
	UpdatedAt    *time.Time `json:"updated_at"`
	ClosedAt     *time.Time `json:"closed_at"`
	MergedAt     *time.Time `json:"merged_at"`
}

// pull is the merge request g as the hub answers a pull request, numbered
// by its iid.
func (g gitlabMergeRequest) pull() PullRequest {
	p := PullRequest{
		Number: g.IID, Title: g.Title, State: IssueOpen, URL: g.WebURL, Draft: g.Draft,
		Merged: g.State == PullMerged || g.MergedAt != nil, HeadSHA: g.SHA, HeadBranch: g.SourceBranch,
		BaseBranch: g.TargetBranch, Author: Author{Login: g.Author.Username}, CreatedAt: timefmt.Optional(g.CreatedAt),
		UpdatedAt: timefmt.Optional(g.UpdatedAt), ClosedAt: timefmt.Optional(g.ClosedAt), MergedAt: timefmt.Optional(g.MergedAt),
	}
	if g.Description != nil {
		p.Body = *g.Description
	}
	// GitLab's opened and locked merge requests are both open.
	switch {
	case p.Merged:
		p.State = PullMerged
	case g.State == IssueClosed:
		p.State = IssueClosed
	}
	return p
}
