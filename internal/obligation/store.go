package obligation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/store"
)

// The states of an obligation.
const (
	stateOpen      = policy.ObligationOpen
	stateAnswered  = policy.ObligationAnswered
	stateConfirmed = "confirmed"
	stateDismissed = "dismissed"
)

var states = []string{stateOpen, stateAnswered, stateConfirmed, stateDismissed}

// SchemaStep creates the table of the obligations. due_told says that the
// obligation was told to be due, or never was not: whether it is due is
// read from its source and kept nowhere. A dismissed obligation without
// decided_by was dismissed by the hub, whose dismissal ends when the source
// is restored.
var SchemaStep = store.Step{
	Name:   "change_obligations",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		for _, stmt := range []string{
			`CREATE TABLE change_obligations (
	workspace_slug TEXT NOT NULL,
	number         INTEGER NOT NULL,
	key            TEXT NOT NULL,
	instruction    TEXT NOT NULL,
	source         INTEGER,
	paths          TEXT NOT NULL,
	state          TEXT NOT NULL CHECK (state IN ('open', 'answered', 'confirmed', 'dismissed')),
	due_told       INTEGER NOT NULL,
	reported_by    TEXT NOT NULL,
	by_agent       INTEGER NOT NULL,
	answer         TEXT,
	answer_version INTEGER,
	answered_by    TEXT,
	answered_at    INTEGER,
	decided_by     TEXT,
	reason         TEXT,
	decided_at     INTEGER,
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL,
	PRIMARY KEY (workspace_slug, number, key)
)`,
			`CREATE INDEX change_obligations_source ON change_obligations (workspace_slug, source) WHERE source IS NOT NULL`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	},
}

// stored is an obligation on the change Number of Workspace.
type stored struct {
	Workspace   string
	Number      int64
	Key         string
	Instruction string
	// From is the change it comes from, nil for none.
	From  *int64
	Paths []string
	State string
	// DueTold is whether nobody has to be told any more that it is due.
	DueTold    bool
	ReportedBy policy.Writer
	// ByAgent is whether its reporter is an agent.
	ByAgent  bool
	Answer   *answer
	Decision *decision

	CreatedAt, UpdatedAt time.Time
}

// in reports whether o is in one of the states.
func (o stored) in(states ...string) bool { return slices.Contains(states, o.State) }

// answer is what the author's side said was done, and the version that was
// current then.
type answer struct {
	Comment string
	Version int64
	By      policy.Writer
	At      time.Time
}

// decision is a confirmation, without a reason, or a dismissal. By is nil
// for one of the hub's.
type decision struct {
	By     *policy.Writer
	Reason *string
	At     time.Time
}

// columns are the columns scan reads, in its order.
const columns = `number, key, instruction, source, paths, state, due_told, reported_by, by_agent,
	answer, answer_version, answered_by, answered_at, decided_by, reason, decided_at, created_at, updated_at`

// read are the obligations on the change number of the workspace slug by
// key, read through q.
func read(ctx context.Context, q policy.Querier, slug string, number int64) ([]stored, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+columns+` FROM change_obligations
WHERE workspace_slug = ? AND number = ? ORDER BY key`, slug, number)
	if err != nil {
		return nil, fmt.Errorf("read the obligations of %s: %w", change.Ref(slug, number), err)
	}
	defer rows.Close()
	var out []stored
	for rows.Next() {
		o, err := scan(rows, slug)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// readKey is the obligation key on the change, and whether there is one.
func readKey(ctx context.Context, q policy.Querier, slug string, number int64, key string) (stored, bool, error) {
	o, err := scan(q.QueryRowContext(ctx, `SELECT `+columns+` FROM change_obligations
WHERE workspace_slug = ? AND number = ? AND key = ?`, slug, number, key), slug)
	if errors.Is(err, sql.ErrNoRows) {
		return stored{}, false, nil
	}
	return o, err == nil, err
}

// scan reads one row of columns.
func scan(row interface{ Scan(...any) error }, slug string) (stored, error) {
	o := stored{Workspace: slug}
	var paths, reportedBy string
	var comment, answeredBy, decidedBy, reason sql.NullString
	var version, answeredAt, decidedAt sql.NullInt64
	var created, updated int64
	if err := row.Scan(&o.Number, &o.Key, &o.Instruction, &o.From, &paths, &o.State, &o.DueTold, &reportedBy, &o.ByAgent,
		&comment, &version, &answeredBy, &answeredAt, &decidedBy, &reason, &decidedAt, &created, &updated); err != nil {
		return stored{}, err
	}
	o.CreatedAt, o.UpdatedAt = instant(created), instant(updated)
	if err := errors.Join(json.Unmarshal([]byte(paths), &o.Paths), json.Unmarshal([]byte(reportedBy), &o.ReportedBy)); err != nil {
		return stored{}, err
	}
	if answeredAt.Valid {
		o.Answer = &answer{Comment: comment.String, Version: version.Int64, At: instant(answeredAt.Int64)}
		if err := json.Unmarshal([]byte(answeredBy.String), &o.Answer.By); err != nil {
			return stored{}, err
		}
	}
	if decidedAt.Valid {
		o.Decision = &decision{At: instant(decidedAt.Int64)}
		if reason.Valid {
			o.Decision.Reason = &reason.String
		}
		if decidedBy.Valid {
			if err := json.Unmarshal([]byte(decidedBy.String), &o.Decision.By); err != nil {
				return stored{}, err
			}
		}
	}
	return o, nil
}

func instant(ns int64) time.Time { return time.Unix(0, ns).UTC() }

// write stores o in tx in place of what was stored under its key.
func write(ctx context.Context, tx *sql.Tx, o stored) error {
	encode := func(v any) string {
		// A list of strings and a writer always encode.
		b, _ := json.Marshal(v)
		return string(b)
	}
	var comment, version, answeredBy, answeredAt, decidedBy, reason, decidedAt any
	if a := o.Answer; a != nil {
		comment, version, answeredBy, answeredAt = a.Comment, a.Version, encode(a.By), a.At.UnixNano()
	}
	if d := o.Decision; d != nil {
		reason, decidedAt = d.Reason, d.At.UnixNano()
		if d.By != nil {
			decidedBy = encode(d.By)
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO change_obligations (workspace_slug, `+columns+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.Workspace, o.Number, o.Key, o.Instruction, o.From, encode(o.Paths), o.State, o.DueTold, encode(o.ReportedBy), o.ByAgent,
		comment, version, answeredBy, answeredAt, decidedBy, reason, decidedAt, o.CreatedAt.UnixNano(), o.UpdatedAt.UnixNano())
	if err != nil {
		return fmt.Errorf("store the obligation %s of %s: %w", o.Key, change.Ref(o.Workspace, o.Number), err)
	}
	return nil
}

// undismissed is how many obligations of the change are not dismissed.
func undismissed(ctx context.Context, tx *sql.Tx, slug string, number int64) (n int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_obligations
WHERE workspace_slug = ? AND number = ? AND state != 'dismissed'`, slug, number).Scan(&n)
	return n, err
}

// lift ends the hub's dismissal of o once the change it comes from is in a
// state other than abandoned, and reports whether it did: o is then as it
// was before.
func (o *stored) lift(source string) bool {
	if source == change.StateAbandoned || o.State != stateDismissed || o.Decision.By != nil {
		return false
	}
	o.State, o.Decision = stateOpen, nil
	if o.Answer != nil {
		o.State = stateAnswered
	}
	return true
}

// DueObligations are the due obligations of the change that are not decided
// (policy.Obligations). One that the hub dismissed counts again as soon as
// its source is restored, and not only once the hub has followed that.
func (c *Component) DueObligations(ctx context.Context, q policy.Querier, slug string, number int64, landing ...int64) ([]policy.DueObligation, error) {
	all, err := read(ctx, q, slug, number)
	if err != nil {
		return nil, err
	}
	from, out := c.sourcesOf(q, slug), []policy.DueObligation{}
	for _, n := range landing {
		from.states[n] = change.StateLanded
	}
	for _, o := range all {
		if o.From != nil {
			source, err := from.state(ctx, *o.From)
			if err != nil {
				return nil, err
			}
			o.lift(source)
		}
		if !o.in(stateOpen, stateAnswered) {
			continue
		}
		due, err := from.due(ctx, o)
		if err != nil {
			return nil, err
		}
		if due {
			out = append(out, policy.DueObligation{Key: o.Key, State: o.State, From: o.From, Reporter: *o.ReportedBy.Username, ByAgent: o.ByAgent})
		}
	}
	return out, nil
}

// sources reads the states of the changes that obligations come from, each
// once.
type sources struct {
	changes Changes
	q       policy.Querier
	slug    string
	states  map[int64]string
}

func (c *Component) sourcesOf(q policy.Querier, slug string) *sources {
	return &sources{changes: c.deps.Changes, q: q, slug: slug, states: map[int64]string{}}
}

// state is the state of the change number.
func (s *sources) state(ctx context.Context, number int64) (string, error) {
	if state, ok := s.states[number]; ok {
		return state, nil
	}
	ch, err := s.changes.ReadChange(ctx, s.q, s.slug, number)
	if err != nil {
		return "", fmt.Errorf("read the source of an obligation: %w", err)
	}
	s.states[number] = ch.State
	return ch.State, nil
}

// due reports whether o is due: it comes from no change, or from one that
// landed. It is read from the source and not from a copy, so that a landing
// judged after the land of the source does not wait for a later step that
// notes it.
func (s *sources) due(ctx context.Context, o stored) (bool, error) {
	if o.From == nil {
		return true, nil
	}
	state, err := s.state(ctx, *o.From)
	return state == change.StateLanded, err
}

// sameContent reports whether a and b ask the same.
func sameContent(a, b stored) bool {
	return a.Instruction == b.Instruction && slices.Equal(a.Paths, b.Paths) &&
		(a.From == nil) == (b.From == nil) && (a.From == nil || *a.From == *b.From)
}
