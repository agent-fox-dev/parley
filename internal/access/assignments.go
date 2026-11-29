package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
	"github.com/agent-fox-dev/parley/internal/store"
)

// Assignment is a workspace owner's grant that lets one agent read the
// repository WorkspaceSlug and its task forks. UserID is the agent's id and
// AssignedBy the id of the user whose credential assigned it, "" for the
// admin token; the store keeps "" as NULL. Username is the agent's username
// where a read joins the users (ListAssignments) and "" elsewhere; it is not
// stored. CreatedAt is kept to the nanosecond.
type Assignment struct {
	WorkspaceSlug string
	UserID        string
	Username      string
	AssignedBy    string
	CreatedAt     time.Time
}

// ErrDuplicateAssignment is returned by InsertAssignment when the user is
// assigned to the workspace already.
var ErrDuplicateAssignment = errors.New("the user is assigned to this workspace already")

// AssignmentsStep creates the assignments of agents to workspaces in the
// transactional store, one row per workspace and agent. No column carries a
// foreign key, as the workspace records carry none: the rows of a deleted
// workspace or agent are removed by the removers, which also write the
// events of a removal, and the assigning user's id is kept when that user is
// deleted, as a workspace keeps its owner's id.
var AssignmentsStep = store.Step{
	Name:   "workspace_agent_assignments",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
CREATE TABLE workspace_agent_assignments (
	workspace_slug TEXT NOT NULL,
	user_id        TEXT NOT NULL,
	assigned_by    TEXT,
	created_at     INTEGER NOT NULL,
	PRIMARY KEY (workspace_slug, user_id)
);
CREATE INDEX workspace_agent_assignments_user ON workspace_agent_assignments (user_id);`)
		return err
	},
}

// InsertAssignment stores a in tx. It returns ErrDuplicateAssignment, and
// writes nothing, when the user is assigned to the workspace already. That
// the workspace is a repository and the user an agent is the caller's to
// check.
func InsertAssignment(ctx context.Context, tx *sql.Tx, a Assignment) error {
	res, err := tx.ExecContext(ctx, `
INSERT INTO workspace_agent_assignments (workspace_slug, user_id, assigned_by, created_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (workspace_slug, user_id) DO NOTHING`,
		a.WorkspaceSlug, a.UserID, store.NullString(a.AssignedBy), a.CreatedAt.UnixNano())
	if err != nil {
		return fmt.Errorf("insert the assignment of %q to %q: %w", a.UserID, a.WorkspaceSlug, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("insert the assignment of %q to %q: %w", a.UserID, a.WorkspaceSlug, err)
	}
	if n == 0 {
		return fmt.Errorf("insert the assignment of %q to %q: %w", a.UserID, a.WorkspaceSlug, ErrDuplicateAssignment)
	}
	return nil
}

// AssignedAgent is the id of the user of kind agent whose username is
// exactly username and who is assigned to the workspace slug, read through
// q, so that a read inside the transaction that removes an assignment or
// deletes an agent no longer finds it. found is false when nobody has the
// username, when its user is a person, and when the agent is not assigned
// to slug. It reads the users identity keeps, so it needs a store that
// holds them.
func AssignedAgent(ctx context.Context, q Querier, slug, username string) (id string, found bool, err error) {
	err = q.QueryRowContext(ctx, `
SELECT u.id FROM users u JOIN workspace_agent_assignments a ON a.user_id = u.id
WHERE u.username = ? AND u.kind = ? AND a.workspace_slug = ?`, username, identity.KindAgent, slug).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the assigned agent %q: %w", username, err)
	}
	return id, true, nil
}

// AssignmentOf reads the assignment of the user userID to the workspace
// slug, without the username. No such assignment is found = false with a nil
// error.
func AssignmentOf(ctx context.Context, q Querier, slug, userID string) (Assignment, bool, error) {
	a := Assignment{WorkspaceSlug: slug, UserID: userID}
	var by sql.NullString
	var created int64
	err := q.QueryRowContext(ctx, `
SELECT assigned_by, created_at FROM workspace_agent_assignments
WHERE workspace_slug = ? AND user_id = ?`, slug, userID).Scan(&by, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Assignment{}, false, nil
	}
	if err != nil {
		return Assignment{}, false, fmt.Errorf("read an assignment: %w", err)
	}
	a.AssignedBy, a.CreatedAt = by.String, time.Unix(0, created).UTC()
	return a, true, nil
}

// ListAssignments lists up to limit assignments to the workspace slug, with
// the usernames of their agents and ordered by them, those after the
// username after ("" for the first). It reads the users identity keeps, so
// it needs a store that holds them.
func ListAssignments(ctx context.Context, q Querier, slug, after string, limit int) ([]Assignment, error) {
	rows, err := q.QueryContext(ctx, `
SELECT a.user_id, u.username, a.assigned_by, a.created_at
FROM workspace_agent_assignments a JOIN users u ON u.id = a.user_id
WHERE a.workspace_slug = ? AND u.username > ?
ORDER BY u.username LIMIT ?`, slug, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list the assignments of a workspace: %w", err)
	}
	defer rows.Close()
	var list []Assignment
	for rows.Next() {
		a := Assignment{WorkspaceSlug: slug}
		var by sql.NullString
		var created int64
		if err := rows.Scan(&a.UserID, &a.Username, &by, &created); err != nil {
			return nil, fmt.Errorf("list the assignments of a workspace: %w", err)
		}
		a.AssignedBy, a.CreatedAt = by.String, time.Unix(0, created).UTC()
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the assignments of a workspace: %w", err)
	}
	return list, nil
}

// CountAssignments counts the assignments to the workspace slug.
func CountAssignments(ctx context.Context, q Querier, slug string) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM workspace_agent_assignments WHERE workspace_slug = ?`, slug).Scan(&n); err != nil {
		return 0, fmt.Errorf("count the assignments of a workspace: %w", err)
	}
	return n, nil
}

// DeleteAssignment removes, in tx, the assignment of the user userID to the
// workspace slug, and reports whether there was one.
func DeleteAssignment(ctx context.Context, tx *sql.Tx, slug, userID string) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM workspace_agent_assignments WHERE workspace_slug = ? AND user_id = ?`, slug, userID)
	if err != nil {
		return false, fmt.Errorf("delete the assignment of %q to %q: %w", userID, slug, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete the assignment of %q to %q: %w", userID, slug, err)
	}
	return n > 0, nil
}

// Assignments is what the rule asks about the assignments of agents to
// repositories. The hub wires the store, and a test can stub it.
type Assignments interface {
	// Assigned reports whether the user userID is assigned to the workspace
	// slug.
	Assigned(ctx context.Context, userID, slug string) (bool, error)
	// AssignedSlugs returns the slugs of the workspaces the user userID is
	// assigned to, in order. A slug in it may have no record any more.
	AssignedSlugs(ctx context.Context, userID string) ([]string, error)
}

// StoreAssignments returns the Assignments that reads the assignments
// through q.
func StoreAssignments(q Querier) Assignments {
	return storeAssignments{q: q}
}

// storeAssignments reads the assignments of AssignmentsStep.
type storeAssignments struct{ q Querier }

func (s storeAssignments) Assigned(ctx context.Context, userID, slug string) (bool, error) {
	_, found, err := AssignmentOf(ctx, s.q, slug, userID)
	return found, err
}

func (s storeAssignments) AssignedSlugs(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.q.QueryContext(ctx, `
SELECT workspace_slug FROM workspace_agent_assignments WHERE user_id = ? ORDER BY workspace_slug`, userID)
	if err != nil {
		return nil, fmt.Errorf("list the assignments of a user: %w", err)
	}
	defer rows.Close()
	var slugs []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, fmt.Errorf("list the assignments of a user: %w", err)
		}
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the assignments of a user: %w", err)
	}
	return slugs, nil
}

// maxAssignments is the most agents one workspace can have assigned.
const maxAssignments = 20

// The messages of the assignment routes' own refusals. Each is the one
// message of its cases, so that an answer does not tell a person from a
// username nobody has, or either from an agent that is not assigned.
const (
	msgNoAgent         = "agent not found"
	msgNoAssignment    = "assignment not found"
	msgForkAssignments = "a task fork has no assignments of its own: it follows its parent"
)

// errNoAssignmentEmitter is an assignment route served by a service bound
// without an event emitter: a fault of the wiring, refused rather than
// changing who reads a workspace without its event.
var errNoAssignmentEmitter = errors.New("the access service has no event emitter to record the assignment")

// AssignmentObserver is told, in the transaction tx that changed them, that
// the assignments of agents to the workspace slug changed: one was stored or
// removed. It reads through tx, so it sees the assignments as they will be
// committed. An error rolls the whole change back.
type AssignmentObserver func(ctx context.Context, tx *sql.Tx, slug string) error

// assignmentObservers are the observers registered on a Service, in
// registration order. They are kept on the Service, not in the package, so
// that two services, such as two hubs in one test binary, do not share them,
// and not in its Deps, which Bind replaces after they were registered
// (docs/adr/08-register-the-push-collaborators-on-the-ref-writer.md).
type assignmentObservers struct {
	mu  sync.Mutex
	fns []AssignmentObserver
}

// AddAssignmentObserver adds fn to the observers told of a changed
// assignment, after those added before it. A package whose data depends on
// who is assigned to a workspace adds its observer while the hub is
// composed, before any request; with none added, nothing is told.
func (s *Service) AddAssignmentObserver(fn AssignmentObserver) {
	s.observers.mu.Lock()
	defer s.observers.mu.Unlock()
	s.observers.fns = append(s.observers.fns, fn)
}

// assignmentsChanged tells every observer, in registration order, that the
// assignments to the workspace slug changed in tx, and stops at the first
// error. It is called after the row and its event are written, so that an
// observer reads the assignments as the transaction leaves them. The error
// is returned as text only, not wrapped: whatever an observer returns, a
// not-found or an API error included, it is the hub's failure and the
// request answers 500 internal.
func (s *Service) assignmentsChanged(ctx context.Context, tx *sql.Tx, slug string) error {
	s.observers.mu.Lock()
	fns := slices.Clone(s.observers.fns)
	s.observers.mu.Unlock()
	for _, fn := range fns {
		if err := fn(ctx, tx, slug); err != nil {
			return fmt.Errorf("tell the observers of the assignments to %q: %s", slug, err)
		}
	}
	return nil
}

// AssignmentRoutes are the routes of the assignments of agents to a
// repository workspace: PUT /workspaces/:slug/agents/:username, which
// assigns an agent, and DELETE of the same, which removes the assignment,
// both for a caller who may change the workspace, with the scope
// workspaces:write, and closed to every bound token (MarkRefusesBound), so
// that a bound token cannot change who reads the workspace it is confined
// to; and GET /workspaces/:slug/agents, which lists them to every caller who
// reads the workspace, with the scope workspaces:read.
func (s *Service) AssignmentRoutes() []server.Route {
	change := map[string]string{MarkNeed: string(NeedWrite), MarkRefusesBound: ""}
	return []server.Route{
		{Method: http.MethodPut, Pattern: workspaceRoute + "/agents/:username", Scope: "workspaces:write",
			Marks: change, Handler: s.assignAgent},
		{Method: http.MethodGet, Pattern: workspaceRoute + "/agents", Scope: "workspaces:read",
			Marks: map[string]string{MarkNeed: string(NeedRead)}, Handler: s.listAssignments},
		{Method: http.MethodDelete, Pattern: workspaceRoute + "/agents/:username", Scope: "workspaces:write",
			Marks: change, Handler: s.unassignAgent},
	}
}

// assignmentItem is an assignment as the routes answer it.
type assignmentItem struct {
	Username   string       `json:"username"`
	UserID     string       `json:"user_id"`
	AssignedBy *string      `json:"assigned_by"`
	CreatedAt  timefmt.Time `json:"created_at"`
}

// itemOf is a, which carries its agent's username, as the routes answer it:
// the admin token's assignment has no assigning user.
func itemOf(a Assignment) assignmentItem {
	item := assignmentItem{Username: a.Username, UserID: a.UserID, CreatedAt: timefmt.Time(a.CreatedAt)}
	if a.AssignedBy != "" {
		item.AssignedBy = &a.AssignedBy
	}
	return item
}

// assignmentPosition is the position of an assignment in the list of a
// workspace's assignments, which is ordered by the agent's username.
type assignmentPosition struct {
	Username string `json:"u"`
}

// assignedWorkspace returns the repository the pipeline's checks granted the
// caller of an assignment route. A task fork is 400 invalid_request on every
// one of them: a fork has no assignments of its own, and its parent's routes
// are the one place to look.
func (s *Service) assignedWorkspace(r *http.Request) (Record, error) {
	d, ok := DecisionOf(r)
	if !ok {
		return Record{}, errors.New("an assignment route was reached without an access decision")
	}
	if d.Record.Kind == KindFork {
		return Record{}, server.InvalidRequest(msgForkAssignments)
	}
	if s.deps.Store == nil {
		return Record{}, errNoStore
	}
	return d.Record, nil
}

// assignAgent answers PUT /workspaces/:slug/agents/:username, after the
// pipeline's checks have granted the caller write access to the workspace.
// Its refusals come in a fixed order, so that an answer tells nothing of an
// agent to a caller who may not assign: a task fork 400, an archived
// workspace 409 workspace_archived, a username that is not exactly that of
// an agent 404, the same for a person and for nobody. Then an agent that is
// assigned already is answered 200 with the stored assignment, also at the
// limit, with nothing written; a workspace with maxAssignments agents is 409
// conflict; and else the assignment is stored with the instant of the
// request and the caller's user, and answered 201. A blocked agent is
// assigned like any other: a block acts where its tokens authenticate.
// Assignment and event are written in one transaction, which also makes the
// checks and the insert one step, and the assignment observers are told in
// it once both are written, so a failure of any of them leaves nothing and
// is answered 500. An assignment that was there already tells no observer.
// The workspace's record is read again in that transaction, since the one
// of the access decision was read before it: a workspace deleted since then
// is the 404 of a slug with no workspace, so that no assignment outlives
// its workspace to be found by the next one with the slug, and one archived
// since then is the 409 of an archived one.
func (s *Service) assignAgent(w http.ResponseWriter, r *http.Request) error {
	granted, err := s.assignedWorkspace(r)
	if err != nil {
		return err
	}
	by, err := actorOf(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	status := http.StatusOK
	var a Assignment
	err = s.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		rec, found, err := RecordBySlug(ctx, tx, granted.Slug)
		if err != nil {
			return err
		}
		if !found || rec.Kind != KindRepository {
			return server.NotFound(msgNotFound)
		}
		if rec.Status == StatusArchived {
			return server.WorkspaceArchived(msgArchived)
		}
		u, err := identity.UserByUsername(ctx, tx, server.Param(r, "username"))
		if errors.Is(err, identity.ErrNotFound) || err == nil && u.Kind != identity.KindAgent {
			return server.NotFound(msgNoAgent)
		}
		if err != nil {
			return err
		}
		if a, found, err = AssignmentOf(ctx, tx, rec.Slug, u.ID); err != nil {
			return err
		}
		a.Username = u.Username
		if found {
			return nil
		}
		n, err := CountAssignments(ctx, tx, rec.Slug)
		if err != nil {
			return err
		}
		if n >= maxAssignments {
			return server.Conflict(fmt.Sprintf("the workspace has %d assigned agents, the most a workspace can have", maxAssignments))
		}
		a = Assignment{WorkspaceSlug: rec.Slug, UserID: u.ID, Username: u.Username, AssignedBy: by.id, CreatedAt: s.now()}
		if err := InsertAssignment(ctx, tx, a); err != nil {
			return err
		}
		status = http.StatusCreated
		if err := s.emitAssignment(ctx, tx, AssignEventType, rec.Slug, by, u.Username, u.ID); err != nil {
			return err
		}
		return s.assignmentsChanged(ctx, tx, rec.Slug)
	})
	if err != nil {
		return err
	}
	server.WriteJSON(w, status, itemOf(a))
	return nil
}

// listAssignments answers GET /workspaces/:slug/agents, after the
// pipeline's checks have granted the caller read access to the workspace: a
// page of its assignments, by the agents' usernames, each as assignAgent
// answers it. An archived workspace is listed like any other. The page is
// read first, so a bad limit or cursor is 400 whatever the workspace is.
func (s *Service) listAssignments(w http.ResponseWriter, r *http.Request) error {
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	// The first page starts after "", which no username is.
	var after assignmentPosition
	if _, err := page.After(&after); err != nil {
		return err
	}
	rec, err := s.assignedWorkspace(r)
	if err != nil {
		return err
	}
	list, err := ListAssignments(r.Context(), s.deps.Store.Main(), rec.Slug, after.Username, page.Limit+1)
	if err != nil {
		return err
	}
	items := make([]assignmentItem, len(list))
	for i, a := range list {
		items[i] = itemOf(a)
	}
	return server.WritePage(w, page, items, func(item assignmentItem) any { return assignmentPosition{Username: item.Username} })
}

// unassignAgent answers DELETE /workspaces/:slug/agents/:username, after
// the pipeline's checks have granted the caller write access to the
// workspace: it removes the assignment of the agent with exactly that
// username and answers 204. An agent that is not assigned, a person and a
// username nobody has are one 404: each is no such assignment. It works on
// an archived workspace, since it takes access away, and an owner must be
// able to shut a reviewer out of one; what the assignment observers write
// there is theirs, as the landings of the workspace's draft and open
// changes, which are evaluated again without the agent.
// Removal and event are written in one transaction, and the assignment
// observers are told in it once both are written, so a failure of any of
// them leaves the assignment and is answered 500.
func (s *Service) unassignAgent(w http.ResponseWriter, r *http.Request) error {
	rec, err := s.assignedWorkspace(r)
	if err != nil {
		return err
	}
	by, err := actorOf(r)
	if err != nil {
		return err
	}
	ctx, username := r.Context(), server.Param(r, "username")
	err = s.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		var id string
		err := tx.QueryRowContext(ctx, `
SELECT a.user_id FROM workspace_agent_assignments a JOIN users u ON u.id = a.user_id
WHERE a.workspace_slug = ? AND u.username = ?`, rec.Slug, username).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return server.NotFound(msgNoAssignment)
		}
		if err != nil {
			return fmt.Errorf("read the assignment of %q to %q: %w", username, rec.Slug, err)
		}
		if _, err := DeleteAssignment(ctx, tx, rec.Slug, id); err != nil {
			return err
		}
		if err := s.emitAssignment(ctx, tx, UnassignEventType, rec.Slug, by, username, id); err != nil {
			return err
		}
		return s.assignmentsChanged(ctx, tx, rec.Slug)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// assignmentActor is who an assignment event names as its actor: the type of
// a credential as the event component names it, and the user it acts for,
// "" for a credential of no user.
type assignmentActor struct{ kind, id string }

// actorOf is the caller of r as the actor of an assignment event: the admin
// token without a user, or a user's credential with its user.
func actorOf(r *http.Request) (assignmentActor, error) {
	p, ok := identity.PrincipalOf(r.Context())
	switch {
	case ok && p.Type == identity.TypeAdmin:
		return assignmentActor{kind: actorAdminToken}, nil
	case ok && p.User != nil:
		return assignmentActor{kind: p.Type, id: p.User.ID}, nil
	}
	return assignmentActor{}, errors.New("an assignment route was reached without a caller")
}

// emitAssignment records, in tx, the event eventType of the agent agentID,
// whose username is username, on the workspace slug, with by as its actor,
// so that the event commits or rolls back with the change it reports. An
// emitter's failure is returned, and fails the caller's transaction.
func (s *Service) emitAssignment(ctx context.Context, tx *sql.Tx, eventType, slug string, by assignmentActor, username, agentID string) error {
	if s.deps.Events == nil {
		return errNoAssignmentEmitter
	}
	if err := s.deps.Events.Emit(ctx, tx, assignmentEvent(eventType, slug, by, username, agentID)); err != nil {
		return fmt.Errorf("record %s of %q on %q: %w", eventType, username, slug, err)
	}
	return nil
}

// RemoveWorkspaceAssignments removes, in tx, every assignment to the
// workspace slug. It is the remover of the assignments on the workspace
// teardown (ADR 07): the rows go in the transaction that deletes the
// workspace, so a workspace registered again with the slug has nobody
// assigned. It writes no event: the events of a deleted workspace have no
// reader, and the delete's own event says what happened. The teardown calls
// it for a removed task fork too, which has no assignment.
func RemoveWorkspaceAssignments(ctx context.Context, tx *sql.Tx, slug string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_agent_assignments WHERE workspace_slug = ?`, slug); err != nil {
		return fmt.Errorf("delete the assignments to %q: %w", slug, err)
	}
	return nil
}

// RemoveUserAssignments removes, in tx, every assignment of the user id and
// records one UnassignEventType for each workspace it was assigned to, with
// the system as the actor, so that the owner of a workspace learns from its
// events that a reviewer is gone. It is the remover of the assignments on
// the delete of a user (ADR 03), which calls it before the user's row goes,
// so the agent's username is still read here; an event that cannot be
// written fails the delete. The delete of a person calls it too, and a user
// with no assignment is left without a read of the users and without an
// event. Once the rows are gone the assignment observers are told, once for
// each of those workspaces, in the order of their slugs; an observer's error
// fails the delete too. The assignments a deleted user made are kept, as a
// workspace keeps its owner's id.
func (s *Service) RemoveUserAssignments(ctx context.Context, tx *sql.Tx, id string) error {
	slugs, err := storeAssignments{q: tx}.AssignedSlugs(ctx, id)
	if err != nil || len(slugs) == 0 {
		return err
	}
	u, err := identity.UserByID(ctx, tx, id)
	if err != nil {
		return fmt.Errorf("read the username of the assigned user %q: %w", id, err)
	}
	for _, slug := range slugs {
		if err := s.emitAssignment(ctx, tx, UnassignEventType, slug, assignmentActor{kind: actorSystem}, u.Username, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_agent_assignments WHERE user_id = ?`, id); err != nil {
		return fmt.Errorf("delete the assignments of %q: %w", id, err)
	}
	for _, slug := range slugs {
		if err := s.assignmentsChanged(ctx, tx, slug); err != nil {
			return err
		}
	}
	return nil
}
