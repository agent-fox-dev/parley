package policy

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/store"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// eventReviewRequested is the type of the event that tells an agent a
// version of a change waits for its verdict.
const eventReviewRequested = "parley.change.review_requested"

// waitingAgent is a username a landing waits for, with the rules of the
// requirements in which its entry is pending, in the landing's order.
type waitingAgent struct {
	Username string
	Rules    []string
}

// waitingAgents are the usernames whose entry of agents is pending in a
// requirement of the landing l, in the order the landing first names them.
// The landing's status is not read: a blocked or ready landing may still
// list pending entries, and what they mean is the caller's to decide.
func waitingAgents(l change.Landing) ([]waitingAgent, error) {
	var out []waitingAgent
	at := map[string]int{}
	for _, raw := range l.Requirements {
		var req Requirement
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("decode a requirement of the landing: %w", err)
		}
		for _, a := range req.Agents {
			if a.Status != agentPending {
				continue
			}
			i, seen := at[a.Username]
			if !seen {
				i, at[a.Username] = len(out), len(out)
				out = append(out, waitingAgent{Username: a.Username})
			}
			out[i].Rules = append(out[i].Rules, req.Rule)
		}
	}
	return out, nil
}

// requestReviews writes, in tx, the transaction that stored the landing of
// the change ch, read after that store, one parley.change.review_requested
// event for each agent the landing waits for that was not yet asked for
// the change's current version, and records that it was. It writes nothing
// unless the change is open, its landing pending and its target a
// repository: a draft, a blocked or ready landing and a closed change wait
// for nobody, and a task fork has no policy.
//
// An entry is asked only while its username names an agent assigned to the
// target workspace, as the evidence resolves it (access.AssignedAgent): any other
// names nobody who could read the change. The record is by the agent's
// user id and not read from the event log, so that an agent is asked once
// for a version past the log's retention, and an agent created later under
// a deleted agent's username is asked for itself. The event is the hub's
// act, with no actor id and no session, whoever caused the store.
//
// The error of the record and of the event is returned unchanged, so that
// the landing is not stored without the request it owes.
func (c *Component) requestReviews(ctx context.Context, tx *sql.Tx, ch change.Change) error {
	if !waitsForVerdicts(ch) {
		return nil
	}
	waiting, err := waitingAgents(ch.Landing)
	if err != nil || len(waiting) == 0 {
		return err
	}
	w, found, err := c.deps.Workspaces.Workspace(ctx, tx, ch.WorkspaceSlug)
	if err != nil || (found && w.Kind == access.KindFork) {
		return err
	}
	slug := ch.WorkspaceSlug
	for _, a := range waiting {
		id, assigned, err := access.AssignedAgent(ctx, tx, slug, a.Username)
		if err != nil {
			return err
		}
		if !assigned {
			continue
		}
		// Write transactions run one at a time, so the conflict clause is
		// the whole check that the agent was asked for this version.
		res, err := tx.ExecContext(ctx, `INSERT INTO change_review_requests (workspace_slug, number, version, agent_id, requested_at)
VALUES (?, ?, ?, ?, ?) ON CONFLICT (workspace_slug, number, version, agent_id) DO NOTHING`,
			slug, ch.Number, ch.Version, id, c.deps.Now().UnixNano())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if _, err := c.deps.Events.Emit(ctx, tx, event.Input{
			Type: eventReviewRequested, Workspace: &slug, ActorType: event.ActorSystem,
			ResourceType: "change", ResourceID: strconv.FormatInt(ch.Number, 10),
			Metadata: map[string]any{"number": ch.Number, "ref": ch.Ref, "version": ch.Version, "head_sha": ch.HeadSHA,
				"agent": a.Username, "agent_id": id, "rules": a.Rules},
		}); err != nil {
			return err
		}
	}
	return nil
}

// waitsForVerdicts reports whether the change ch waits for anybody's
// verdict: it is open and its landing pending. A draft, a blocked or ready
// landing and a closed change wait for nobody.
func waitsForVerdicts(ch change.Change) bool {
	return ch.State == change.StateOpen && ch.Landing.Status == change.LandingPending
}

// LandingObserver returns the observer of the landings the change
// component stores: those it derives from the landing evaluator, for a new
// version, the first of an open included, for a move between draft and
// open, a retarget and a restore, and when a mergeability check finds the
// target branch gone or there again, and those a re-evaluation of the
// policy's own stores with SetLanding. It is told once for an operation,
// of the change as the operation leaves it. It asks the agents such a
// landing waits for (requestReviews).
func (c *Component) LandingObserver() change.LandingObserver { return reviewRequester{c} }

// reviewRequester asks the agents a landing the change component stored
// waits for.
type reviewRequester struct{ c *Component }

func (o reviewRequester) LandingStored(ctx context.Context, tx *sql.Tx, ch change.Change) error {
	return o.c.requestReviews(ctx, tx, ch)
}

// reviewRequestItem is an entry of GET /user/review-requests: a change
// whose current version waits for the caller, with the rules of the
// requirements in which the caller's entry is pending, in the landing's
// order.
type reviewRequestItem struct {
	Workspace string   `json:"workspace"`
	Number    int64    `json:"number"`
	Ref       string   `json:"ref"`
	Version   int64    `json:"version"`
	HeadSHA   string   `json:"head_sha"`
	Rules     []string `json:"rules"`

	// recorded is the instant the current version was recorded, which the
	// list is ordered by and the entry does not show.
	recorded int64
}

// recordedPosition is the place of a change in a list that begins with the
// one whose current version was recorded first: that instant, then its
// workspace and number.
type recordedPosition struct {
	Recorded  int64  `json:"t"`
	Workspace string `json:"w"`
	Number    int64  `json:"n"`
}

func (i reviewRequestItem) position() recordedPosition {
	return recordedPosition{Recorded: i.recorded, Workspace: i.Workspace, Number: i.Number}
}

func (p recordedPosition) compare(o recordedPosition) int {
	return cmp.Or(cmp.Compare(p.Recorded, o.Recorded), cmp.Compare(p.Workspace, o.Workspace), cmp.Compare(p.Number, o.Number))
}

// recordedAt is the instant the current version of the change ch, read
// through q, was recorded.
func (c *Component) recordedAt(ctx context.Context, q Querier, ch change.Change) (int64, error) {
	v, found, err := c.deps.Changes.ReadVersion(ctx, q, ch.WorkspaceSlug, ch.Number, ch.Version)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("%s has no record of its current version %d", ch.Ref, ch.Version)
	}
	return v.CreatedAt.UnixNano(), nil
}

// recordedPage is the page a request asks for of a list in the order of
// recordedPosition, and the place it goes on after, nil for the first.
type recordedPage struct {
	page  server.Page
	after *recordedPosition
}

// readRecordedPage reads the page r asks for.
func readRecordedPage(r *http.Request) (recordedPage, error) {
	page, err := server.ReadPage(r)
	if err != nil {
		return recordedPage{}, err
	}
	var after recordedPosition
	resumed, err := page.After(&after)
	if err != nil || !resumed {
		return recordedPage{page: page}, err
	}
	return recordedPage{page: page, after: &after}, nil
}

// writeRecordedPage answers the page of items, which are in no order.
func writeRecordedPage[T interface{ position() recordedPosition }](w http.ResponseWriter, p recordedPage, items []T) error {
	slices.SortFunc(items, func(a, b T) int { return a.position().compare(b.position()) })
	if p.after != nil {
		items = slices.DeleteFunc(items, func(i T) bool { return i.position().compare(*p.after) <= 0 })
	}
	return server.WritePage(w, p.page, items, func(i T) any { return i.position() })
}

// listReviewRequests answers GET /user/review-requests: a page of the
// changes that wait for the caller, the one whose current version was
// recorded first at the head, then by workspace and number. It is read
// from the stored landings and not from the requests written, so that it
// holds a change exactly while it waits: again after the agent withdrew
// its verdict, although it is not asked twice for a version, and no
// longer once the change is a draft, blocked or closed, or the agent's
// assignment is gone.
//
// Only an agent is waited for, so a person gets an empty page, whatever a
// policy names. A token bound to a workspace gets the entries of the
// workspaces its binding covers. The page is read first, so a bad limit or
// cursor is 400 whoever calls.
func (c *Component) listReviewRequests(w http.ResponseWriter, r *http.Request) error {
	page, err := readRecordedPage(r)
	if err != nil {
		return err
	}
	var items []reviewRequestItem
	if p, ok := identity.PrincipalOf(r.Context()); ok && p.User != nil && p.User.Kind == identity.KindAgent {
		if items, err = c.waitingFor(r, *p.User); err != nil {
			return err
		}
	}
	return writeRecordedPage(w, page, items)
}

// waitingFor are the entries of the changes that wait for the agent, the
// caller of r, in no order: the open changes with a pending landing, in
// the workspaces the agent is assigned to and the caller can read, which
// for a token bound to a workspace are those its binding covers, in which
// an entry of the agent's username is pending. A workspace that is
// archived is left out, since no verdict is taken there while it is, and
// so is one whose record is gone.
//
// It reads one snapshot of the store, so that a change or a workspace
// deleted while it reads is listed whole or not at all.
func (c *Component) waitingFor(r *http.Request, agent identity.User) ([]reviewRequestItem, error) {
	ctx := r.Context()
	caller, ok := server.CallerOf(ctx)
	if !ok {
		return nil, server.Internal("the review-requests list found no caller")
	}
	readable, err := c.deps.Readable(ctx, access.CallerFrom(caller))
	if err != nil {
		return nil, err
	}
	var items []reviewRequestItem
	err = store.ReadTx(ctx, c.deps.Store.Main(), func(q *sql.Tx) error {
		slugs, err := access.StoreAssignments(q).AssignedSlugs(ctx, agent.ID)
		if err != nil {
			return err
		}
		for _, slug := range slugs {
			if !readable.Contains(slug) {
				continue
			}
			ws, found, err := c.deps.Workspaces.Workspace(ctx, q, slug)
			if err != nil {
				return err
			}
			if !found || ws.Status == string(workspace.StatusArchived) {
				continue
			}
			numbers, err := c.deps.Changes.DraftAndOpen(ctx, q, slug)
			if err != nil {
				return err
			}
			for _, number := range numbers {
				item, waits, err := c.waitingItem(ctx, q, slug, number, agent.Username)
				if err != nil {
					return err
				}
				if waits {
					items = append(items, item)
				}
			}
		}
		return nil
	})
	return items, err
}

// waitingItem is the entry of the change number of the workspace slug,
// read through q, and whether the change waits for the agent username.
func (c *Component) waitingItem(ctx context.Context, q *sql.Tx, slug string, number int64, username string) (reviewRequestItem, bool, error) {
	ch, err := c.deps.Changes.ReadChange(ctx, q, slug, number)
	if err != nil || !waitsForVerdicts(ch) {
		return reviewRequestItem{}, false, err
	}
	waiting, err := waitingAgents(ch.Landing)
	if err != nil {
		return reviewRequestItem{}, false, err
	}
	i := slices.IndexFunc(waiting, func(a waitingAgent) bool { return a.Username == username })
	if i < 0 {
		return reviewRequestItem{}, false, nil
	}
	recorded, err := c.recordedAt(ctx, q, ch)
	if err != nil {
		return reviewRequestItem{}, false, err
	}
	return reviewRequestItem{
		Workspace: ch.WorkspaceSlug, Number: ch.Number, Ref: ch.Ref, Version: ch.Version, HeadSHA: ch.HeadSHA,
		Rules: waiting[i].Rules, recorded: recorded,
	}, true, nil
}
