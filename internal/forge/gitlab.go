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

// gitlabIssuePath is the API path of the issue iid of the project r.
func gitlabIssuePath(r Repository, iid int64) string {
	return gitlabProject(r) + "/issues/" + strconv.FormatInt(iid, 10)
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
