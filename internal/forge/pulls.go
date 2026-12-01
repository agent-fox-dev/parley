package forge

import (
	"context"
	"net/http"

	"github.com/agent-fox-dev/aflib/issuex"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/server"
)

// pullPattern is the route of a pull request, below which its state,
// files, checks and reviews are read.
const pullPattern = "/workspaces/:slug/pulls/:number"

// pullRoutes are the routes of a pull request: each checks the :number,
// and a list its page, and reads the forge anew.
func (c *Component) pullRoutes() []server.Route {
	read := func(pattern string, params func(*http.Request, *Call) error, op Operation,
		serve func(http.ResponseWriter, *http.Request, *Call) error) server.Route {
		return c.Route(Route{Method: http.MethodGet, Pattern: pullPattern + pattern, Scope: ScopeRead, Need: access.NeedRead,
			Params: params, Operations: sends(op), Serve: serve})
	}
	return []server.Route{
		read("", readIssueNumber, opReadPull, servePull),
		read("/state", readIssueNumber, opReadPull, servePullState),
		read("/files", readComments, opListChangedFiles, servePullList(issuex.Client.ListChangedFiles, fileOf)),
		// The check runs of a later page are those of the head the first
		// page read, which its position carries.
		read("/checks", readComments, opListCheckRuns, servePullList(issuex.Client.ListCheckRuns, checkRunOf)),
		read("/reviews", readComments, opListReviews, servePullList(issuex.Client.ListReviews, reviewOf)),
	}
}

// readPull reads the pull request :number.
func readPull(r *http.Request, call *Call) (PullRequest, error) {
	ctx, client, err := call.Forge(r.Context())
	if err != nil {
		return PullRequest{}, err
	}
	pull, err := client.ReadPullRequest(ctx, call.issueRef(true))
	if err != nil {
		return PullRequest{}, err
	}
	return pullOf(pull), nil
}

// servePull answers the pull request :number.
func servePull(w http.ResponseWriter, r *http.Request, call *Call) error {
	pull, err := readPull(r, call)
	if err != nil {
		return err
	}
	server.WriteJSON(w, http.StatusOK, pull)
	return nil
}

// servePullState answers where the pull request :number stands, as its
// read gives it.
func servePullState(w http.ResponseWriter, r *http.Request, call *Call) error {
	pull, err := readPull(r, call)
	if err != nil {
		return err
	}
	server.WriteJSON(w, http.StatusOK, PullRequestState{Number: pull.Number, State: pull.State, Merged: pull.Merged, HeadSHA: pull.HeadSHA})
	return nil
}

// servePullList is the handler of a list of the pull request :number that
// read reads a page of from issuex, each item as item maps it.
func servePullList[T, U any](read func(issuex.Client, context.Context, issuex.IssueRef, issuex.Page) (issuex.List[T], error),
	item func(T) U) func(http.ResponseWriter, *http.Request, *Call) error {
	return func(w http.ResponseWriter, r *http.Request, call *Call) error {
		ctx, client, err := call.Forge(r.Context())
		if err != nil {
			return err
		}
		return serveList(w, call.Params.(issueRequest).paging, func(p issuex.Page) (issuex.List[T], error) {
			return read(client, ctx, call.issueRef(true), p)
		}, item)
	}
}
