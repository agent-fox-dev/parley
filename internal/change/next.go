package change

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/parley/internal/store"
)

// The parties a change can wait for, as its next names them: its author, a
// check runner, a review agent, a person who approves, the hub, for a change
// nobody has to act on, and nobody, for one that is ready to land.
const (
	WhoAuthor   = "author"
	WhoRunner   = "runner"
	WhoReviewer = "reviewer"
	WhoPerson   = "person"
	WhoHub      = "hub"
	WhoReady    = "ready"
)

// Parties are the parties in the order they are asked: the author first,
// since a new version makes every other answer moot, and a person after the
// checks and the agents.
var Parties = []string{WhoAuthor, WhoRunner, WhoReviewer, WhoPerson, WhoHub, WhoReady}

// NextMove is who has to act for a change to come closer to landing, the
// party of its first reason, and every reason it has not landed yet.
type NextMove struct {
	Who     string   `json:"who"`
	Reasons []Reason `json:"reasons"`
}

// Reason is one thing a change waits for, addressed to one party. Which of
// the members after Who it has depends on its kind.
type Reason struct {
	Kind      string   `json:"kind"`
	Who       string   `json:"who"`
	Cause     string   `json:"cause,omitempty"`
	Name      string   `json:"name,omitempty"`
	Agent     string   `json:"agent,omitempty"`
	Rules     []string `json:"rules,omitempty"`
	Rule      string   `json:"rule,omitempty"`
	Missing   int      `json:"missing,omitempty"`
	Approvers []string `json:"approvers,omitempty"`
	Number    int64    `json:"number,omitempty"`
}

// NextMover derives the next move of the draft or open change ch, as it was
// read through q; below is the number of the lowest draft or open change
// under it in its stack that cannot land, nil for none. The policy is one.
// Without one next is null.
type NextMover interface {
	NextMove(ctx context.Context, q Querier, ch Change, below *int64) (*NextMove, error)
}

// RegisterNextMover makes m derive the next move of the changes; nil removes
// it.
func (c *Component) RegisterNextMover(m NextMover) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.co.next = m
}

// WithNext is ch with its next move, derived through q (nil for the store),
// through which ch was read. Every answer that shows a change object asks
// for it; the hub's own reads of a change go without. A landed or abandoned
// change has none.
func (c *Component) WithNext(ctx context.Context, q Querier, ch Change) (Change, error) {
	m := c.collaborators().next
	if m == nil || !active(ch) {
		return ch, nil
	}
	q = c.querier(q)
	below, err := lowestHeldBelow(ctx, q, ch)
	if err != nil {
		return Change{}, err
	}
	if ch.Next, err = m.NextMove(ctx, q, ch, below); err != nil {
		return Change{}, fmt.Errorf("derive the next move of %s: %w", ch.Ref, err)
	}
	return ch, nil
}

// answered is the change read finds, with its next move, both read from one
// state of the store.
func (c *Component) answered(ctx context.Context, read func(q Querier) (Change, error)) (Change, error) {
	var ch Change
	err := store.ReadTx(ctx, c.deps.Store.Main(), func(q *sql.Tx) (err error) {
		if ch, err = read(q); err != nil {
			return err
		}
		ch, err = c.WithNext(ctx, q, ch)
		return err
	})
	return ch, err
}

// lowestHeldBelow is the number of the lowest draft or open change below ch
// in its stack that is not landable, nil when there is none. It follows the
// links through closed changes too, which hold nothing back themselves.
func lowestHeldBelow(ctx context.Context, q Querier, ch Change) (*int64, error) {
	var lowest *int64
	// A cycle, which the stack linker never stores, ends the walk where it
	// would repeat a change.
	seen := map[int64]bool{ch.Number: true}
	for link := ch.DependsOn; link != nil && !seen[*link]; {
		number := *link
		seen[number] = true
		var below Change
		err := q.QueryRowContext(ctx, `SELECT depends_on, state, mergeable, json_extract(landing, '$.status')
FROM changes WHERE workspace_slug = ? AND number = ?`, ch.WorkspaceSlug, number).
			Scan(&below.DependsOn, &below.State, &below.Mergeable, &below.Landing.Status)
		if errors.Is(err, sql.ErrNoRows) {
			return lowest, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read the stack below %s: %w", ch.Ref, err)
		}
		if active(below) && !below.Landable() {
			lowest = &number
		}
		link = below.DependsOn
	}
	return lowest, nil
}
