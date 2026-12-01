package store

import (
	"context"
	"database/sql"
	"slices"
	"sync"
)

// Registry is an ordered list of values, such as the observers that
// packages register on a service of another package while the hub is
// composed, which the service reads each time it calls them. The service
// keeps its own policy for calling them: stopping at the first error,
// logging one and going on, or recovering from a panic. The zero value is
// an empty list, and Add and All are safe from several goroutines.
type Registry[T any] struct {
	mu   sync.Mutex
	list []T
}

// Add adds v after the values added before it.
func (r *Registry[T]) Add(v T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, v)
}

// All returns the values added so far, in the order they were added, as a
// copy of its own, so that the caller calls them without the lock held and
// a later Add does not change what it holds.
func (r *Registry[T]) All() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.list)
}

// Callbacks is an ordered list of functions of a store transaction and an
// id, such as the removers or hooks that packages register on a service of
// another package, which runs them in the transaction that changes the
// record with that id. It is kept on the service, not in a package, so that
// two services, such as two hubs in one test binary, do not share it
// (docs/adr/03-register-removers-of-owned-data-on-the-identity-service.md).
// The zero value is an empty list, and Add and Run are safe from several
// goroutines.
type Callbacks[F ~func(ctx context.Context, tx *sql.Tx, id string) error] struct {
	fns Registry[F]
}

// Add adds fn after the functions added before it.
func (c *Callbacks[F]) Add(fn F) {
	c.fns.Add(fn)
}

// Run calls the functions added so far with tx and id, in the order they
// were added, and stops at the first error, which it returns as it is: the
// caller words it. It calls them on a copy of the list, so that none runs
// while the lock is held.
func (c *Callbacks[F]) Run(ctx context.Context, tx *sql.Tx, id string) error {
	for _, fn := range c.fns.All() {
		if err := fn(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}
