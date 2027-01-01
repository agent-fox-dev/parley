package change

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/agent-fox-dev/parley/internal/access"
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
	Kind  string `json:"kind"`
	Who   string `json:"who"`
	Cause string `json:"cause,omitempty"`
	Name  string `json:"name,omitempty"`
	Agent string `json:"agent,omitempty"`
	// Key is the key of an obligation, From the number of the change it
	// comes from, and Reporter the username of who reported it.
	Key       string   `json:"key,omitempty"`
	From      *int64   `json:"from,omitempty"`
	Reporter  string   `json:"reporter,omitempty"`
	Rules     []string `json:"rules,omitempty"`
	Rule      string   `json:"rule,omitempty"`
	Missing   int      `json:"missing,omitempty"`
	Approvers []string `json:"approvers,omitempty"`
	Number    int64    `json:"number,omitempty"`
	// ApprovalID is the id of the verdict that asks Question.
	ApprovalID string `json:"approval_id,omitempty"`
	Question   string `json:"question,omitempty"`
	// Branch is a branch that is broken, Checks what fails there, and SHA
	// the first commit it fails on.
	Branch string   `json:"branch,omitempty"`
	Checks []string `json:"checks,omitempty"`
	SHA    string   `json:"sha,omitempty"`
}

// Below is what the changes under a change in its stack do to its land, each
// nil for none: Held is the number of the lowest draft or open one that
// cannot land, and Abandoned that of the lowest abandoned one, on which
// nothing lands. A number is 0 for a change the caller may not see.
type Below struct{ Held, Abandoned *int64 }

// NextMover derives the next move of the draft or open change ch, as it was
// read through q, with what is below it in its stack. The policy is one.
// Without one next is null.
type NextMover interface {
	NextMove(ctx context.Context, q Querier, ch Change, below Below) (*NextMove, error)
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
	below, err := readBelow(ctx, q, ch)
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

// readBelow reads what is below ch in its stack, down to the first change
// that landed, as a land of the stack collects it. A token bound to a fork
// is told no number of a change from another source, which the stack route
// leaves out for it too.
func readBelow(ctx context.Context, q Querier, ch Change) (Below, error) {
	var out Below
	// The token's binding is attached to the request's context.
	fork, confined := access.ConfinedFork((&http.Request{}).WithContext(ctx))
	// A cycle, which the stack linker never stores, ends the walk where it
	// would repeat a change.
	seen := map[int64]bool{ch.Number: true}
	for link := ch.DependsOn; link != nil && !seen[*link]; {
		number := *link
		seen[number] = true
		var below Change
		err := q.QueryRowContext(ctx, `SELECT depends_on, state, mergeable, json_extract(landing, '$.status'), source_workspace
FROM changes WHERE workspace_slug = ? AND number = ?`, ch.WorkspaceSlug, number).
			Scan(&below.DependsOn, &below.State, &below.Mergeable, &below.Landing.Status, &below.Source.WorkspaceSlug)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return Below{}, fmt.Errorf("read the stack below %s: %w", ch.Ref, err)
		}
		if confined && below.Source.WorkspaceSlug != fork {
			number = 0
		}
		switch {
		case below.State == StateLanded:
			return out, nil
		case below.State == StateAbandoned:
			out.Abandoned = &number
		case !below.Landable():
			out.Held = &number
		}
		link = below.DependsOn
	}
	return out, nil
}
