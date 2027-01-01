package policy

import (
	"context"
	"database/sql"
	"sync"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
)

// EventWriter takes the policy events in the caller's transaction, which an
// error from it rolls back.
type EventWriter interface {
	Emit(ctx context.Context, tx *sql.Tx, in event.Input) (event.Record, error)
}

// Users is what the validator asks about the users a document names, each
// by exactly the username and whatever the user's status: the kind of the
// user, which says whether a user record exists, and whether the user is an
// agent assigned to a workspace. A failure of a lookup is returned as an
// error, never as a missing user, so that a document is not refused for a
// user or an assignment the store could not read.
type Users interface {
	// UserKind is the kind of the user username, identity.KindPerson or
	// identity.KindAgent, read from one record; it is "" when nobody has
	// the username.
	UserKind(ctx context.Context, username string) (string, error)
	// AssignedAgent reports whether username is that of an agent assigned
	// to the workspace slug.
	AssignedAgent(ctx context.Context, slug, username string) (bool, error)
}

// Querier is what a read goes through: the store's *sql.DB or the caller's
// open *sql.Tx, so that an evaluation, and the evidence it asks for, see
// what the caller's transaction wrote.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Workspace is what the policy routes know of a workspace besides the
// access decision: its kind (repository or fork), its status, and its
// default branch, "" for none.
type Workspace struct {
	Kind, Status, DefaultBranch string
}

// WorkspaceReader reads a workspace record through q, the caller's
// transaction or the store; found is false for a slug no workspace has.
type WorkspaceReader interface {
	Workspace(ctx context.Context, q Querier, slug string) (w Workspace, found bool, err error)
}

// Changes is what the policy reads and writes of the change records, which
// the change component keeps: the numbers of a workspace's draft and open
// changes, a change, the change with its next move, its versions with the credential that created each,
// one of its versions alone (found is false for a version it does not
// have), the cause it cannot land for whatever the policy requires, its
// landing,
// and the announcement step that is the one writer of parley.change.ready.
// Every call goes through the caller's querier or transaction.
type Changes interface {
	DraftAndOpen(ctx context.Context, q change.Querier, workspace string) ([]int64, error)
	RevertLanded(ctx context.Context, q change.Querier, workspace string, number int64) (bool, error)
	ReadChange(ctx context.Context, q change.Querier, workspace string, number int64) (change.Change, error)
	WithNext(ctx context.Context, q change.Querier, ch change.Change) (change.Change, error)
	ReadVersions(ctx context.Context, q change.Querier, workspace string, number int64) ([]change.Version, error)
	ReadVersion(ctx context.Context, q change.Querier, workspace string, number, version int64) (change.Version, bool, error)
	LandingCause(ctx context.Context, q change.Querier, ch change.Change) (*string, error)
	SetLanding(ctx context.Context, tx *sql.Tx, workspace string, number int64, l change.Landing) error
	AnnounceLandable(ctx context.Context, tx *sql.Tx, workspace string, number int64) error
}

// LandByAuthor answers, through q, the effective setting land.by_author of
// the workspace slug: whether the author of a change may land it.
type LandByAuthor func(ctx context.Context, q Querier, slug string) (bool, error)

// LandedVersion is what a land did with one change: the version it landed,
// who asked for it, and the reason of the override it applied, nil for a
// land that needed none.
type LandedVersion struct {
	Version  int64
	By       Writer
	Override *string
}

// LandOf answers, through q, what the land id of the workspace slug did with
// the change number, which its record of the land names.
type LandOf func(ctx context.Context, q Querier, slug, id string, number int64) (LandedVersion, error)

// Repos opens the repository of the workspace slug.
type Repos func(ctx context.Context, slug string) (*gitrepo.Repo, error)

// Readable returns the readable set of the caller c, the access rule's:
// what a route that names no workspace confines its answer to, cut down,
// for a token bound to a workspace, to the workspaces its binding covers.
type Readable func(ctx context.Context, c access.Caller) (access.ReadableSet, error)

// ChangeFacts is what the evaluator knows of a change besides its files.
type ChangeFacts struct {
	// Workspace is the slug the change lives under, its target workspace.
	Workspace string
	Number    int64
	// Version is the number of the change's current version, the one its
	// files and evidence are read for.
	Version      int64
	State        string
	TargetBranch string
	Mergeable    string
	// Cause is the structural reason the change cannot land whatever its
	// requirements say (nothing_to_land, target_not_found, merge_commits,
	// unrelated_history), nil when there is none. A draft is blocked for
	// being a draft whatever Cause holds.
	Cause *string
	// Reverts is the number of the change this one reverts, nil for none.
	Reverts *int64
	// red are the rules for after landing under which the target branch is
	// broken.
	red []redRule
	// obligations are the due obligations of the change that are not
	// decided, read only when a rule asks for them.
	obligations []DueObligation
}

// The states of an obligation that is not decided.
const (
	ObligationOpen     = "open"
	ObligationAnswered = "answered"
)

// DueObligation is a due obligation of a change that is not decided: open,
// or answered and not confirmed.
type DueObligation struct {
	Key, State string
	// From is the change it comes from, nil for none.
	From *int64
	// Reporter is the username of who reported it, and ByAgent whether
	// that is an agent.
	Reporter string
	ByAgent  bool
}

// Obligations is where the policy reads what a change must account for. It
// is another feature's, which registers itself while the hub is composed
// (docs/adr/08-register-the-push-collaborators-on-the-ref-writer.md).
type Obligations interface {
	// DueObligations are those of the change number of the workspace slug
	// that are not decided, by key, read through q. The changes of landing
	// count as landed.
	DueObligations(ctx context.Context, q Querier, slug string, number int64, landing ...int64) ([]DueObligation, error)
}

// RegisterObligations makes o what the component reads the obligations of a
// change from; without one nothing is outstanding. It is called while the
// hub is composed.
func (c *Component) RegisterObligations(o Obligations) { c.obligations = o }

// dueObligations are the due obligations of the change, none when the hub
// keeps none.
func (c *Component) dueObligations(ctx context.Context, q Querier, slug string, number int64, landing ...int64) ([]DueObligation, error) {
	if c.obligations == nil {
		return nil, nil
	}
	return c.obligations.DueObligations(ctx, q, slug, number, landing...)
}

// ChangeFiles reads, through q, the files the current version of a change
// touches against its base, both paths of a rename included. A failure is
// the evaluation's failure: no status is derived from part of the files.
type ChangeFiles interface {
	Files(ctx context.Context, q Querier, workspace string, number int64) ([]string, error)
}

// EvidenceQuery is what the evidence source is asked about one requirement
// of a change: the approvals of its approvers and the results of its named
// checks on the current version (or carried over to it, unless FreshChecks),
// and the verdicts of the agents it names by username on that version
// (a verdict carried over to it included, unless FreshAgents).
type EvidenceQuery struct {
	Workspace   string
	Number      int64
	Version     int64
	Approvers   []string
	Checks      []string
	FreshChecks bool
	Agents      []string
	FreshAgents bool
}

// EvidenceAnswer is what counts toward one requirement: the approvals
// counted, whether a counted rejection is outstanding, and the status
// ("passed", "failed" or "pending") of each named check that has a result,
// the status ("approved", "rejected" or "needs_person") of each named agent
// that has a verdict, and the open question of each that needs a person. A
// named check missing from Checks has no result and is pending,
// and so is a named agent missing from Agents: it has no verdict, or its
// username names no agent assigned to the workspace.
type EvidenceAnswer struct {
	Counted              int
	RejectionOutstanding bool
	Checks               map[string]string
	Agents               map[string]string
	Questions            map[string]OpenQuestion
}

// OpenQuestion is what an agent asked and no counted approval has answered:
// the id of its verdict and the text.
type OpenQuestion struct{ ApprovalID, Question string }

// Evidence is where the evaluator reads approvals and check results, asked
// once per requirement, through the caller's querier. Counting and carrying
// over approvals and results are the evidence source's rules, not the
// evaluator's.
type Evidence interface {
	Evidence(ctx context.Context, q Querier, in EvidenceQuery) (EvidenceAnswer, error)
}

// NoEvidence is the evidence source of a hub where nothing records
// approvals or check results: no approval counted, no rejection, no check
// result. It is installed until another source is registered.
var NoEvidence Evidence = noEvidence{}

type noEvidence struct{}

func (noEvidence) Evidence(context.Context, Querier, EvidenceQuery) (EvidenceAnswer, error) {
	return EvidenceAnswer{}, nil
}

// EvidenceSlot holds the evidence source installed on a hub. Its zero value
// holds NoEvidence. It is registered on the instance while the hub is
// composed, never in a registry of the package, so that every hub has its
// own.
type EvidenceSlot struct {
	mu  sync.RWMutex
	src Evidence
}

// RegisterEvidence makes e the evidence source, replacing the one registered
// before; nil restores NoEvidence.
func (s *EvidenceSlot) RegisterEvidence(e Evidence) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.src = e
}

// InstalledEvidence is the evidence source registered last, NoEvidence when
// none is.
func (s *EvidenceSlot) InstalledEvidence() Evidence {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.src == nil {
		return NoEvidence
	}
	return s.src
}
