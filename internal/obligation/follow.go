package obligation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/land"
	"github.com/agent-fox-dev/parley/internal/store"
)

// DefaultInterval is how often the component reads the event log when the
// hub names no interval.
const DefaultInterval = time.Second

// followBatch is how many events one read of the event log takes.
const followBatch = 500

// reasonSourceAbandoned is the reason of the hub's dismissal.
const reasonSourceAbandoned = "source_abandoned"

// followed are the events after which the obligations that come from a
// change, or are on it, may stand otherwise.
var followed = []string{land.EventLand, change.EventAbandon, change.EventRestore}

// FollowStep creates the table of the position in the event log up to
// which the component has followed the changes.
var FollowStep = store.Step{
	Name:   "change_obligations_position",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE change_obligations_position (
	id  INTEGER PRIMARY KEY CHECK (id = 1),
	seq INTEGER NOT NULL
)`)
		return err
	},
}

// Start stores the end of the event log as the position when none is
// stored: nobody reported an obligation before. It runs before the hub
// serves.
func (c *Component) Start(ctx context.Context) error {
	b, err := c.deps.Events.Bounds(ctx)
	if err != nil {
		return err
	}
	return c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO change_obligations_position (id, seq) VALUES (1, ?) ON CONFLICT (id) DO NOTHING`, b.LastSeq)
		return err
	})
}

// Run follows the event log until ctx ends, at once and then every
// interval: the land of a change is another component's transaction, so
// what it makes due is noted in one of its own, after it.
func (c *Component) Run(ctx context.Context) {
	for {
		if err := c.Follow(ctx); err != nil && ctx.Err() == nil {
			c.deps.Logger.Warn("the obligations were not all brought in line with their sources", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.deps.Interval):
		}
	}
}

// Follow reads the events after the stored position
// (docs/adr/05-deliver-events-by-reading-the-log-by-position.md) and brings
// the obligations in line with every change that landed, was abandoned or
// was restored. What an event asks for is derived from the changes as they
// are and is done once, so that it may be read again: when one fails, the
// others are done and the position stays before it. When events left the
// log unread, every obligation is looked at.
func (c *Component) Follow(ctx context.Context) error {
	c.following.Lock()
	defer c.following.Unlock()
	var pos int64
	if err := c.deps.Store.Main().QueryRowContext(ctx, `SELECT seq FROM change_obligations_position`).Scan(&pos); err != nil {
		return fmt.Errorf("read the position of the obligations: %w", err)
	}
	var failed error
	for {
		recs, examined, err := c.deps.Events.ReadAfter(ctx, pos, followBatch)
		var expired *event.PositionExpiredError
		if errors.As(err, &expired) {
			if err := c.settleHolders(ctx, `1`); err != nil {
				return err
			}
			pos = expired.OldestSeq - 1
			continue
		}
		if err != nil {
			return err
		}
		for _, rec := range recs {
			if rec.Workspace == nil || !slices.Contains(followed, rec.Type) {
				continue
			}
			number, err := strconv.ParseInt(rec.ResourceID, 10, 64)
			if err != nil {
				continue
			}
			err = c.settleHolders(ctx, `workspace_slug = ? AND (source = ? OR number = ?)`, *rec.Workspace, number, number)
			if err != nil && failed == nil {
				failed = errors.Join(err, c.storePosition(ctx, rec.Seq-1))
			}
		}
		if failed == nil && examined > pos {
			if err := c.storePosition(ctx, examined); err != nil {
				return err
			}
		}
		pos = examined
		if len(recs) < followBatch || ctx.Err() != nil {
			return failed
		}
	}
}

// storePosition stores seq as the position.
func (c *Component) storePosition(ctx context.Context, seq int64) error {
	return c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE change_obligations_position SET seq = ?1 WHERE seq < ?1`, seq)
		return err
	})
}

// settleHolders settles each change with an obligation that where selects,
// each in a transaction of its own, and returns what failed.
func (c *Component) settleHolders(ctx context.Context, where string, args ...any) error {
	rows, err := c.deps.Store.Main().QueryContext(ctx, `SELECT DISTINCT workspace_slug, number FROM change_obligations
WHERE source IS NOT NULL AND `+where+` ORDER BY workspace_slug, number`, args...)
	if err != nil {
		return err
	}
	var holders []change.Key
	for rows.Next() {
		var k change.Key
		if err := rows.Scan(&k.WorkspaceSlug, &k.Number); err != nil {
			rows.Close()
			return err
		}
		holders = append(holders, k)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var errs []error
	for _, k := range holders {
		if err := c.deps.Store.Tx(ctx, func(tx *sql.Tx) error { return c.settle(ctx, tx, k) }); err != nil {
			errs = append(errs, fmt.Errorf("follow the sources of the obligations of %s: %w", change.Ref(k.WorkspaceSlug, k.Number), err))
		}
	}
	return errors.Join(errs...)
}

// settle brings the obligations of the draft or open change k in line with
// the changes they come from, in tx, and evaluates its landing again when
// one moved. A closed change is left as it is, and settled when it is
// restored.
func (c *Component) settle(ctx context.Context, tx *sql.Tx, k change.Key) error {
	changed, err := c.adjust(ctx, tx, k, func(o *stored, from *sources) (bool, error) {
		if o.From == nil {
			return false, nil
		}
		state, err := from.state(ctx, *o.From)
		if err != nil {
			return false, err
		}
		switch {
		case state == change.StateAbandoned && o.in(stateOpen, stateAnswered):
			c.orphan(o)
			return true, nil
		case o.lift(state):
		case state != change.StateLanded || o.DueTold:
			return false, nil
		}
		o.DueTold = state == change.StateLanded
		return true, nil
	})
	if err != nil || !changed {
		return err
	}
	return c.deps.Reevaluate(ctx, tx, k.WorkspaceSlug, k.Number)
}

// orphan dismisses o for the hub, its source being abandoned.
func (c *Component) orphan(o *stored) {
	o.State, o.Decision = stateDismissed, &decision{Reason: new(reasonSourceAbandoned), At: c.deps.Now().UTC()}
}

// adjust gives move each obligation of the draft or open change k, stores
// those it says it moved, each with an event of the hub, and reports whether
// there was one. The caller has the landing evaluated again.
func (c *Component) adjust(ctx context.Context, tx *sql.Tx, k change.Key, move func(*stored, *sources) (bool, error)) (changed bool, err error) {
	ch, err := c.deps.Changes.ReadChange(ctx, tx, k.WorkspaceSlug, k.Number)
	if errors.Is(err, change.ErrChangeNotFound) || err == nil && ch.State != change.StateDraft && ch.State != change.StateOpen {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	all, err := read(ctx, tx, k.WorkspaceSlug, k.Number)
	if err != nil {
		return false, err
	}
	from := c.sourcesOf(tx, k.WorkspaceSlug)
	for _, o := range all {
		moved, err := move(&o, from)
		if err != nil {
			return false, err
		}
		if !moved {
			continue
		}
		due, err := from.due(ctx, o)
		if err != nil {
			return false, err
		}
		changed, o.UpdatedAt = true, c.deps.Now().UTC()
		if err := c.store(ctx, tx, ch, o, due, nil); err != nil {
			return false, err
		}
	}
	return changed, nil
}

// VersionObserver is the change component's version observer that ends the
// confirmations of other code. It reads the component's dependencies when
// it is told, so it may be made before Bind. VersionEvaluator has the landing
// evaluated after it.
func (c *Component) VersionObserver() change.VersionObserver { return unconfirm{c} }

type unconfirm struct{ c *Component }

// VersionRecorded makes the confirmed obligations of ch answered, in tx,
// when v has other content than the version before it: the confirmation was
// of the code before. An answer says what the author means to do and stays.
// What is answered again and comes from an abandoned change is dismissed,
// as it would have been when the change was abandoned.
func (o unconfirm) VersionRecorded(ctx context.Context, tx *sql.Tx, ch change.Change, v change.Version, _ change.Credential) error {
	// The version as stored, not v: the stack linker may have measured it
	// against a new base after v was built, and patch_equivalent_to with it.
	now, found, err := o.c.deps.Changes.ReadVersion(ctx, tx, ch.WorkspaceSlug, ch.Number, v.Number)
	if err != nil || !found || now.PatchEquivalentTo != nil && *now.PatchEquivalentTo == v.Number-1 {
		return err
	}
	_, err = o.c.adjust(ctx, tx, change.Key{WorkspaceSlug: ch.WorkspaceSlug, Number: ch.Number}, func(ob *stored, from *sources) (bool, error) {
		if !ob.in(stateConfirmed) {
			return false, nil
		}
		ob.State, ob.Decision = stateAnswered, nil
		if ob.From != nil {
			source, err := from.state(ctx, *ob.From)
			if err != nil {
				return false, err
			}
			if source == change.StateAbandoned {
				o.c.orphan(ob)
			}
		}
		return true, nil
	})
	return err
}

// VersionEvaluator is the version observer that has the landing of a new
// version evaluated with what VersionObserver made of its obligations. It is
// told after the observer that carries verdicts to the version: an
// evaluation before it would ask agents for a verdict they have given.
func (c *Component) VersionEvaluator() change.VersionObserver { return reevaluate{c} }

type reevaluate struct{ c *Component }

// VersionRecorded evaluates the landing of ch in tx when an answer waits for
// a confirmation, as each does whose confirmation the version ended.
func (o reevaluate) VersionRecorded(ctx context.Context, tx *sql.Tx, ch change.Change, _ change.Version, _ change.Credential) error {
	all, err := read(ctx, tx, ch.WorkspaceSlug, ch.Number)
	if err != nil || !slices.ContainsFunc(all, func(s stored) bool { return s.in(stateAnswered) }) {
		return err
	}
	return o.c.deps.Reevaluate(ctx, tx, ch.WorkspaceSlug, ch.Number)
}
