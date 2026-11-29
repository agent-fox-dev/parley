package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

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
		a.WorkspaceSlug, a.UserID, nullable(a.AssignedBy), a.CreatedAt.UnixNano())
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
	var n int
	err := s.q.QueryRowContext(ctx, `
SELECT count(*) FROM workspace_agent_assignments WHERE workspace_slug = ? AND user_id = ?`, slug, userID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("read an assignment: %w", err)
	}
	return n > 0, nil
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
