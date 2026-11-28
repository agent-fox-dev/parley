package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
	"uuid"

	"github.com/agent-fox-dev/parley/internal/server"
)

// maxAgents is how many agents one user manages at most, blocked ones
// included, so that reviewers do not fill the list of users.
const maxAgents = 5

// CreateAgent creates, in tx, an active agent with the role user that the
// user managerID manages, and returns it as a read gives it: with no e-mail
// and no provider identity. Beside CreateUserAndPersonalOrg, which creates
// a person, it is the one way a user is created. An agent gets no org, no
// membership and no key. It returns an error that is ErrConflict, and writes
// nothing, when a user has the username, an org has it as its name, or the
// manager manages maxAgents agents already. The caller has checked that
// managerID is a person. Names compare as stored, letter case included.
func CreateAgent(ctx context.Context, tx *sql.Tx, managerID, username, fullName string, now time.Time) (User, error) {
	for _, c := range []struct {
		query string
		arg   string
		msg   string
	}{
		{`SELECT count(*) FROM users WHERE username = ?`, username, "the username is taken"},
		{`SELECT count(*) FROM orgs WHERE name = ?`, username, "an org has the username as its name"},
	} {
		taken, err := exists(ctx, tx, c.query, c.arg)
		if err != nil {
			return User{}, err
		}
		if taken {
			return User{}, conflictError{c.msg}
		}
	}
	var managed int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE managed_by = ?`, managerID).Scan(&managed); err != nil {
		return User{}, fmt.Errorf("count the agents of a user: %w", err)
	}
	if managed >= maxAgents {
		return User{}, conflictError{fmt.Sprintf("a user manages at most %d agents", maxAgents)}
	}
	now = now.UTC()
	u := User{
		ID: uuid.NewV4().String(), Username: username, FullName: fullName, Role: RoleUser, Status: StatusActive,
		Kind: KindAgent, ManagedBy: managerID, CreatedAt: now, UpdatedAt: now,
	}
	// The id stands in for the e-mail and the provider id, which the table
	// wants unique and an agent does not have (see AgentUsersStep).
	_, err := tx.ExecContext(ctx, `INSERT INTO users
(id, username, email, full_name, role, status, provider, provider_id, kind, managed_by, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.ID, u.FullName, u.Role, u.Status, u.ID, u.Kind, u.ManagedBy, now.UnixNano(), now.UnixNano())
	if isUniqueViolation(err) {
		// The checks above leave this only to an id drawn twice.
		return User{}, conflictError{"the user is taken"}
	}
	if err != nil {
		return User{}, fmt.Errorf("store the agent: %w", err)
	}
	return u, nil
}

// agentRoutes are the routes of the agents a user manages. They declare no
// scope and are not marked as needing a user: no PAT is let in, whatever it
// holds, and the admin token is.
func (s *Service) agentRoutes() []server.Route {
	return []server.Route{
		{Method: http.MethodPost, Pattern: "/user/agents", Create: true, Handler: s.createAgent},
	}
}

// createAgent answers POST /user/agents: it creates an agent, in one
// transaction, and answers 201 with its User object. An API key creates an
// agent its own user manages, and may not name a manager, so that no caller
// believes it created an agent for somebody else. The admin token names the
// manager in managed_by, a user selector of a person. A PAT is 403
// forbidden before the body is decoded: a token can then never produce a
// reviewer. The rules of username and full_name are those of POST /users.
func (s *Service) createAgent(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, ok := PrincipalOf(ctx)
	if !ok || (p.Type != TypeAdmin && (p.Type != TypeAPIKey || p.User == nil)) {
		return server.Forbidden("this route needs an API key or the admin token")
	}
	var body map[string]json.RawMessage
	if err := server.DecodeJSON(r, &body); err != nil {
		return err
	}
	username, _, err := stringMember(body, "username")
	if err != nil {
		return err
	}
	if username == "" {
		return server.InvalidRequest("username is required")
	}
	fullName, _, err := stringMember(body, "full_name")
	if err != nil {
		return err
	}
	var managerID, selector string
	if p.Type == TypeAdmin {
		if selector, _, err = stringMember(body, "managed_by"); err != nil {
			return err
		}
		if selector == "" {
			return server.InvalidRequest("managed_by is required")
		}
	} else {
		if _, given := body["managed_by"]; given {
			return server.InvalidRequest("managed_by is the admin token's to give")
		}
		managerID = p.User.ID
	}
	var u User
	err = s.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		if selector != "" {
			manager, err := UserBySelector(ctx, tx, selector)
			if errors.Is(err, ErrNotFound) || err == nil && manager.Kind != KindPerson {
				return server.InvalidRequest("managed_by must name a person")
			}
			if err != nil {
				return err
			}
			managerID = manager.ID
		}
		var err error
		u, err = CreateAgent(ctx, tx, managerID, username, fullName, s.deps.Now())
		return err
	})
	if err != nil {
		return asConflict(err)
	}
	server.WriteJSON(w, http.StatusCreated, u)
	return nil
}
