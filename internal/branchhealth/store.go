package branchhealth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/store"
)

// maxReported is how many commits keep a result per branch and check, the
// ones reported last; a commit a red state names keeps its result beyond
// them.
const maxReported = 200

// SchemaStep creates the tables of the component. branch_checks holds the
// result of a check on a commit of a branch as it was reported last, and
// in decided the last result that was passed or failed: a check that is
// run again on the same commit is pending there, and the branch stays what
// the earlier run made it. report numbers the reports of one check on one
// branch, since two may have the same time. branch_states holds what the
// last report about a rule found: the state announced, since when, and what
// it is red for.
var SchemaStep = store.Step{
	Name:   "branch_health",
	Target: store.Main,
	Apply: func(ctx context.Context, tx *sql.Tx) error {
		for _, stmt := range []string{
			`CREATE TABLE branch_checks (
	workspace_slug TEXT NOT NULL,
	branch         TEXT NOT NULL,
	name           TEXT NOT NULL,
	sha            TEXT NOT NULL,
	status         TEXT NOT NULL CHECK (status IN ('pending', 'passed', 'failed')),
	summary        TEXT NOT NULL,
	url            TEXT,
	details        TEXT,
	actor_type     TEXT NOT NULL,
	actor_id       TEXT,
	username       TEXT,
	updated_at     INTEGER NOT NULL,
	report         INTEGER NOT NULL,
	decided        TEXT CHECK (decided IN ('passed', 'failed')),
	decided_url    TEXT,
	decided_at     INTEGER,
	decided_report INTEGER,
	PRIMARY KEY (workspace_slug, branch, name, sha)
)`,
			`CREATE INDEX branch_checks_commit ON branch_checks (workspace_slug, sha, branch, name)`,
			`CREATE TABLE branch_states (
	workspace_slug TEXT NOT NULL,
	branch         TEXT NOT NULL,
	rule           TEXT NOT NULL,
	state          TEXT NOT NULL CHECK (state IN ('green', 'red')),
	since          INTEGER NOT NULL,
	checks         TEXT NOT NULL,
	last_green     TEXT,
	first_red      TEXT,
	suspects       TEXT NOT NULL,
	PRIMARY KEY (workspace_slug, branch, rule)
)`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	},
}

// stored is the result of the check Name on the commit SHA of a branch as
// it was reported last.
type stored struct {
	Workspace, Branch, Name, SHA string
	policy.CheckReport
	By        policy.Writer
	UpdatedAt time.Time
}

// put stores s in tx in place of an earlier result of the check on the
// commit.
func put(ctx context.Context, tx *sql.Tx, s stored) error {
	var details any
	if s.Details != nil {
		details = string(s.Details)
	}
	at := s.UpdatedAt.UnixNano()
	_, err := tx.ExecContext(ctx, `INSERT INTO branch_checks (workspace_slug, branch, name, sha, status, summary, url, details,
	actor_type, actor_id, username, updated_at, report)
SELECT ?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, COALESCE(MAX(report), 0) + 1
FROM branch_checks WHERE workspace_slug = ?1 AND branch = ?2 AND name = ?3
ON CONFLICT (workspace_slug, branch, name, sha) DO UPDATE SET
	status = excluded.status, summary = excluded.summary, url = excluded.url, details = excluded.details,
	actor_type = excluded.actor_type, actor_id = excluded.actor_id, username = excluded.username,
	updated_at = excluded.updated_at, report = excluded.report`,
		s.Workspace, s.Branch, s.Name, s.SHA, s.Status, s.Summary, s.URL, details,
		s.By.ActorType, s.By.ActorID, s.By.Username, at)
	if err != nil || s.Status == policy.CheckPending {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE branch_checks SET decided = status, decided_url = url, decided_at = updated_at, decided_report = report
WHERE workspace_slug = ? AND branch = ? AND name = ? AND sha = ?`, s.Workspace, s.Branch, s.Name, s.SHA)
	return err
}

// onCommit is the results on the commit sha of the workspace, by branch and
// name, those of branch alone unless it is "".
func onCommit(ctx context.Context, q policy.Querier, workspace, sha, branch string) ([]stored, error) {
	rows, err := q.QueryContext(ctx, `SELECT branch, name, status, summary, url, details, actor_type, actor_id, username, updated_at
FROM branch_checks WHERE workspace_slug = ?1 AND sha = ?2 AND (?3 = '' OR branch = ?3) ORDER BY branch, name`, workspace, sha, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stored
	for rows.Next() {
		s := stored{Workspace: workspace, SHA: sha}
		var details sql.NullString
		var updated int64
		if err := rows.Scan(&s.Branch, &s.Name, &s.Status, &s.Summary, &s.URL, &details,
			&s.By.ActorType, &s.By.ActorID, &s.By.Username, &updated); err != nil {
			return nil, err
		}
		if details.Valid {
			s.Details = json.RawMessage(details.String)
		}
		s.UpdatedAt = time.Unix(0, updated).UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

// prune removes in tx the results of the check name on branch beyond those
// of the maxReported commits reported last, but none on a commit of keep.
func prune(ctx context.Context, tx *sql.Tx, workspace, branch, name string, keep []string) error {
	// A nil list would be JSON's null, a list of one NULL to SQLite, which
	// nothing is known not to be in.
	kept, err := json.Marshal(append([]string{}, keep...))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM branch_checks WHERE workspace_slug = ?1 AND branch = ?2 AND name = ?3
AND sha NOT IN (SELECT value FROM json_each(?4))
AND sha NOT IN (SELECT sha FROM branch_checks WHERE workspace_slug = ?1 AND branch = ?2 AND name = ?3 ORDER BY report DESC LIMIT ?5)`,
		workspace, branch, name, string(kept), maxReported)
	return err
}

// announced is a state as the last report about it found it. Checks are
// the failed ones, LastGreen and FirstRed those of the first of them, and
// Suspects the numbers of the changes that can have broken any.
type announced struct {
	state               string
	since               time.Time
	checks              []string
	lastGreen, firstRed *string
	suspects            []int64
}

// readAnnounced is the state last announced of branch under the rule, read
// through q; found is false when a report never decided it.
func readAnnounced(ctx context.Context, q policy.Querier, workspace, branch, rule string) (a announced, found bool, err error) {
	var since int64
	err = q.QueryRowContext(ctx, `SELECT state, since FROM branch_states
WHERE workspace_slug = ? AND branch = ? AND rule = ?`, workspace, branch, rule).Scan(&a.state, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return announced{}, false, nil
	}
	a.since = time.Unix(0, since).UTC()
	return a, err == nil, err
}

// writeAnnounced stores a in tx as the state last announced.
func writeAnnounced(ctx context.Context, tx *sql.Tx, workspace, branch, rule string, a announced) error {
	checks, err := json.Marshal(a.checks)
	if err != nil {
		return err
	}
	suspects, err := json.Marshal(a.suspects)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO branch_states
(workspace_slug, branch, rule, state, since, checks, last_green, first_red, suspects) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		workspace, branch, rule, a.state, a.since.UnixNano(), string(checks), a.lastGreen, a.firstRed, string(suspects))
	return err
}

// WorkspaceDeleted deletes every result and state of the workspace slug in
// tx, the teardown's transaction, so that a workspace registered later
// under the same slug starts with none
// (docs/adr/07-register-the-teardown-collaborators-on-the-workspace-service.md).
func (c *Component) WorkspaceDeleted(ctx context.Context, tx *sql.Tx, slug string) error {
	for _, table := range []string{"branch_checks", "branch_states"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_slug = ?`, slug); err != nil {
			return fmt.Errorf("delete the %s of %s: %w", table, slug, err)
		}
	}
	return nil
}
