package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"
	"uuid"

	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/store"
)

// maxAgents is how many agents one user manages at most, blocked ones
// included, so that reviewers do not fill the list of users.
const maxAgents = 5

// maxAgentTokens is how many live tokens, neither revoked nor expired, one
// agent has at most.
const maxAgentTokens = 10

// agentUsernamePattern is what the username of an agent holds. The route
// that creates one is open to every user, where a person's username comes
// from the provider or from an administrator, so it is held to what a
// provider's usernames are made of: nothing blank, nothing that does not
// print, nothing with an @, and at most 39 characters.
var agentUsernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,38}$`)

// agentUsernameRule is the refusal of a username that validAgentUsername
// does not accept.
const agentUsernameRule = "username must be 1 to 39 of the characters a-z, A-Z, 0-9, '.', '_' and '-', " +
	"start with a letter or a digit, and not have the form of a UUID"

// validAgentUsername reports whether an agent may have the username. One in
// the form of a UUID is refused although its characters are allowed: a user
// selector reads that form as an id (see UserBySelector), so the agent
// could not be named by its username.
func validAgentUsername(username string) bool {
	return agentUsernamePattern.MatchString(username) && !server.IsUUID(username)
}

// CreateAgent creates, in tx, an active agent with the role user that the
// user managerID manages, and returns it as a read gives it: with no e-mail
// and no provider identity. Beside CreateUserAndPersonalOrg, which creates
// a person, it is the one way a user is created. An agent gets no org, no
// membership and no key. The caller has checked the username (see
// validAgentUsername). It returns an error that is ErrConflict, and writes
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
	if store.IsUniqueViolation(err) {
		// The checks above leave this only to an id drawn twice.
		return User{}, conflictError{"the user is taken"}
	}
	if err != nil {
		return User{}, fmt.Errorf("store the agent: %w", err)
	}
	return u, nil
}

// markAgents is the key of server.Route.Marks that declares a route of the
// agents a user manages, for AdminCheck. Its value is not read.
const markAgents = "identity.agents"

// agentsMark declares a route of the agents a user manages.
var agentsMark = map[string]string{markAgents: "true"}

// agentRoutes are the routes of the agents a user manages and of their
// tokens. They declare no scope: no PAT is let in, whatever it holds (see
// agentCaller), which the mark makes AdminCheck enforce before a create is
// replayed. The admin token is let in, except on the list of agents, which
// has no manager to list for and is therefore marked as needing a user.
func (s *Service) agentRoutes() []server.Route {
	return []server.Route{
		{Method: http.MethodPost, Pattern: "/user/agents", Create: true, Marks: agentsMark, Handler: s.createAgent},
		{Method: http.MethodGet, Pattern: "/user/agents", Handler: s.listAgents,
			Marks: map[string]string{markAgents: "true", MarkNeedsUser: "true"}},
		{Method: http.MethodGet, Pattern: "/user/agents/:username", Marks: agentsMark, Handler: s.getAgent},
		{Method: http.MethodDelete, Pattern: "/user/agents/:username", Marks: agentsMark, Handler: s.deleteAgent},
		// A create route whose token member is left out of a replay, as that
		// of the caller's own tokens.
		{Method: http.MethodPost, Pattern: "/user/agents/:username/tokens", Create: true, ShowOnce: []string{"token"},
			Marks: agentsMark, Handler: s.createAgentToken},
		{Method: http.MethodGet, Pattern: "/user/agents/:username/tokens", Marks: agentsMark, Handler: s.listAgentTokens},
		{Method: http.MethodDelete, Pattern: "/user/agents/:username/tokens/:token_id", Marks: agentsMark,
			Handler: s.revokeAgentToken},
	}
}

// agentCaller is the credential rule of every route under /user/agents. It
// returns the user an API key acts for, the manager whose agents the
// request may touch, and nil for the admin token, which acts for the
// manager of any agent. A PAT is 403 forbidden, whoever's it is and
// whatever it holds, so that a token can never produce a reviewer, widen
// one or learn of its user's agents. AdminCheck runs it on the marked
// routes, before a create is replayed, and every handler of the family
// calls it first, before it decodes a body or looks anything up.
func agentCaller(r *http.Request) (manager *User, err error) {
	p, ok := PrincipalOf(r.Context())
	switch {
	case ok && p.Type == TypeAdmin:
		return nil, nil
	case ok && p.Type == TypeAPIKey && p.User != nil && p.User.Kind != KindAgent:
		// No route issues an agent an API key; one that existed all the same
		// would not make the agent a manager.
		return p.User, nil
	}
	return nil, server.Forbidden("this route needs an API key or the admin token")
}

// managedAgent returns the agent with the username username, compared as
// stored, that the caller may act on: any agent when manager is nil, the
// admin token's case, and otherwise an agent manager manages. No such user,
// a person and an agent of another manager are one answer, 404 not_found
// "agent not found", so that a caller cannot learn which usernames are
// agents of others. A write passes its transaction as q.
func managedAgent(ctx context.Context, q Querier, manager *User, username string) (User, error) {
	u, err := UserByUsername(ctx, q, username)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return User{}, err
	}
	if err != nil || u.Kind != KindAgent || manager != nil && u.ManagedBy != manager.ID {
		return User{}, server.NotFound("agent not found")
	}
	return u, nil
}

// listAgents answers GET /user/agents: a page of the agents the caller's
// user manages, blocked ones included, newest first as GET /users lists.
func (s *Service) listAgents(w http.ResponseWriter, r *http.Request) error {
	manager, err := agentCaller(r)
	if err != nil {
		return err
	}
	if manager == nil {
		// The authenticator has refused the admin token on this route; this
		// holds where it did not run.
		return server.Forbidden("this route needs a user")
	}
	page, err := server.ReadPage(r)
	if err != nil {
		return err
	}
	after, err := pageAfter[userPosition](page)
	if err != nil {
		return err
	}
	agents, err := listAgents(r.Context(), s.deps.Store.Main(), manager.ID, after, page.Limit+1)
	if err != nil {
		return err
	}
	return server.WritePage(w, page, agents, func(u User) any {
		return userPosition{CreatedAt: u.CreatedAt.UnixNano(), ID: u.ID}
	})
}

// requestedAgent is the agent the :username of r names among those of the
// caller, read outside any transaction, after the credential rule of the
// agent routes.
func (s *Service) requestedAgent(r *http.Request) (User, error) {
	manager, err := agentCaller(r)
	if err != nil {
		return User{}, err
	}
	return managedAgent(r.Context(), s.deps.Store.Main(), manager, server.Param(r, "username"))
}

// getAgent answers GET /user/agents/:username with the User object of the
// agent, active or blocked.
func (s *Service) getAgent(w http.ResponseWriter, r *http.Request) error {
	u, err := s.requestedAgent(r)
	if err != nil {
		return err
	}
	server.WriteJSON(w, http.StatusOK, u)
	return nil
}

// deleteAgent answers DELETE /user/agents/:username: in one store
// transaction it reads the agent, calls the user removers with the agent's
// id, then deletes the agent with its tokens as DELETE /users/:id deletes a
// user, and answers 204. The manager and the manager's other agents are
// kept. A remover's error rolls the whole delete back and is answered 500
// internal.
func (s *Service) deleteAgent(w http.ResponseWriter, r *http.Request) error {
	manager, err := agentCaller(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = s.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		u, err := managedAgent(ctx, tx, manager, server.Param(r, "username"))
		if err != nil {
			return err
		}
		if err := s.removeUserData(ctx, tx, u.ID); err != nil {
			return err
		}
		return deleteUser(ctx, tx, u.ID, s.deps.Now())
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// deleteAgentsOf deletes, in tx, every agent the user managerID manages,
// each as deleteAgent deletes one: the user removers are called with the
// agent's id, then the agent goes with its tokens. The delete of a user
// calls it before the user's own removers, in the same transaction, so
// that an agent never outlives its manager and whoever keeps data for an
// agent hears of every way it goes. An agent manages nobody, so one level
// is all there is.
func (s *Service) deleteAgentsOf(ctx context.Context, tx *sql.Tx, managerID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM users WHERE managed_by = ? ORDER BY created_at, id`, managerID)
	if err != nil {
		return fmt.Errorf("read the agents of a user: %w", err)
	}
	// The ids are collected and the rows closed before the next statement
	// on the transaction.
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("read the agents of a user: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the agents of a user: %w", err)
	}
	for _, id := range ids {
		if err := s.removeUserData(ctx, tx, id); err != nil {
			return err
		}
		if err := deleteUser(ctx, tx, id, s.deps.Now()); err != nil {
			return err
		}
	}
	return nil
}

// createAgent answers POST /user/agents: it creates an agent, in one
// transaction, and answers 201 with its User object. An API key creates an
// agent its own user manages, and may not name a manager, so that no caller
// believes it created an agent for somebody else. The admin token names the
// manager in managed_by, a user selector of a person. A PAT is 403
// forbidden before the body is decoded (see agentCaller). The rules of
// username and full_name are those of POST /users.
func (s *Service) createAgent(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	manager, err := agentCaller(r)
	if err != nil {
		return err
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
	if !validAgentUsername(username) {
		return server.InvalidRequest(agentUsernameRule)
	}
	fullName, _, err := stringMember(body, "full_name")
	if err != nil {
		return err
	}
	var managerID, selector string
	if manager == nil {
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
		managerID = manager.ID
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

// createAgentToken answers POST /user/agents/:username/tokens: it mints a
// PAT of the agent from the body of POST /user/tokens and answers 201 with
// the Token object and the token's value. The token is not bound to a
// workspace and holds only the scopes an agent may hold, which MintPAT
// refuses to go beyond for an agent, with the name, the paths and the
// lifetime it validates for every token. Only the JSON types of the body's
// members are judged before the agent is looked up, and alike for every
// username; what the members hold is validated after, so that a body tells
// nothing of a username that is no agent of the caller. An agent with
// maxAgentTokens live tokens is 409 conflict, in the
// transaction of the mint, so that two requests cannot both take the last
// place.
func (s *Service) createAgentToken(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	manager, err := agentCaller(r)
	if err != nil {
		return err
	}
	req, err := DecodeMintRequest(r)
	if err != nil {
		return err
	}
	now := s.deps.Now()
	var token string
	var pat PAT
	err = s.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		agent, err := managedAgent(ctx, tx, manager, server.Param(r, "username"))
		if err != nil {
			return err
		}
		// A token is live as authentication takes it: not revoked, and not
		// yet at its expires_at (see expired).
		var live int
		err = tx.QueryRowContext(ctx, `SELECT count(*) FROM pats
WHERE user_id = ? AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`, agent.ID, now.UTC().UnixNano()).Scan(&live)
		if err != nil {
			return fmt.Errorf("count the live tokens of an agent: %w", err)
		}
		if live >= maxAgentTokens {
			return server.Conflict(fmt.Sprintf("an agent has at most %d live tokens", maxAgentTokens))
		}
		// The manager's credential mints on behalf of the agent, which has
		// none that could: the minter is the agent with the type of an API
		// key, so the subset rule of a PAT creator does not apply.
		token, pat, err = MintPAT(ctx, tx, Principal{Type: TypeAPIKey, User: &agent}, req, now)
		return err
	})
	if err != nil {
		return err
	}
	server.WriteJSON(w, http.StatusCreated, createdToken{tokenObject: pat.object(), Token: token})
	return nil
}

// listAgentTokens answers GET /user/agents/:username/tokens: a page of the
// agent's tokens in any state, newest first as GET /user/tokens lists.
func (s *Service) listAgentTokens(w http.ResponseWriter, r *http.Request) error {
	agent, err := s.requestedAgent(r)
	if err != nil {
		return err
	}
	return s.writeTokens(w, r, agent.ID)
}

// revokeAgentToken answers DELETE /user/agents/:username/tokens/:token_id:
// it revokes the agent's token now, an expired one included, and answers
// 200 with the token; a revoked token is answered as it is, and a token
// that is not this agent's as a missing one.
func (s *Service) revokeAgentToken(w http.ResponseWriter, r *http.Request) error {
	agent, err := s.requestedAgent(r)
	if err != nil {
		return err
	}
	return s.revokeToken(w, r, agent.ID)
}
