package identity

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/agent-fox-dev/parley/internal/store"
)

// Remover removes, in the transaction tx of a delete, the data its package
// keeps for the user or the org with the id id. An error rolls the whole
// delete back.
type Remover func(ctx context.Context, tx *sql.Tx, id string) error

// removers are the removers registered on a Service, each list in
// registration order. Removers are registered on the Service, not in the
// package, so that two services, such as two hubs in one test binary, do
// not share them (ADR 03).
type removers struct {
	user, orgs store.Callbacks[Remover]
}

// RegisterUserRemover adds fn to the removers a user delete calls, after
// those registered before it. A package that keeps data for a user
// registers its remover while the hub is composed, before any request.
func (s *Service) RegisterUserRemover(fn Remover) { s.removers.user.Add(fn) }

// RegisterOrgRemover adds fn to the removers an org delete calls, after
// those registered before it. A package that keeps data for an org
// registers its remover while the hub is composed, before any request.
func (s *Service) RegisterOrgRemover(fn Remover) { s.removers.orgs.Add(fn) }

// removeUserData calls every user remover, in registration order, with tx
// and the user's id, and stops at the first error.
func (s *Service) removeUserData(ctx context.Context, tx *sql.Tx, userID string) error {
	return removeError(userID, s.removers.user.Run(ctx, tx, userID))
}

// removeOrgData calls every org remover, in registration order, with tx
// and the org's id, and stops at the first error.
func (s *Service) removeOrgData(ctx context.Context, tx *sql.Tx, orgID string) error {
	return removeError(orgID, s.removers.orgs.Run(ctx, tx, orgID))
}

// removeError is the error err of a remover of the data of id, nil for
// nil. It is returned as text only, not wrapped: whatever a remover
// returns, a not-found or an API error included, the delete answers 500
// internal.
func removeError(id string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("remove the data of %s: %s", id, err)
}
