package policy

import (
	"context"
	"database/sql"

	"github.com/agent-fox-dev/parley/internal/store"
)

// ReviewStep creates the store schema of the evidence policy counts: the
// verdicts users gave on versions of changes, one per user and version, and
// the check results runners reported, one per version and check name. A
// verdict keeps the username and the credential it was given with, since
// the counting rule compares both; carried_from names the version a copy
// was carried from, null for a verdict given on its own version. Times are
// in nanoseconds.
//
// The credential that created each version is not kept here: the change
// component stores it with the version, also when a raced write
// re-attributes it, and the counting reads it from there (ReadVersions).
// Like the policy revisions, the tables have no foreign key to the
// changes: the teardown of a workspace deletes its rows (WorkspaceDeleted),
// so that a change numbered again after a delete starts with none.
var ReviewStep = store.Step{
	Name:   "change_approvals_checks",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		for _, stmt := range []string{
			`CREATE TABLE change_approvals (
	id              TEXT PRIMARY KEY,
	workspace_slug  TEXT NOT NULL,
	number          INTEGER NOT NULL,
	version         INTEGER NOT NULL CHECK (version > 0),
	user_id         TEXT NOT NULL,
	username        TEXT NOT NULL,
	credential_type TEXT NOT NULL,
	credential_id   TEXT NOT NULL,
	verdict         TEXT NOT NULL CHECK (verdict IN ('approve', 'reject')),
	comment         TEXT NOT NULL,
	carried_from    INTEGER,
	created_at      INTEGER NOT NULL,
	UNIQUE (workspace_slug, number, version, user_id)
)`,
			`CREATE TABLE change_checks (
	workspace_slug TEXT NOT NULL,
	number         INTEGER NOT NULL,
	version        INTEGER NOT NULL CHECK (version > 0),
	name           TEXT NOT NULL,
	status         TEXT NOT NULL CHECK (status IN ('pending', 'passed', 'failed')),
	summary        TEXT NOT NULL,
	url            TEXT,
	details        TEXT,
	actor_type     TEXT NOT NULL,
	actor_id       TEXT,
	username       TEXT,
	updated_at     INTEGER NOT NULL,
	PRIMARY KEY (workspace_slug, number, version, name)
)`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	},
}

// ReviewRequestsStep creates the record of the review requests written:
// one row per change, version and agent, by the agent's user id, so that
// an agent is asked once for a version however often the landing is
// stored, also once the event log's retention has removed the event, and
// an agent created later under a deleted agent's username is asked for
// itself. requested_at is in nanoseconds. It applies after ReviewStep, and
// like its tables has no foreign key: the teardown of a workspace deletes
// its rows (WorkspaceDeleted).
var ReviewRequestsStep = store.Step{
	Name:   "change_review_requests",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE change_review_requests (
	workspace_slug TEXT NOT NULL,
	number         INTEGER NOT NULL,
	version        INTEGER NOT NULL CHECK (version > 0),
	agent_id       TEXT NOT NULL,
	requested_at   INTEGER NOT NULL,
	PRIMARY KEY (workspace_slug, number, version, agent_id)
)`)
		return err
	},
}

// EscalationStep lets a verdict be needs_person, with its question, and
// creates the record of the questions each verdict answers. The check on
// the verdicts cannot be altered in SQLite, so the table is made anew with
// every row of the old one, and applies after ReviewStep. An answer joins
// two verdicts on one version and goes with either, by the foreign keys,
// whichever statement deletes it.
var EscalationStep = store.Step{
	Name:   "change_approvals_questions",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		for _, stmt := range []string{
			`CREATE TABLE change_approvals_new (
	id              TEXT PRIMARY KEY,
	workspace_slug  TEXT NOT NULL,
	number          INTEGER NOT NULL,
	version         INTEGER NOT NULL CHECK (version > 0),
	user_id         TEXT NOT NULL,
	username        TEXT NOT NULL,
	credential_type TEXT NOT NULL,
	credential_id   TEXT NOT NULL,
	verdict         TEXT NOT NULL CHECK (verdict IN ('approve', 'reject', 'needs_person')),
	comment         TEXT NOT NULL,
	carried_from    INTEGER,
	created_at      INTEGER NOT NULL,
	question        TEXT CHECK ((question IS NOT NULL) = (verdict = 'needs_person')),
	UNIQUE (workspace_slug, number, version, user_id)
)`,
			`INSERT INTO change_approvals_new
(id, workspace_slug, number, version, user_id, username, credential_type, credential_id, verdict, comment, carried_from, created_at)
SELECT id, workspace_slug, number, version, user_id, username, credential_type, credential_id, verdict, comment, carried_from, created_at
FROM change_approvals`,
			`DROP TABLE change_approvals`,
			`ALTER TABLE change_approvals_new RENAME TO change_approvals`,
			`CREATE TABLE change_answers (
	approval_id TEXT NOT NULL REFERENCES change_approvals (id) ON DELETE CASCADE,
	question_id TEXT NOT NULL REFERENCES change_approvals (id) ON DELETE CASCADE,
	PRIMARY KEY (approval_id, question_id)
)`,
			`CREATE INDEX change_answers_question ON change_answers (question_id)`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	},
}

// ReviewerStep adds what an agent says about itself with a verdict: its
// configuration, its model and where its run is shown, each null where it
// said nothing, as for every verdict stored before. It applies after
// EscalationStep, which makes the table anew with the columns it knows.
var ReviewerStep = store.Step{
	Name:   "change_approvals_reviewer",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `ALTER TABLE change_approvals ADD COLUMN reviewer_config TEXT;
ALTER TABLE change_approvals ADD COLUMN reviewer_model TEXT;
ALTER TABLE change_approvals ADD COLUMN reviewer_url TEXT;`)
		return err
	},
}

// VerdictKindStep stores with each verdict whether a person or an agent gave
// it, which the user's record no longer tells once the user is deleted. A
// verdict stored before takes the kind from the user that exists, and a
// question is an agent's; the kind of any other whose user is gone is not
// known, and null. It applies after EscalationStep and after the step that
// gives the users their kind.
var VerdictKindStep = store.Step{
	Name:   "change_approvals_user_kind",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `ALTER TABLE change_approvals ADD COLUMN user_kind TEXT;
UPDATE change_approvals SET user_kind = CASE WHEN verdict = 'needs_person' THEN 'agent'
	ELSE (SELECT kind FROM users WHERE users.id = user_id) END;`)
		return err
	},
}
