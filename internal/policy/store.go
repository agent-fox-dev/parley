package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/parley/internal/server/timefmt"
	"github.com/agent-fox-dev/parley/internal/store"
)

// SchemaStep creates the store schema of the policy revisions: one row per
// revision a workspace's policy was replaced with, keyed by the workspace's
// slug and the revision, holding the document in normal form, when it was
// written and by whom. Revision 0, the never-set document, is never stored.
// Like the access records, the table has no foreign key to the workspaces:
// the teardown of a workspace deletes its rows (WorkspaceDeleted).
var SchemaStep = store.Step{
	Name:   "policy_revisions",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE policy_revisions (
	workspace_slug TEXT NOT NULL,
	revision       INTEGER NOT NULL CHECK (revision > 0),
	document       TEXT NOT NULL,
	updated_at     INTEGER NOT NULL,
	actor_type     TEXT NOT NULL,
	actor_id       TEXT,
	username       TEXT,
	PRIMARY KEY (workspace_slug, revision)
)`)
		return err
	},
}

// Writer is who wrote a revision: the type of the credential (api_key, pat
// or admin_token) and, for a user's credential, the user's id and
// username; both are nil for the admin token.
type Writer struct {
	ActorType string  `json:"actor_type"`
	ActorID   *string `json:"actor_id"`
	Username  *string `json:"username"`
}

// Revision is one revision of a workspace's policy: its number, its
// document in normal form, and when and by whom it was written. Revision 0
// is the never-set document, with UpdatedAt and UpdatedBy nil.
type Revision struct {
	Number    int64
	Document  Document
	UpdatedAt *time.Time
	UpdatedBy *Writer
}

// revisionZero is the revision of a workspace that never set a policy, and
// of every task fork.
var revisionZero = Revision{Document: NeverSet}

// MarshalJSON writes the revision as the policy routes answer it:
// revision, default, rules, after_landing, updated_at (whole seconds in UTC) and
// updated_by, the last two null for revision 0.
func (r Revision) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Revision     int64              `json:"revision"`
		Default      Require            `json:"default"`
		Rules        []Rule             `json:"rules"`
		AfterLanding []AfterLandingRule `json:"after_landing"`
		UpdatedAt    *timefmt.Time      `json:"updated_at"`
		UpdatedBy    *Writer            `json:"updated_by"`
	}{r.Number, r.Document.Default, r.Document.Rules, r.Document.AfterLanding, timefmt.Optional(r.UpdatedAt), r.UpdatedBy})
}

// selectRevision reads the columns scanRevision reads.
const selectRevision = `SELECT revision, document, updated_at, actor_type, actor_id, username FROM policy_revisions`

// CurrentRevision reads, through q, the current revision of the workspace
// slug: the highest stored, or revision 0 when none is.
func CurrentRevision(ctx context.Context, q Querier, slug string) (Revision, error) {
	row := q.QueryRowContext(ctx, selectRevision+` WHERE workspace_slug = ? ORDER BY revision DESC LIMIT 1`, slug)
	rev, err := scanRevision(row)
	if errors.Is(err, sql.ErrNoRows) {
		return revisionZero, nil
	}
	if err != nil {
		return Revision{}, fmt.Errorf("read the current policy revision of %s: %w", slug, err)
	}
	return rev, nil
}

// RevisionAt reads, through q, revision n of the workspace slug. Revision 0
// is found only while no revision is stored, since it stops being the
// policy, and is never kept, once one is; any other revision is found
// while it is stored.
func RevisionAt(ctx context.Context, q Querier, slug string, n int64) (Revision, bool, error) {
	if n == 0 {
		cur, err := CurrentRevision(ctx, q, slug)
		return cur, err == nil && cur.Number == 0, err
	}
	rev, err := scanRevision(q.QueryRowContext(ctx, selectRevision+` WHERE workspace_slug = ? AND revision = ?`, slug, n))
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, false, nil
	}
	if err != nil {
		return Revision{}, false, fmt.Errorf("read policy revision %d of %s: %w", n, slug, err)
	}
	return rev, true, nil
}

// InsertRevision stores rev as a revision of the workspace slug in tx. Its
// number must be positive and not stored yet, and it must say when and by
// whom it was written.
func InsertRevision(ctx context.Context, tx *sql.Tx, slug string, rev Revision) error {
	if rev.Number <= 0 || rev.UpdatedAt == nil || rev.UpdatedBy == nil {
		return fmt.Errorf("insert policy revision %d of %s: a stored revision is positive and has a time and a writer", rev.Number, slug)
	}
	doc, err := json.Marshal(rev.Document)
	if err != nil {
		return fmt.Errorf("insert policy revision %d of %s: %w", rev.Number, slug, err)
	}
	by := rev.UpdatedBy
	if _, err := tx.ExecContext(ctx, `INSERT INTO policy_revisions
	(workspace_slug, revision, document, updated_at, actor_type, actor_id, username) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		slug, rev.Number, string(doc), rev.UpdatedAt.UnixNano(), by.ActorType, by.ActorID, by.Username); err != nil {
		return fmt.Errorf("insert policy revision %d of %s: %w", rev.Number, slug, err)
	}
	return nil
}

// keptRevisions is how many revisions of a workspace's policy are kept: a
// replacement drops the ones below the highest keptRevisions in its own
// transaction, so that no maintenance task is needed.
const keptRevisions = 50

// ErrRevisionMismatch is the answer of Replace when the revision the caller
// expected is not the stored one.
var ErrRevisionMismatch = errors.New("the policy's revision is not the one expected")

// Replace stores doc in tx as the next revision of the workspace slug's
// policy, written by by at at, drops the revisions that are no longer kept,
// and returns the new revision. With ifMatch set and different from the
// stored revision it writes nothing and returns ErrRevisionMismatch. The
// read and the write are in tx, and the store runs one write transaction at
// a time, so concurrent replacements get consecutive revisions and only one
// of two with the same ifMatch is stored.
func Replace(ctx context.Context, tx *sql.Tx, slug string, doc Document, ifMatch *int64, by Writer, at time.Time) (Revision, error) {
	cur, err := CurrentRevision(ctx, tx, slug)
	if err != nil {
		return Revision{}, err
	}
	if ifMatch != nil && *ifMatch != cur.Number {
		return Revision{}, ErrRevisionMismatch
	}
	rev := Revision{Number: cur.Number + 1, Document: doc, UpdatedAt: &at, UpdatedBy: &by}
	if err := InsertRevision(ctx, tx, slug, rev); err != nil {
		return Revision{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM policy_revisions WHERE workspace_slug = ? AND revision <= ?`,
		slug, rev.Number-keptRevisions); err != nil {
		return Revision{}, fmt.Errorf("drop the old policy revisions of %s: %w", slug, err)
	}
	return rev, nil
}

// scanRevision reads one row of selectRevision.
func scanRevision(row *sql.Row) (Revision, error) {
	var (
		rev   Revision
		doc   string
		nanos int64
		by    Writer
	)
	if err := row.Scan(&rev.Number, &doc, &nanos, &by.ActorType, &by.ActorID, &by.Username); err != nil {
		return Revision{}, err
	}
	if err := json.Unmarshal([]byte(doc), &rev.Document); err != nil {
		return Revision{}, fmt.Errorf("decode the document of revision %d: %w", rev.Number, err)
	}
	rev.UpdatedAt, rev.UpdatedBy = new(time.Unix(0, nanos).UTC()), &by
	return rev, nil
}

// WorkspaceDeleted deletes every policy revision, verdict, check result and
// record of a review request written of the workspace slug in tx, the
// teardown's transaction, so that a workspace registered later under the
// same slug starts at revision 0 and its changes, numbered again from 1,
// start with no evidence and with no agent asked
// (docs/adr/07-register-the-teardown-collaborators-on-the-workspace-service.md).
func (c *Component) WorkspaceDeleted(ctx context.Context, tx *sql.Tx, slug string) error {
	for _, d := range []struct{ table, what string }{
		{"policy_revisions", "policy revisions"},
		{"change_approvals", "verdicts"},
		{"change_checks", "check results"},
		{"change_review_requests", "review requests written"},
	} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.table+` WHERE workspace_slug = ?`, slug); err != nil {
			return fmt.Errorf("delete the %s of %s: %w", d.what, slug, err)
		}
	}
	return nil
}
