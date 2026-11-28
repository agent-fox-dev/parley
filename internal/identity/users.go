package identity

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/agent-fox-dev/parley/internal/server"
)

// UserBySelector returns the user the selector sel names, or ErrNotFound.
// The shape of sel decides what it is compared with, and nothing else is
// tried: a value in hyphenated UUID form is an id, any other value with an
// @ an e-mail, and every other value a username. The comparison is exact,
// letter case included.
func UserBySelector(ctx context.Context, q Querier, sel string) (User, error) {
	switch {
	case server.IsUUID(sel):
		return UserByID(ctx, q, sel)
	case strings.Contains(sel, "@"):
		return userWhere(ctx, q, `email = ?`, sel)
	default:
		return UserByUsername(ctx, q, sel)
	}
}

// userPosition is the position of a user in the list of users: newest
// first, created_at descending, then id descending.
type userPosition struct {
	CreatedAt int64  `json:"c"`
	ID        string `json:"id"`
}

// listUsers returns up to limit users in the order of the list of users,
// after the position after when it is not nil, the blocked ones only when
// includeBlocked is true.
func listUsers(ctx context.Context, q RowsQuerier, includeBlocked bool, after *userPosition, limit int) ([]User, error) {
	if includeBlocked {
		return usersWhere(ctx, q, `1 = 1`, nil, after, limit)
	}
	return usersWhere(ctx, q, `status = ?`, []any{StatusActive}, after, limit)
}

// listAgents returns up to limit of the agents the user managerID manages,
// blocked ones included, in the order of the list of users, after the
// position after when it is not nil.
func listAgents(ctx context.Context, q RowsQuerier, managerID string, after *userPosition, limit int) ([]User, error) {
	return usersWhere(ctx, q, `managed_by = ?`, []any{managerID}, after, limit)
}

// usersWhere returns up to limit of the users the condition where holds
// for, with its arguments args, in the order of the list of users, after
// the position after when it is not nil.
func usersWhere(ctx context.Context, q RowsQuerier, where string, args []any, after *userPosition, limit int) ([]User, error) {
	query := `SELECT ` + userColumns + ` FROM users WHERE ` + where
	if after != nil {
		query += ` AND (created_at < ? OR created_at = ? AND id < ?)`
		args = append(args, after.CreatedAt, after.CreatedAt, after.ID)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	rows, err := q.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list the users: %w", err)
	}
	defer rows.Close()
	var users []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("list the users: %w", err)
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the users: %w", err)
	}
	return users, nil
}

// updateFullName stores fullName, the empty string included, as the
// full_name of the user id in tx, with updated_at now, and returns the
// stored user, or ErrNotFound when there is no such user.
func updateFullName(ctx context.Context, tx *sql.Tx, id, fullName string, now time.Time) (User, error) {
	_, err := tx.ExecContext(ctx, `UPDATE users SET full_name = ?, updated_at = ? WHERE id = ?`,
		fullName, now.UTC().UnixNano(), id)
	if err != nil {
		return User{}, fmt.Errorf("store the full name: %w", err)
	}
	return UserByID(ctx, tx, id)
}

// errLastAdmin refuses a change that would leave the hub without an active
// admin user.
var errLastAdmin = conflictError{"the user is the only active admin"}

// guardLastAdmin returns a conflict, errLastAdmin, when u has the role admin
// and the status active and no other user has both, and nil otherwise. A
// change that takes u out of the active admins, a demotion or a deletion,
// calls it in the write transaction tx that makes the change, with u read
// in tx: the store admits one writer at a time, so no other change can
// make the count stale between the check and the change.
func guardLastAdmin(ctx context.Context, tx *sql.Tx, u User) error {
	if u.Role != RoleAdmin || u.Status != StatusActive {
		return nil
	}
	var others int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE role = ? AND status = ? AND id <> ?`,
		RoleAdmin, StatusActive, u.ID).Scan(&others)
	if err != nil {
		return fmt.Errorf("count the active admins: %w", err)
	}
	if others == 0 {
		return errLastAdmin
	}
	return nil
}

// updateRole stores role as the role of the user id in tx, with updated_at
// now, and returns the stored user, or ErrNotFound when there is no such
// user.
func updateRole(ctx context.Context, tx *sql.Tx, id, role string, now time.Time) (User, error) {
	_, err := tx.ExecContext(ctx, `UPDATE users SET role = ?, updated_at = ? WHERE id = ?`,
		role, now.UTC().UnixNano(), id)
	if err != nil {
		return User{}, fmt.Errorf("store the role: %w", err)
	}
	return UserByID(ctx, tx, id)
}

// updateStatus stores status as the status of the user id in tx, with
// updated_at now, and returns the stored user, or ErrNotFound when there is
// no such user. The user's credentials are left as they are: Authenticate
// refuses those of a blocked user, and they pass again once it is active.
func updateStatus(ctx context.Context, tx *sql.Tx, id, status string, now time.Time) (User, error) {
	_, err := tx.ExecContext(ctx, `UPDATE users SET status = ?, updated_at = ? WHERE id = ?`,
		status, now.UTC().UnixNano(), id)
	if err != nil {
		return User{}, fmt.Errorf("store the status: %w", err)
	}
	return UserByID(ctx, tx, id)
}

// deleteUser deletes the user id in tx with the user's API keys and PATs,
// bound ones included, and memberships, and clears owner_id, with
// updated_at now, on the orgs the user owned; the orgs are kept. Each is an
// explicit statement rather than left to the foreign keys' actions, so that
// the delete does not depend on them and an org's updated_at moves with
// its owner_id.
func deleteUser(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	for _, st := range []struct {
		what, query string
		args        []any
	}{
		{"delete the API keys of the user", `DELETE FROM api_keys WHERE user_id = ?`, []any{id}},
		{"delete the PATs of the user", `DELETE FROM pats WHERE user_id = ?`, []any{id}},
		{"delete the memberships of the user", `DELETE FROM memberships WHERE user_id = ?`, []any{id}},
		{"clear the owner of the user's orgs", `UPDATE orgs SET owner_id = NULL, updated_at = ? WHERE owner_id = ?`,
			[]any{now.UTC().UnixNano(), id}},
		{"delete the user", `DELETE FROM users WHERE id = ?`, []any{id}},
	} {
		if _, err := tx.ExecContext(ctx, st.query, st.args...); err != nil {
			return fmt.Errorf("%s: %w", st.what, err)
		}
	}
	return nil
}
