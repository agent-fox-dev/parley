package policy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/store"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// The roles a reason is addressed to a caller in.
const (
	roleAuthor   = "author"
	roleReviewer = "reviewer"
	roleApprover = "approver"
	roleOwner    = "owner"
	roleReporter = "reporter"
)

// inboxRoles are the roles in the order an entry names them.
var inboxRoles = []string{roleAuthor, roleReviewer, roleApprover, roleOwner, roleReporter}

// inboxItem is an entry of GET /user/inbox: a change with the reasons
// addressed to the caller and the roles they are addressed in. Who is the
// change's own, and Now whether one of the reasons has it: whether it is
// the caller's move already.
type inboxItem struct {
	Workspace string          `json:"workspace"`
	Number    int64           `json:"number"`
	Ref       string          `json:"ref"`
	Title     string          `json:"title"`
	Version   int64           `json:"version"`
	HeadSHA   string          `json:"head_sha"`
	Author    change.Actor    `json:"author"`
	SessionID *string         `json:"session_id"`
	As        []string        `json:"as"`
	Who       string          `json:"who"`
	Now       bool            `json:"now"`
	Reasons   []change.Reason `json:"reasons"`

	// recorded is the instant the current version was recorded, which the
	// list is ordered by and the entry does not show.
	recorded int64
}

func (i inboxItem) position() recordedPosition {
	return recordedPosition{Recorded: i.recorded, Workspace: i.Workspace, Number: i.Number}
}

// inboxQuery is what the inbox is narrowed to: the reasons of roles, and
// the changes of a workspace, of a session and from a source workspace, ""
// for any, and the entries that are the caller's move already.
type inboxQuery struct {
	roles                      []string
	workspace, session, source string
	now                        bool
}

// readInboxQuery reads the filters of the route.
func readInboxQuery(q url.Values) (inboxQuery, error) {
	iq := inboxQuery{roles: inboxRoles, workspace: q.Get("workspace"), session: strings.ToLower(q.Get("session_id"))}
	if as := q["as"]; len(as) > 0 {
		for _, role := range as {
			if !slices.Contains(inboxRoles, role) {
				return inboxQuery{}, server.InvalidRequest(fmt.Sprintf("as takes %s; %q is none of them", strings.Join(inboxRoles, ", "), role))
			}
		}
		iq.roles = as
	}
	var err error
	iq.now, err = server.BoolParam(q, "now", false)
	return iq, err
}

// listInbox answers GET /user/inbox: a page of the draft and open changes,
// and of the landed ones that can have broken their branch, that have a
// reason addressed to the caller, in the order of the review
// requests, the one whose current version was recorded first at the head.
func (c *Component) listInbox(w http.ResponseWriter, r *http.Request) error {
	page, err := readRecordedPage(r)
	if err != nil {
		return err
	}
	iq, err := readInboxQuery(r.URL.Query())
	if err != nil {
		return err
	}
	items, err := c.inboxOf(r, iq)
	if err != nil {
		return err
	}
	return writeRecordedPage(w, page, items)
}

// inboxOf are the entries of the caller of r that iq lets through, in no
// order, read from one snapshot of the store: a change or a workspace
// deleted while it reads is listed whole or not at all. An archived
// workspace is left out, since nothing can be done there.
func (c *Component) inboxOf(r *http.Request, iq inboxQuery) ([]inboxItem, error) {
	ctx := r.Context()
	p, ok := identity.PrincipalOf(ctx)
	if !ok || p.User == nil {
		return nil, server.Internal("the inbox found no user")
	}
	slugs, iq, err := c.inboxWorkspaces(r, iq)
	if err != nil {
		return nil, err
	}
	var items []inboxItem
	err = store.ReadTx(ctx, c.deps.Store.Main(), func(q *sql.Tx) error {
		var assigned []string
		if p.User.Kind == identity.KindAgent {
			if assigned, err = access.StoreAssignments(q).AssignedSlugs(ctx, p.User.ID); err != nil {
				return err
			}
		}
		for _, slug := range slugs {
			ws, found, err := c.deps.Workspaces.Workspace(ctx, q, slug)
			if err != nil {
				return err
			}
			if !found || ws.Status == string(workspace.StatusArchived) {
				continue
			}
			k, err := counterOf(ctx, q, slug, 0, nil, nil)
			if err != nil {
				return err
			}
			byAuthor, err := c.deps.LandByAuthor(ctx, q, slug)
			if err != nil {
				return err
			}
			reader := inboxReader{c: c, q: q, query: iq, user: *p.User, counter: k,
				owns: k.owner == p.User.ID, byAuthor: byAuthor, assigned: slices.Contains(assigned, slug)}
			numbers, err := c.deps.Changes.DraftAndOpen(ctx, q, slug)
			if err != nil {
				return err
			}
			for _, number := range numbers {
				item, addressed, err := reader.item(ctx, slug, number)
				if err != nil {
					return err
				}
				if addressed {
					items = append(items, item)
				}
			}
			if ws.Status != string(workspace.StatusReady) {
				// It has no repository that can be read, and so no branch.
				continue
			}
			suspects, err := reader.suspects(ctx, slug)
			if err != nil {
				return err
			}
			items = append(items, suspects...)
		}
		return nil
	})
	return items, err
}

// inboxWorkspaces are the workspaces whose changes the caller of r is
// shown, and iq narrowed to what its token may see: those the caller can
// read, which for a token bound to a repository are those its binding
// covers. One bound to a task fork is shown the changes it contributes to
// the fork's parent, as their author: the token is the fork's, whatever
// else its user is to the parent.
func (c *Component) inboxWorkspaces(r *http.Request, iq inboxQuery) ([]string, inboxQuery, error) {
	ctx := r.Context()
	caller, ok := server.CallerOf(ctx)
	if !ok {
		return nil, iq, server.Internal("the inbox found no caller")
	}
	reads := access.CallerFrom(caller)
	var parent string
	if b, bound := access.BindingOf(r); bound {
		rec, _, err := access.RecordBySlug(ctx, c.deps.Store.Main(), b.Workspace)
		if err != nil {
			return nil, iq, err
		}
		if rec.Kind == access.KindFork {
			parent, iq.source = rec.ParentSlug, rec.Slug
			iq.roles = slices.DeleteFunc(slices.Clone(iq.roles), func(role string) bool { return role != roleAuthor })
			reads = access.Caller{UserID: caller.UserID}
		}
	}
	readable, err := c.deps.Readable(ctx, reads)
	if err != nil {
		return nil, iq, err
	}
	slugs := slices.Sorted(maps.Keys(readable.Entries))
	return slices.DeleteFunc(slugs, func(slug string) bool {
		return iq.source != "" && slug != parent || iq.workspace != "" && slug != iq.workspace
	}), iq, nil
}

// inboxReader decides what of the changes of one workspace is addressed to
// user, reading through q.
type inboxReader struct {
	c     *Component
	q     *sql.Tx
	query inboxQuery
	user  identity.User
	// counter knows who the approver forms of the workspace name.
	counter *counter
	// owns is whether the user owns the workspace, byAuthor its effective
	// land.by_author, and assigned whether the user is an agent assigned to
	// it.
	owns, byAuthor, assigned bool
}

// item is the entry of the change number of the workspace slug, and
// whether it has a reason the query keeps.
func (i inboxReader) item(ctx context.Context, slug string, number int64) (inboxItem, bool, error) {
	changes := i.c.deps.Changes
	ch, err := changes.ReadChange(ctx, i.q, slug, number)
	if err != nil {
		return inboxItem{}, false, err
	}
	if !i.query.admits(ch) {
		return inboxItem{}, false, nil
	}
	if ch, err = changes.WithNext(ctx, i.q, ch); err != nil || ch.Next == nil {
		return inboxItem{}, false, err
	}
	return i.entry(ctx, ch, *ch.Next)
}

// suspects are the entries of the landed changes of the workspace slug that
// can have broken their target branch: somebody has to act on those, and on
// none of the changes that wait for the branch. One that a landed change
// reverts is done with, and so is a branch that was deleted, on which no
// commit can be reported any more.
func (i inboxReader) suspects(ctx context.Context, slug string) ([]inboxItem, error) {
	rev, err := i.c.governing(ctx, i.q, slug)
	if err != nil {
		return nil, err
	}
	reds, err := i.c.redRules(ctx, i.q, &rev.Document, slug, "")
	if err != nil {
		return nil, err
	}
	if len(reds) == 0 {
		return nil, nil
	}
	repo, err := i.c.deps.Repos(ctx, slug)
	if err != nil {
		return nil, err
	}
	reasons := map[int64][]change.Reason{}
	for _, r := range reds {
		_, exists, err := repo.ResolveBranch(ctx, r.red.Branch)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		for _, number := range r.red.changes() {
			broken := RedBranch{Checks: r.red.suspecting(number)}
			reasons[number] = append(reasons[number], change.Reason{Kind: reasonBrokeBranch, Who: change.WhoAuthor,
				Rule: r.Name, Branch: r.red.Branch, Checks: broken.Failed(), SHA: broken.Checks[0].FirstRed})
		}
	}
	var items []inboxItem
	for _, number := range slices.Sorted(maps.Keys(reasons)) {
		ch, err := i.c.deps.Changes.ReadChange(ctx, i.q, slug, number)
		if err != nil {
			return nil, err
		}
		reverted, err := i.c.deps.Changes.RevertLanded(ctx, i.q, slug, number)
		if err != nil {
			return nil, err
		}
		about := slices.DeleteFunc(reasons[number], func(r change.Reason) bool { return r.Branch != ch.TargetBranch })
		if reverted || len(about) == 0 || !i.query.admits(ch) {
			continue
		}
		item, addressed, err := i.entry(ctx, ch, change.NextMove{Who: change.WhoAuthor, Reasons: about})
		if err != nil {
			return nil, err
		}
		if addressed {
			items = append(items, item)
		}
	}
	return items, nil
}

// admits reports whether ch is of the session and from the source the query
// is narrowed to.
func (q inboxQuery) admits(ch change.Change) bool {
	return (q.source == "" || ch.Source.WorkspaceSlug == q.source) &&
		(q.session == "" || slices.Contains(ch.Sessions, q.session))
}

// entry is the entry of ch, which waits for next, and whether it has a
// reason the query keeps.
func (i inboxReader) entry(ctx context.Context, ch change.Change, next change.NextMove) (inboxItem, bool, error) {
	item := inboxItem{
		Workspace: ch.WorkspaceSlug, Number: ch.Number, Ref: ch.Ref, Title: ch.Title, Version: ch.Version, HeadSHA: ch.HeadSHA,
		Author: ch.Author, SessionID: ch.SessionID, As: []string{}, Who: next.Who,
	}
	authorLands, err := i.authorLands(ctx, ch)
	if err != nil {
		return inboxItem{}, false, err
	}
	as := map[string]bool{}
	for _, reason := range next.Reasons {
		kept := false
		for _, role := range i.query.roles {
			addressed, err := i.addressed(ctx, ch, authorLands, reason, role)
			if err != nil {
				return inboxItem{}, false, err
			}
			if addressed {
				kept, as[role] = true, true
			}
		}
		if kept {
			item.Reasons = append(item.Reasons, reason)
			item.Now = item.Now || reason.Who == next.Who
		}
	}
	if len(item.Reasons) == 0 || i.query.now && !item.Now {
		return inboxItem{}, false, nil
	}
	for _, role := range inboxRoles {
		if as[role] {
			item.As = append(item.As, role)
		}
	}
	item.recorded, err = i.c.recordedAt(ctx, i.q, ch)
	return item, err == nil, err
}

// authorLands reports whether the author of ch may land it with what has to
// land below it, by the rule of the lands: while land.by_author is on, when
// every one of those changes is theirs. Otherwise the land is the owner's.
func (i inboxReader) authorLands(ctx context.Context, ch change.Change) (bool, error) {
	if !i.byAuthor || ch.Author.ActorID == nil {
		return false, nil
	}
	seen := map[int64]bool{ch.Number: true}
	for link := ch.DependsOn; link != nil && !seen[*link]; {
		seen[*link] = true
		below, err := i.c.deps.Changes.ReadChange(ctx, i.q, ch.WorkspaceSlug, *link)
		switch {
		case errors.Is(err, change.ErrChangeNotFound):
			return true, nil
		case err != nil:
			return false, err
		case below.State == change.StateLanded:
			return true, nil
		case below.Author.ActorID == nil || *below.Author.ActorID != *ch.Author.ActorID:
			return false, nil
		}
		link = below.DependsOn
	}
	return true, nil
}

// addressed reports whether the reason of the change ch, which its author
// may land or not, is addressed to the user in role.
func (i inboxReader) addressed(ctx context.Context, ch change.Change, authorLands bool, reason change.Reason, role string) (bool, error) {
	switch role {
	case roleAuthor:
		return ch.Author.ActorID != nil && *ch.Author.ActorID == i.user.ID &&
			(reason.Who == change.WhoAuthor || reason.Kind == reasonLand && (i.owns || authorLands)), nil
	case roleReviewer:
		return i.assigned && reason.Kind == reasonVerdict && reason.Agent == i.user.Username, nil
	case roleApprover:
		switch reason.Kind {
		case reasonApproval:
			return i.owesApproval(ctx, ch, reason.Approvers)
		case reasonQuestion:
			// It waits for an answer, also of who has approved already.
			return i.approves(ctx, reason.Approvers)
		}
		return false, nil
	case roleOwner:
		return i.owns && (reason.Kind == reasonBlocked || reason.Kind == reasonBrokeBranch || reason.Kind == reasonLand && !authorLands ||
			reason.Kind == reasonConfirm && reason.Who == change.WhoPerson), nil
	case roleReporter:
		return reason.Kind == reasonConfirm && reason.Reporter == i.user.Username, nil
	}
	return false, nil
}

// approves reports whether the user is among approvers, by the rule that
// counts verdicts.
func (i inboxReader) approves(ctx context.Context, approvers []string) (bool, error) {
	v, pool, err := i.counter.known(ctx, verdict{UserID: i.user.ID, Username: i.user.Username})
	return err == nil && isApprover(v, approvers, pool), err
}

// owesApproval reports whether the user is among approvers and has not
// approved the change's current version.
func (i inboxReader) owesApproval(ctx context.Context, ch change.Change, approvers []string) (bool, error) {
	if ok, err := i.approves(ctx, approvers); err != nil || !ok {
		return false, err
	}
	given, err := readVerdicts(ctx, i.q, ch.WorkspaceSlug, ch.Number, verdictFilter{Version: ch.Version})
	return !slices.ContainsFunc(given, func(v storedVerdict) bool {
		return v.UserID == i.user.ID && v.Verdict == verdictApprove
	}), err
}
