package sandbox

import (
	"context"
	"database/sql"

	"github.com/agent-fox-dev/parley/internal/store"
)

// Hook is clean-up a sandbox package registers for the records of another:
// it runs in the transaction that marks a sandbox deleted (a delete hook) or
// removes its record (a purge hook), with the sandbox's id. Its error fails
// that transaction.
type Hook func(ctx context.Context, tx *sql.Tx, sandboxID string) error

// hooks is one list of hooks, in registration order.
type hooks = store.Callbacks[Hook]

// RegisterDeleteHook adds fn to the delete hooks, which the transaction that
// marks a sandbox deleted runs. A package registers while the hub composes or
// in a start hook.
func (s *Service) RegisterDeleteHook(fn Hook) { s.deleteHooks.Add(fn) }

// RegisterPurgeHook adds fn to the purge hooks, which the transaction that
// removes a sandbox's record runs.
func (s *Service) RegisterPurgeHook(fn Hook) { s.purgeHooks.Add(fn) }

// RunDeleteHooks runs the delete hooks for the sandbox sandboxID in tx, in
// the order they were registered, and returns the first error, after which
// none runs.
func (s *Service) RunDeleteHooks(ctx context.Context, tx *sql.Tx, sandboxID string) error {
	return s.deleteHooks.Run(ctx, tx, sandboxID)
}

// RunPurgeHooks runs the purge hooks for the sandbox sandboxID in tx, in the
// order they were registered, and returns the first error, after which none
// runs.
func (s *Service) RunPurgeHooks(ctx context.Context, tx *sql.Tx, sandboxID string) error {
	return s.purgeHooks.Run(ctx, tx, sandboxID)
}
