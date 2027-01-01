package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
)

// The verdicts a user gives on a version.
const (
	verdictApprove = "approve"
	verdictReject  = "reject"
	// verdictNeedsPerson is an agent's: it asks a person a question and
	// neither approves nor rejects.
	verdictNeedsPerson = "needs_person"
)

// verdictKinds are the verdicts, in the order they are documented.
var verdictKinds = []string{verdictApprove, verdictReject, verdictNeedsPerson}

// storedVerdict is a verdict as the store keeps it: on version Version of
// the change Number of Workspace, by the user with the username stored on
// it and the credential it was given with. CarriedFrom is the version a
// copy was carried from, nil for a verdict given on its own version.
// Question is what a needs_person verdict asks, nil for the others, and
// Answers are the ids of the questions on Version the verdict answers, of
// which none is there twice: a question or an answer that is taken back is
// gone.
type storedVerdict struct {
	ID        string
	Workspace string
	Number    int64
	Version   int64
	UserID    string
	Username  string
	// Kind is the user's, identity.KindPerson or identity.KindAgent, and ""
	// for a verdict stored before the hub kept it whose user is gone.
	Kind        string
	Credential  change.Credential
	Verdict     string
	Comment     string
	CarriedFrom *int64
	CreatedAt   time.Time
	Question    *string
	Answers     []string
	// Reviewer is what the agent said about itself.
	Reviewer reviewer
}

// reviewer is what an agent says about itself with a verdict, each nil for
// nothing said. The hub cannot check any of it.
type reviewer struct {
	Config *string `json:"config"`
	Model  *string `json:"model"`
	URL    *string `json:"url"`
}

// said is r as the routes answer it, nil when it says nothing.
func (r reviewer) said() *reviewer {
	if r == (reviewer{}) {
		return nil
	}
	return &r
}

// counting is what the counting rule knows of the verdict, but for the
// kind of its user, which it is told as the user's record has it now.
func (v storedVerdict) counting() verdict {
	return verdict{UserID: v.UserID, Username: v.Username, Credential: v.Credential, Version: v.Version}
}

// approval is a verdict as the routes answer it: by is the credential's
// type with its user, and counts_for the rules of the requirements it
// counts toward, never null. Question is null but for needs_person, and Reviewer
// where its agent said nothing about itself.
type approval struct {
	ID          string       `json:"id"`
	Change      int64        `json:"change"`
	Version     int64        `json:"version"`
	Verdict     string       `json:"verdict"`
	Comment     string       `json:"comment"`
	By          Writer       `json:"by"`
	CountsFor   []string     `json:"counts_for"`
	CarriedFrom *int64       `json:"carried_from"`
	CreatedAt   timefmt.Time `json:"created_at"`
	Question    *string      `json:"question"`
	Answers     []string     `json:"answers"`
	Reviewer    *reviewer    `json:"reviewer"`
}

// approvalOf is v as the routes answer it, counting toward the rules
// countsFor names.
func approvalOf(v storedVerdict, countsFor []string) approval {
	if countsFor == nil {
		countsFor = []string{}
	}
	if v.Answers == nil {
		v.Answers = []string{}
	}
	return approval{
		ID: v.ID, Change: v.Number, Version: v.Version, Verdict: v.Verdict, Comment: v.Comment,
		By:        Writer{ActorType: v.Credential.Type, ActorID: new(v.UserID), Username: new(v.Username)},
		CountsFor: countsFor, CarriedFrom: v.CarriedFrom, CreatedAt: timefmt.Time(v.CreatedAt),
		Question: v.Question, Answers: v.Answers, Reviewer: v.Reviewer.said(),
	}
}

// replaceVerdict stores v in tx in place of the verdict its user had on its
// version, and returns it as stored and whether there was one. An approval
// keeps the answers of the approval it replaces, so that a person who
// approves again takes back no answer. Deleting and inserting in the
// one write transaction leaves the user with exactly one verdict there,
// since write transactions run one at a time; the unique key of the table
// stays as a backstop.
func replaceVerdict(ctx context.Context, tx *sql.Tx, v storedVerdict) (stored storedVerdict, replaced bool, err error) {
	given, err := readVerdicts(ctx, tx, v.Workspace, v.Number, verdictFilter{Version: v.Version})
	if err != nil {
		return storedVerdict{}, false, err
	}
	for _, old := range given {
		if old.UserID != v.UserID {
			continue
		}
		replaced = true
		if old.Verdict == verdictApprove && v.Verdict == verdictApprove {
			v.Answers = distinct(slices.Concat(old.Answers, v.Answers))
		}
		if err := deleteVerdict(ctx, tx, old.ID); err != nil {
			return storedVerdict{}, false, err
		}
	}
	if err := insertVerdict(ctx, tx, v); err != nil {
		return storedVerdict{}, false, err
	}
	return v, replaced, insertAnswers(ctx, tx, v)
}

// insertAnswers stores what v answers in tx, where v and the questions are
// stored already.
func insertAnswers(ctx context.Context, tx *sql.Tx, v storedVerdict) error {
	for _, question := range v.Answers {
		if _, err := tx.ExecContext(ctx, `INSERT INTO change_answers (approval_id, question_id) VALUES (?, ?)`, v.ID, question); err != nil {
			return err
		}
	}
	return nil
}

// insertVerdict stores v in tx, without what it answers (insertAnswers).
func insertVerdict(ctx context.Context, tx *sql.Tx, v storedVerdict) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO change_approvals
(id, workspace_slug, number, version, user_id, username, credential_type, credential_id, verdict, comment, carried_from, created_at, question,
reviewer_config, reviewer_model, reviewer_url, user_kind)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		v.ID, v.Workspace, v.Number, v.Version, v.UserID, v.Username, v.Credential.Type, v.Credential.ID,
		v.Verdict, v.Comment, v.CarriedFrom, v.CreatedAt.UnixNano(), v.Question,
		v.Reviewer.Config, v.Reviewer.Model, v.Reviewer.URL, v.Kind)
	return err
}

// verdictColumns are the columns scanVerdict reads, in its order.
const verdictColumns = `id, workspace_slug, number, version, user_id, username, credential_type, credential_id,
verdict, comment, carried_from, created_at, question, reviewer_config, reviewer_model, reviewer_url,
COALESCE(user_kind, '')`

// verdictSeconds is created_at, stored in nanoseconds, at the resolution
// the approval object shows it, so that the list's order is the order of
// the values the caller sees, and ties among them go by id.
const verdictSeconds = `(created_at / 1000000000)`

// newestFirst is the order the lists of verdicts have, and afterPosition the
// condition that a verdict comes after a position in it: its seconds, twice,
// and its id.
const (
	newestFirst   = ` ORDER BY ` + verdictSeconds + ` DESC, id DESC`
	afterPosition = `(` + verdictSeconds + ` < ? OR (` + verdictSeconds + ` = ? AND id < ?))`
)

// verdictPosition is a verdict's place in the list's order.
type verdictPosition struct {
	Seconds int64  `json:"t"`
	ID      string `json:"id"`
}

// positionOf is a's place in the list's order.
func positionOf(a approval) any {
	return verdictPosition{time.Time(a.CreatedAt).Unix(), a.ID}
}

// verdictFilter narrows the verdicts of a change: to those on Version, all
// of them for 0; to those after the position After in the list's order,
// from the first for nil; to the first Limit of them, all for 0.
type verdictFilter struct {
	Version int64
	After   *verdictPosition
	Limit   int
}

// readVerdicts is the verdicts of the change number of the workspace that
// f lets through, read through q, newest first: by created_at, as shown,
// descending, then by id descending.
func readVerdicts(ctx context.Context, q Querier, workspace string, number int64, f verdictFilter) ([]storedVerdict, error) {
	where, args := []string{`workspace_slug = ?`, `number = ?`}, []any{workspace, number}
	if f.Version != 0 {
		where, args = append(where, `version = ?`), append(args, f.Version)
	}
	if f.After != nil {
		where = append(where, afterPosition)
		args = append(args, f.After.Seconds, f.After.Seconds, f.After.ID)
	}
	query := `SELECT ` + verdictColumns + ` FROM change_approvals WHERE ` + strings.Join(where, ` AND `) + newestFirst
	if f.Limit > 0 {
		query, args = query+` LIMIT ?`, append(args, f.Limit)
	}
	out, err := queryVerdicts(ctx, q, query, args...)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	answers, err := readAnswers(ctx, q, workspace, number)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Answers = answers[out[i].ID]
	}
	return out, nil
}

// queryVerdicts are the rows of verdictColumns that query selects through
// q, without what they answer. They are read before it returns, since a
// second query beside them would need a second connection outside a
// transaction.
func queryVerdicts(ctx context.Context, q Querier, query string, args ...any) ([]storedVerdict, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedVerdict
	for rows.Next() {
		v, err := scanVerdict(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// readAnswers is what the verdicts of the change number of the workspace
// answer, read through q: the ids of the questions by the id of the
// verdict, in the order they were stored.
func readAnswers(ctx context.Context, q Querier, workspace string, number int64) (map[string][]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT a.approval_id, a.question_id FROM change_answers a
JOIN change_approvals v ON v.id = a.approval_id WHERE v.workspace_slug = ? AND v.number = ? ORDER BY a.rowid`, workspace, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var verdict, question string
		if err := rows.Scan(&verdict, &question); err != nil {
			return nil, err
		}
		out[verdict] = append(out[verdict], question)
	}
	return out, rows.Err()
}

// readVerdict is the verdict id of the change number of the workspace,
// without what it answers, read through q; found is false when the change has no verdict of that
// id, also when another change has one.
func readVerdict(ctx context.Context, q Querier, workspace string, number int64, id string) (v storedVerdict, found bool, err error) {
	v, err = scanVerdict(q.QueryRowContext(ctx, `SELECT `+verdictColumns+` FROM change_approvals
WHERE workspace_slug = ? AND number = ? AND id = ?`, workspace, number, id))
	if errors.Is(err, sql.ErrNoRows) {
		return storedVerdict{}, false, nil
	}
	return v, err == nil, err
}

// scanVerdict reads a row of verdictColumns.
func scanVerdict(row interface{ Scan(...any) error }) (storedVerdict, error) {
	var (
		v       storedVerdict
		created int64
	)
	if err := row.Scan(&v.ID, &v.Workspace, &v.Number, &v.Version, &v.UserID, &v.Username, &v.Credential.Type,
		&v.Credential.ID, &v.Verdict, &v.Comment, &v.CarriedFrom, &created, &v.Question,
		&v.Reviewer.Config, &v.Reviewer.Model, &v.Reviewer.URL, &v.Kind); err != nil {
		return storedVerdict{}, err
	}
	v.CreatedAt = time.Unix(0, created).UTC()
	return v, nil
}

// deleteVerdict removes the verdict id in tx, and only it: a copy of it
// carried to another version is a verdict of its own.
func deleteVerdict(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM change_approvals WHERE id = ?`, id)
	return err
}

// listApprovals is the verdicts of the change ch that f lets through, read
// through q, newest first, as the routes answer them: counts_for is
// decided when they are read, against the landing stored for the change's
// current version, so that it follows the policy and the versions as they
// are now.
func (c *Component) listApprovals(ctx context.Context, q Querier, ch change.Change, f verdictFilter) ([]approval, error) {
	verdicts, err := readVerdicts(ctx, q, ch.WorkspaceSlug, ch.Number, f)
	if err != nil || len(verdicts) == 0 {
		return []approval{}, err
	}
	reqs, err := requirementsOf(ch.Landing)
	if err != nil {
		return nil, err
	}
	k, err := c.newCounter(ctx, q, ch.WorkspaceSlug, ch.Number, ch.Version, reqs)
	if err != nil {
		return nil, err
	}
	out := make([]approval, 0, len(verdicts))
	for _, v := range verdicts {
		countsFor, err := k.countsFor(ctx, v)
		if err != nil {
			return nil, err
		}
		out = append(out, approvalOf(v, countsFor))
	}
	return out, nil
}

// requirementsOf is the requirements of the landing l as the change record
// stores them, which the evaluation wrote from Requirement values.
func requirementsOf(l change.Landing) ([]Requirement, error) {
	reqs := make([]Requirement, 0, len(l.Requirements))
	for _, raw := range l.Requirements {
		var r Requirement
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("decode a stored requirement: %w", err)
		}
		reqs = append(reqs, r)
	}
	return reqs, nil
}

// counter decides which requirements of one change the verdicts on it
// count toward, reading through q, once, the workspace's owner and
// organization and who created each version, and, the first time each is
// asked about, a user's memberships, whether a user is an agent, and the
// agent a username names in the workspace.
type counter struct {
	q          Querier
	workspace  string
	owner, org string
	current    int64
	creators   []versionCreator
	reqs       []Requirement
	members    map[string]bool
	// agents is whether each user asked about, by id, is an agent.
	agents map[string]bool
	// assigned is, by username, the id of the agent of that username
	// assigned to the workspace, "" when there is none.
	assigned map[string]string
}

// newCounter is the counter of the change number of the workspace against
// the requirements reqs of its landing for version current: the one stored
// for its current version, or the one a land of an older version is judged
// with.
func (c *Component) newCounter(ctx context.Context, q Querier, workspace string, number, current int64, reqs []Requirement) (*counter, error) {
	versions, err := c.deps.Changes.ReadVersions(ctx, q, workspace, number)
	if err != nil {
		return nil, err
	}
	return counterOf(ctx, q, workspace, current, versions, reqs)
}

// counterOf is newCounter for a change whose versions the caller read
// through q already.
func counterOf(ctx context.Context, q Querier, workspace string, current int64, versions []change.Version, reqs []Requirement) (*counter, error) {
	rec, _, err := access.RecordBySlug(ctx, q, workspace)
	if err != nil {
		return nil, err
	}
	return &counter{q: q, workspace: workspace, owner: rec.OwnerID, org: rec.OrgID, current: current,
		creators: creatorsOf(versions), reqs: reqs, members: map[string]bool{},
		agents: map[string]bool{}, assigned: map[string]string{}}, nil
}

// countsFor is the rules of the requirements v counts toward, in the
// landing's order: those whose approvers a person's verdict counts for,
// and those whose entry for an agent takes its status from the agent's
// verdict. A verdict on another version than the current one counts
// toward none: the landing is the current version's.
func (k *counter) countsFor(ctx context.Context, v storedVerdict) ([]string, error) {
	out := []string{}
	for _, r := range k.reqs {
		ok, err := k.counts(ctx, v, r.Approvals.Approvers)
		if err == nil && !ok {
			ok, err = k.decides(ctx, v, r)
		}
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, r.Rule)
		}
	}
	return out, nil
}

// counts reports whether v counts toward a requirement whose approvers are
// approvers. Only a verdict on the counter's version can: the requirement
// is that version's. A verdict of an agent never does, by the counting
// rule, which is told the kind here: it is read from the user's record,
// since a verdict stored before the hub kept it may have none; a user who no longer exists is counted as
// the verdict's stored username says.
func (k *counter) counts(ctx context.Context, v storedVerdict, approvers []string) (bool, error) {
	if v.Version != k.current || len(approvers) == 0 {
		return false, nil
	}
	cv, pool, err := k.known(ctx, v.counting())
	return err == nil && counts(cv, approvers, pool, k.creators), err
}

// known is v with the kind of its user, and the pool of approvers as far as
// it tells whether that user is among them.
func (k *counter) known(ctx context.Context, v verdict) (verdict, approverPool, error) {
	var err error
	if v.Agent, err = k.isAgent(ctx, v.UserID); err != nil {
		return verdict{}, approverPool{}, err
	}
	member, err := k.isMember(ctx, v.UserID)
	return v, approverPool{Owner: k.owner, Members: map[string]bool{v.UserID: member}}, err
}

// decides reports whether an entry of r's agents takes its status from v:
// v is on the counter's version, its user is the agent the entry's
// username names in the workspace now, and the entry is not pending. A
// user has one verdict on a version, so an entry that has a status has it
// from that verdict; one left pending, as for a copy carried under
// fresh_agents, has it from none.
func (k *counter) decides(ctx context.Context, v storedVerdict, r Requirement) (bool, error) {
	if v.Version != k.current {
		return false, nil
	}
	for _, a := range r.Agents {
		if a.Status == agentPending {
			continue
		}
		id, err := k.assignedAgent(ctx, a.Username)
		if err != nil {
			return false, err
		}
		if id != "" && id == v.UserID {
			return true, nil
		}
	}
	return false, nil
}

// assignedAgent is the id of the agent the username names among those
// assigned to the workspace, "" when it names none.
func (k *counter) assignedAgent(ctx context.Context, username string) (string, error) {
	if id, ok := k.assigned[username]; ok {
		return id, nil
	}
	id, _, err := access.AssignedAgent(ctx, k.q, k.workspace, username)
	if err != nil {
		return "", err
	}
	k.assigned[username] = id
	return id, nil
}

// isAgent reports whether the user is an agent; nobody is none.
func (k *counter) isAgent(ctx context.Context, user string) (bool, error) {
	if a, ok := k.agents[user]; ok {
		return a, nil
	}
	u, err := identity.UserByID(ctx, k.q, user)
	if err != nil && !errors.Is(err, identity.ErrNotFound) {
		return false, err
	}
	k.agents[user] = err == nil && u.Kind == identity.KindAgent
	return k.agents[user], nil
}

// isMember reports whether the user is a member of the workspace's
// organization, as the access rule decides it: through the user's active
// organizations. A workspace of no organization has no members.
func (k *counter) isMember(ctx context.Context, user string) (bool, error) {
	if k.org == "" {
		return false, nil
	}
	if m, ok := k.members[user]; ok {
		return m, nil
	}
	orgs, err := identity.ActiveOrgIDs(ctx, k.q, user)
	if err != nil {
		return false, err
	}
	k.members[user] = slices.Contains(orgs, k.org)
	return k.members[user], nil
}
