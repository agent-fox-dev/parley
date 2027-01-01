package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// maxCommentChars is the longest comment a verdict takes, in Unicode code
// points.
const maxCommentChars = 16000

// maxAnswers is how many questions one verdict answers at most.
const maxAnswers = 20

// maxQuestionChars is the longest question a verdict asks, in Unicode code
// points: it has to be read in a list, and its detail goes in the comment.
const maxQuestionChars = 300

// maxConfigChars and maxModelChars are the longest names a reviewer gives
// its configuration and its model, in Unicode code points.
const (
	maxConfigChars = 200
	maxModelChars  = 100
)

// lineBreaks are the characters that end a line.
const lineBreaks = "\n\v\f\r\u0085\u2028\u2029"

// verdictEventPrefix is the type of the event a verdict records, up to the
// verdict, which is the action as well.
const verdictEventPrefix = "parley.change."

// approvalRoutes are the routes of the verdicts. Recording one needs the
// scope changes:approve, which no other scope implies, and read access: a
// reviewer need not be able to write the workspace. Withdrawing one needs
// the same, and the handler then decides whose verdict the caller may
// withdraw. Neither write pattern is in the contributor table of
// internal/access, so that a token bound to a task fork cannot certify, on
// the fork's parent, the work it pushed, nor take back the verdicts given
// on it.
func (c *Component) approvalRoutes() []server.Route {
	read := map[string]string{access.MarkNeed: string(access.NeedRead)}
	return []server.Route{{
		Method: http.MethodPost, Pattern: "/workspaces/:slug/changes/:number/approvals", Scope: "changes:approve",
		Marks: read, Handler: c.postApproval, Create: true,
	}, {
		Method: http.MethodGet, Pattern: "/workspaces/:slug/changes/:number/approvals", Scope: "changes:read",
		Marks: read, Handler: c.getApprovals,
	}, {
		Method: http.MethodDelete, Pattern: "/workspaces/:slug/changes/:number/approvals/:id", Scope: "changes:approve",
		Marks: read, Handler: c.deleteApproval,
	}}
}

// verdictRequest is the body of a verdict: the verdict, its comment, the
// version it is on, 0 for the change's current version, the question of
// needs_person, nil for the other verdicts, the ids of the questions it
// answers, nil when the body has none, and what the reviewer says about
// itself, nil when the body does not.
type verdictRequest struct {
	verdict, comment string
	version          int64
	question         *string
	answers          []string
	reviewer         *reviewer
}

// postApproval records the caller's verdict on a version of the change and
// answers the approval, 201 for the user's first verdict on that version
// and 200 for one that replaces it. The admin token is refused before
// anything else, since a verdict needs a user; then come, in this order, a
// change the workspace does not have, a body that is not a valid verdict,
// an archived workspace, a closed change, a version the change does not
// have and a question of a user who is no agent: a person who is unsure
// comments, and only an agent's silence holds a landing back; last come a
// reviewer of a user who is no agent, answers of an agent, and answers that
// name no question on the version. A
// verdict on an earlier version that the current version is
// patch-equivalent to is carried to every version after it up to the
// current one as well. The verdict, its copies, the landing it re-evaluates
// and its event are written in one store transaction, so that a failure of
// any of them writes none.
func (c *Component) postApproval(w http.ResponseWriter, r *http.Request) error {
	ctx, slug := r.Context(), server.Param(r, "slug")
	p, _ := identity.PrincipalOf(ctx)
	if p.User == nil {
		return server.Forbidden("a verdict is given by a user; the admin token cannot give one")
	}
	found, err := c.existingChange(ctx, r)
	if err != nil {
		return err
	}
	number := found.Number
	var body map[string]json.RawMessage
	if err := server.DecodeJSON(r, &body); err != nil {
		return err
	}
	req, err := parseVerdict(body)
	if err != nil {
		return err
	}
	caller := change.CallerOf(p)
	var (
		a        approval
		replaced bool
	)
	err = c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		ch, err := c.writableChange(ctx, tx, slug, number)
		if err != nil {
			return err
		}
		v := storedVerdict{
			ID: uuid.NewV4().String(), Workspace: slug, Number: number, Version: req.version,
			UserID: caller.UserID, Username: caller.Username, Kind: p.User.Kind, Credential: caller.Credential,
			Verdict: req.verdict, Comment: req.comment, Question: req.question, CreatedAt: c.deps.Now(),
		}
		if v.Version == 0 {
			v.Version = ch.Version
		}
		if v.Version > ch.Version {
			return server.NotFound(fmt.Sprintf("%s has no version %d", ch.Ref, v.Version))
		}
		if v.Verdict == verdictNeedsPerson && p.User.Kind != identity.KindAgent {
			return server.Forbidden("only an agent asks a person with needs_person; say what you are unsure of in a comment")
		}
		if req.reviewer != nil {
			if p.User.Kind != identity.KindAgent {
				return server.InvalidRequest("reviewer is an agent's; a person's verdict has none")
			}
			v.Reviewer = *req.reviewer
		}
		if v.Answers, err = answersOn(ctx, tx, v, req.answers, p.User.Kind); err != nil {
			return err
		}
		if v, replaced, err = replaceVerdict(ctx, tx, v); err != nil {
			return err
		}
		if err := c.carryForward(ctx, tx, v, ch.Version); err != nil {
			return err
		}
		res, _, err := c.ReevaluateIn(ctx, tx, slug, number)
		if err != nil {
			return err
		}
		k, err := c.newCounter(ctx, tx, ch.WorkspaceSlug, ch.Number, ch.Version, res.Requirements)
		if err != nil {
			return err
		}
		countsFor, err := k.countsFor(ctx, v)
		if err != nil {
			return err
		}
		a = approvalOf(v, countsFor)
		meta := map[string]any{"version": v.Version, "approval_id": v.ID, "counts_for": a.CountsFor, "number": number, "ref": ch.Ref, "reviewer": a.Reviewer}
		if v.Question != nil {
			meta["agent"], meta["question"] = v.Username, *v.Question
		} else {
			meta["answers"] = a.Answers
		}
		_, err = c.deps.Events.Emit(ctx, tx, event.Input{
			Type: verdictEventPrefix + v.Verdict, Workspace: &slug, ActorType: p.Type, ActorID: new(p.User.ID),
			ResourceType: "change", ResourceID: strconv.FormatInt(number, 10), Metadata: meta,
		})
		return err
	})
	if err != nil {
		return err
	}
	status := http.StatusCreated
	if replaced {
		status = http.StatusOK
	}
	server.WriteJSON(w, status, a)
	return nil
}

// answersOn is answers, each id once, as what the verdict v of a user of
// the kind answers, read in tx: every one must be a question on v's
// version, which the person has seen there.
func answersOn(ctx context.Context, tx *sql.Tx, v storedVerdict, answers []string, kind string) ([]string, error) {
	if answers == nil {
		return nil, nil
	}
	if kind == identity.KindAgent {
		return nil, server.InvalidRequest("answers are a person's; an agent's verdict answers no question")
	}
	given, err := readVerdicts(ctx, tx, v.Workspace, v.Number, verdictFilter{Version: v.Version})
	if err != nil {
		return nil, err
	}
	for _, id := range answers {
		if !slices.ContainsFunc(given, func(g storedVerdict) bool { return g.ID == id && g.Question != nil }) {
			return nil, server.InvalidRequest(fmt.Sprintf("answers: %q is no question on version %d of %s", id, v.Version, change.Ref(v.Workspace, v.Number)))
		}
	}
	return distinct(answers), nil
}

// getApprovals answers the verdicts of the change, of every version or of
// the version the query names, newest first, in pages of the list
// envelope. After the page come, in this order, a change the workspace
// does not have or a token bound to a task fork may not see, a version
// that is not a positive integer and a version the change does not have.
// Every status of the workspace answers the read.
func (c *Component) getApprovals(w http.ResponseWriter, r *http.Request) error {
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	ch, err := c.readableChange(ctx, r)
	if err != nil {
		return err
	}
	var f verdictFilter
	if f.Version, err = queriedVersion(r, ch); err != nil {
		return err
	}
	var after verdictPosition
	more, err := page.After(&after)
	if err != nil {
		return err
	}
	if more {
		f.After = &after
	}
	f.Limit = page.Limit + 1
	items, err := c.listApprovals(ctx, c.deps.Store.Main(), ch, f)
	if err != nil {
		return err
	}
	return server.WritePage(w, page, items, positionOf)
}

// deleteApproval withdraws the verdict :id of the change and answers 204.
// The refusals come in this order: a change the workspace does not have,
// an archived workspace, a closed change, an id that names no verdict of
// the change, and a caller who is neither the verdict's user, with any
// credential, nor the workspace's owner nor the admin token. The removal
// and the landing it re-evaluates are written in one store transaction;
// a withdrawal writes no event of its own.
func (c *Component) deleteApproval(w http.ResponseWriter, r *http.Request) error {
	ctx, slug, id := r.Context(), server.Param(r, "slug"), server.Param(r, "id")
	p, _ := identity.PrincipalOf(ctx)
	d, _ := access.DecisionOf(r)
	found, err := c.existingChange(ctx, r)
	if err != nil {
		return err
	}
	err = c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		ch, err := c.writableChange(ctx, tx, slug, found.Number)
		if err != nil {
			return err
		}
		v, ok, err := readVerdict(ctx, tx, slug, ch.Number, id)
		switch {
		case err != nil:
			return err
		case !ok:
			return server.NotFound(fmt.Sprintf("%s has no verdict %q", ch.Ref, id))
		case d.Level != access.LevelAdmin && d.Level != access.LevelOwner && (p.User == nil || p.User.ID != v.UserID):
			return server.Forbidden("only the verdict's user, the workspace's owner or the admin token may withdraw it")
		}
		if err := deleteVerdict(ctx, tx, v.ID); err != nil {
			return err
		}
		_, _, err = c.ReevaluateIn(ctx, tx, slug, ch.Number)
		return err
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// existingChange is the change the request's :number names in the
// workspace :slug, read from the store, refused alike with the constant
// change_not_found for a :number that is not a positive integer and for a
// number the workspace does not have.
func (c *Component) existingChange(ctx context.Context, r *http.Request) (change.Change, error) {
	number, ok := positive(server.Param(r, "number"))
	if !ok {
		return change.Change{}, change.ErrChangeNotFound
	}
	ch, err := c.deps.Changes.ReadChange(ctx, c.deps.Store.Main(), server.Param(r, "slug"), number)
	if errors.Is(err, change.ErrChangeNotFound) {
		return change.Change{}, change.ErrChangeNotFound
	}
	return ch, err
}

// readableChange is existingChange for a read of the evidence on the
// change. A token bound to a task fork reads, on the fork's parent, only
// the changes whose source is the fork; any other is answered with the
// constant change_not_found of a number the workspace does not have, so
// that the answer tells nothing of it.
func (c *Component) readableChange(ctx context.Context, r *http.Request) (change.Change, error) {
	ch, err := c.existingChange(ctx, r)
	if err != nil {
		return change.Change{}, err
	}
	if hiddenFromBoundFork(r, ch) {
		return change.Change{}, change.ErrChangeNotFound
	}
	return ch, nil
}

// hiddenFromBoundFork reports whether the request's token is bound to a
// task fork and calls on the fork's parent, where it reaches only the
// changes whose source is the fork, and ch is not one of them.
func hiddenFromBoundFork(r *http.Request, ch change.Change) bool {
	fork, ok := access.ConfinedFork(r)
	return ok && ch.Source.WorkspaceSlug != fork
}

// queriedVersion is the version of the change ch that the request's query
// parameter version names, 0 when it names none, refused with 400
// invalid_request when it is not a positive integer and with 404
// not_found when the change has no such version.
func queriedVersion(r *http.Request, ch change.Change) (int64, error) {
	q := r.URL.Query()
	if !q.Has("version") {
		return 0, nil
	}
	v, ok := positive(q.Get("version"))
	if !ok {
		return 0, server.InvalidRequest("version must be a positive integer")
	}
	if v > ch.Version {
		return 0, server.NotFound(fmt.Sprintf("%s has no version %d", ch.Ref, v))
	}
	return v, nil
}

// writableChange reads, in tx, the change number of the workspace slug,
// which takes evidence only while the workspace is not archived, checked
// first, and the change is a draft or open.
func (c *Component) writableChange(ctx context.Context, tx *sql.Tx, slug string, number int64) (change.Change, error) {
	ws, found, err := c.deps.Workspaces.Workspace(ctx, tx, slug)
	switch {
	case err != nil:
		return change.Change{}, err
	case !found:
		return change.Change{}, change.ErrChangeNotFound
	case ws.Status == string(workspace.StatusArchived):
		return change.Change{}, server.WorkspaceArchived(fmt.Sprintf("workspace %q is archived", slug))
	}
	ch, err := c.deps.Changes.ReadChange(ctx, tx, slug, number)
	if errors.Is(err, change.ErrChangeNotFound) {
		return change.Change{}, change.ErrChangeNotFound
	}
	if err != nil {
		return change.Change{}, err
	}
	if ch.State != change.StateDraft && ch.State != change.StateOpen {
		return change.Change{}, server.NewError("change_closed", http.StatusConflict,
			fmt.Sprintf("%s is %s and takes no more evidence", ch.Ref, ch.State))
	}
	return ch, nil
}

// verdictMembers are the members of a verdict's body.
var verdictMembers = []string{"verdict", "comment", "version", "question", "answers", "reviewer"}

// parseVerdict reads the members of a verdict's body, refusing with 400
// invalid_request a member that is none of verdictMembers, a verdict it
// does not know, a comment that is not a string of at most maxCommentChars
// code points, a version that is not a positive integer, and a question,
// answers or a reviewer that questionOf, answersOf and reviewerOf refuse.
func parseVerdict(body map[string]json.RawMessage) (verdictRequest, error) {
	var req verdictRequest
	for name := range body {
		if !slices.Contains(verdictMembers, name) {
			return req, server.InvalidRequest(fmt.Sprintf("unknown member %q; a verdict has %s", name, strings.Join(verdictMembers, ", ")))
		}
	}
	if json.Unmarshal(body["verdict"], &req.verdict) != nil ||
		!slices.Contains([]string{verdictApprove, verdictReject, verdictNeedsPerson}, req.verdict) {
		return req, server.InvalidRequest("verdict must be approve, reject or needs_person")
	}
	var err error
	if req.comment, err = optionalText(body, "comment", maxCommentChars); err != nil {
		return req, err
	}
	if req.version, err = optionalVersion(body); err != nil {
		return req, err
	}
	if req.question, err = questionOf(body, req.verdict); err != nil {
		return req, err
	}
	if req.answers, err = answersOf(body, req.verdict); err != nil {
		return req, err
	}
	if req.reviewer, err = reviewerOf(body); err != nil {
		return req, err
	}
	return req, nil
}

// reviewerOf is what the member reviewer of body says, nil when it has
// none: an object with at least one of config and model, each one line, and
// url, an absolute http or https URL.
func reviewerOf(body map[string]json.RawMessage) (*reviewer, error) {
	raw, given := body["reviewer"]
	if !given {
		return nil, nil
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || len(members) == 0 {
		return nil, server.InvalidRequest("reviewer must be an object with at least one of config, model and url")
	}
	var said reviewer
	for _, name := range slices.Sorted(maps.Keys(members)) {
		var text *string
		if json.Unmarshal(members[name], &text) != nil {
			text = nil
		}
		line := func(limit int) error {
			if text == nil || *text == "" || utf8.RuneCountInString(*text) > limit || strings.ContainsAny(*text, lineBreaks) {
				return server.InvalidRequest(fmt.Sprintf("reviewer.%s must be one line of 1 to %d characters", name, limit))
			}
			return nil
		}
		var err error
		switch name {
		case "config":
			said.Config, err = text, line(maxConfigChars)
		case "model":
			said.Model, err = text, line(maxModelChars)
		case "url":
			if said.URL = text; text == nil || !webURL(*text) {
				err = server.InvalidRequest(fmt.Sprintf("reviewer.url must be an absolute http or https URL of at most %d characters", maxURLChars))
			}
		default:
			err = server.InvalidRequest(fmt.Sprintf("unknown member reviewer.%s; reviewer has config, model and url", name))
		}
		if err != nil {
			return nil, err
		}
	}
	return &said, nil
}

// answersOf are the ids of answers in body, nil when it has none: a list
// of at most maxAnswers strings, which needs_person may not have.
func answersOf(body map[string]json.RawMessage, verdict string) ([]string, error) {
	raw, given := body["answers"]
	if !given {
		return nil, nil
	}
	if verdict == verdictNeedsPerson {
		return nil, server.InvalidRequest("answers go with the verdicts approve and reject alone")
	}
	var answers []string
	if json.Unmarshal(raw, &answers) != nil || answers == nil || len(answers) > maxAnswers {
		return nil, server.InvalidRequest(fmt.Sprintf("answers must be a list of at most %d ids of questions", maxAnswers))
	}
	return answers, nil
}

// questionOf is the question of body, which needs_person must have and no
// other verdict may: one line of at most maxQuestionChars code points that
// ends with a question mark, so that yes or no answers it.
func questionOf(body map[string]json.RawMessage, verdict string) (*string, error) {
	raw, given := body["question"]
	if verdict != verdictNeedsPerson {
		if given {
			return nil, server.InvalidRequest("question goes with the verdict needs_person alone")
		}
		return nil, nil
	}
	var question *string
	if json.Unmarshal(raw, &question) != nil || question == nil || !strings.HasSuffix(*question, "?") ||
		utf8.RuneCountInString(*question) > maxQuestionChars || strings.ContainsAny(*question, lineBreaks) {
		return nil, server.InvalidRequest(fmt.Sprintf("question must be one line of at most %d characters that ends with ?", maxQuestionChars))
	}
	return question, nil
}

// optionalText is the string member name of body, "" when the body has
// none, refused with 400 invalid_request when it is not a string of at
// most limit code points.
func optionalText(body map[string]json.RawMessage, name string, limit int) (string, error) {
	raw, given := body[name]
	if !given {
		return "", nil
	}
	var text *string
	if json.Unmarshal(raw, &text) != nil || text == nil || utf8.RuneCountInString(*text) > limit {
		return "", server.InvalidRequest(fmt.Sprintf("%s must be a string of at most %d characters", name, limit))
	}
	return *text, nil
}

// optionalVersion is the member version of body, 0 when the body has none,
// refused with 400 invalid_request when it is not a positive integer.
func optionalVersion(body map[string]json.RawMessage) (int64, error) {
	raw, given := body["version"]
	if !given {
		return 0, nil
	}
	var version int64
	if json.Unmarshal(raw, &version) != nil || version <= 0 {
		return 0, server.InvalidRequest("version must be a positive integer")
	}
	return version, nil
}

// positive is s as a positive integer in decimal digits, and false for
// anything else, as the change routes read :number.
func positive(s string) (int64, bool) {
	n, ok := nonNegative(s)
	return n, ok && n > 0
}
