package policy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/parley/internal/access"
	"github.com/agent-fox-dev/parley/internal/change"
)

// ErrChangeNotFound is the answer of a re-evaluation for a number that
// names no change of the workspace, or a slug that names no workspace. It
// is the change component's 404 change_not_found.
var ErrChangeNotFound = change.ErrChangeNotFound

// ErrChangeClosed is the answer of a re-evaluation for a change that has
// landed or was abandoned, whose landing is kept as it was when it closed.
var ErrChangeClosed = errors.New("the change is closed")

// Reevaluate evaluates again, in a store transaction of its own, the
// landing of the change number of the workspace, as ReevaluateIn does, and
// returns it with the revision of the policy it was evaluated against.
// The revision is read inside that transaction, never before it: write
// transactions run one at a time, so one that races a replacement of the
// policy either runs first, and the replacement's pass evaluates the change
// again, or runs after it, against the new revision.
func (c *Component) Reevaluate(ctx context.Context, workspace string, number int64) (Result, int64, error) {
	var (
		res Result
		rev int64
	)
	err := c.deps.Store.Tx(ctx, func(tx *sql.Tx) (err error) {
		res, rev, err = c.ReevaluateIn(ctx, tx, workspace, number)
		return err
	})
	if err != nil {
		return Result{}, 0, err
	}
	return res, rev, nil
}

// ReevaluateIn evaluates again, in tx, the landing of the draft or open
// change number of the workspace: its current version, with the cause the
// change component reads for it, against the current revision of the
// policy of its target workspace (revision 0 for a task fork), with the
// installed evidence source. It stores the result as the change's landing,
// which asks the agents that landing waits for and were not yet asked for
// the version (LandingObserver), and then runs the change component's
// announcement step, the one writer of parley.change.ready, in tx, and
// returns the result with the revision.
// The owners of the triggers call it: a new approval or its withdrawal, a
// check report, a replacement of the policy, a changed assignment of an
// agent.
//
// A change that does not exist is ErrChangeNotFound and one that is closed
// ErrChangeClosed, with nothing written. Any other error leaves tx to be
// rolled back, the landing and the event with it.
func (c *Component) ReevaluateIn(ctx context.Context, tx *sql.Tx, workspace string, number int64) (Result, int64, error) {
	ch, err := c.openChange(ctx, tx, workspace, number)
	if err != nil {
		return Result{}, 0, err
	}
	rev, err := c.governing(ctx, tx, ch.WorkspaceSlug)
	if err != nil {
		return Result{}, 0, err
	}
	return c.reevaluate(ctx, tx, ch, rev)
}

// openChange reads, through q, the change number of the workspace, which
// must be a draft or open: ErrChangeNotFound for none, ErrChangeClosed for
// a landed or abandoned one.
func (c *Component) openChange(ctx context.Context, q Querier, workspace string, number int64) (change.Change, error) {
	ch, err := c.deps.Changes.ReadChange(ctx, q, workspace, number)
	if err != nil {
		return change.Change{}, err
	}
	if ch.State != change.StateDraft && ch.State != change.StateOpen {
		return change.Change{}, fmt.Errorf("re-evaluate %s, which is %s: %w", ch.Ref, ch.State, ErrChangeClosed)
	}
	return ch, nil
}

// reevaluate is ReevaluateIn for the draft or open change ch, read through
// tx, against rev, the revision governing reads through tx for it.
func (c *Component) reevaluate(ctx context.Context, tx *sql.Tx, ch change.Change, rev Revision) (Result, int64, error) {
	cause, err := c.deps.Changes.LandingCause(ctx, tx, ch)
	if err != nil {
		return Result{}, 0, err
	}
	files, err := c.filesOf(ctx, ch)
	if err != nil {
		return Result{}, 0, err
	}
	res, err := c.evaluate(ctx, tx, rev, ch, ch.Version, cause, listedFiles(files))
	if err != nil {
		return Result{}, 0, err
	}
	l, err := res.Landing()
	if err != nil {
		return Result{}, 0, err
	}
	// The change component tells its landing observer, the policy's
	// (LandingObserver), of the landing stored, which asks the agents it
	// waits for.
	if err := c.deps.Changes.SetLanding(ctx, tx, ch.WorkspaceSlug, ch.Number, l); err != nil {
		return Result{}, 0, err
	}
	if err := c.deps.Changes.AnnounceLandable(ctx, tx, ch.WorkspaceSlug, ch.Number); err != nil {
		return Result{}, 0, err
	}
	return res, rev.Number, nil
}

// ReevaluateWorkspace evaluates again, in tx, the landing of each draft and
// open change of the workspace, changes from its task forks included, in
// ascending number order, against what tx has written so far, and announces
// each one the new landing makes landable. Landed and abandoned changes keep
// the landing they closed with. It is the pass of every write that changes
// what the landings of a whole workspace are evaluated from: a new revision
// of its policy, and an agent assigned to it or no longer assigned, which
// changes whose verdict a requirement's agents take their status from. That
// write and every landing commit together or not at all, so the first
// failure fails the caller's transaction as a whole. It is the hub's failure
// whatever it says, a refusal of the change component included, so it is
// answered 500, never as the caller's error.
//
// Every change of the pass lives under the workspace, so the revision that
// governs them is read once, through tx, before the first one: nothing the
// pass writes changes it.
func (c *Component) ReevaluateWorkspace(ctx context.Context, tx *sql.Tx, workspace string) error {
	return c.reevaluateAll(ctx, tx, workspace, "")
}

// ReevaluateBranch is ReevaluateWorkspace for the changes into branch
// alone: the pass of a report that finds the branch broken, or good again,
// under a rule that holds changes back.
func (c *Component) ReevaluateBranch(ctx context.Context, tx *sql.Tx, workspace, branch string) error {
	return c.reevaluateAll(ctx, tx, workspace, branch)
}

// reevaluateAll is ReevaluateWorkspace for the changes into branch, into
// any for "".
func (c *Component) reevaluateAll(ctx context.Context, tx *sql.Tx, workspace, branch string) error {
	numbers, err := c.deps.Changes.DraftAndOpen(ctx, tx, workspace)
	if err != nil {
		return fmt.Errorf("list the changes of %s to re-evaluate: %v", workspace, err)
	}
	if len(numbers) == 0 {
		return nil
	}
	rev, err := c.governing(ctx, tx, workspace)
	if err != nil {
		return fmt.Errorf("read the policy governing the changes of %s: %v", workspace, err)
	}
	for _, n := range numbers {
		if err := c.reevaluateNumber(ctx, tx, workspace, n, branch, rev); err != nil {
			return fmt.Errorf("re-evaluate %s of the workspace %s: %v", change.Ref(workspace, n), workspace, err)
		}
	}
	return nil
}

// reevaluateNumber is ReevaluateIn for the change number of the workspace
// against rev, the revision that governs it, read through tx already, when
// its target is branch or branch is "".
func (c *Component) reevaluateNumber(ctx context.Context, tx *sql.Tx, workspace string, number int64, branch string, rev Revision) error {
	ch, err := c.openChange(ctx, tx, workspace, number)
	if err != nil || branch != "" && ch.TargetBranch != branch {
		return err
	}
	_, _, err = c.reevaluate(ctx, tx, ch, rev)
	return err
}

// EvaluateLanding is the landing the change component stores for the
// change ch at its version v, in tx, its transaction, with cause the
// reason it cannot land for whatever the policy requires: the evaluation
// against the current policy of its target workspace, read through tx. The
// change component's callers run the announcement step. Component is the
// change component's LandingEvaluator.
func (c *Component) EvaluateLanding(ctx context.Context, tx *sql.Tx, ch change.Change, v change.Version, cause *string) (change.Landing, error) {
	rev, err := c.governing(ctx, tx, ch.WorkspaceSlug)
	if err != nil {
		return change.Landing{}, err
	}
	res, err := c.evaluate(ctx, tx, rev, ch, v.Number, cause, c)
	if err != nil {
		return change.Landing{}, err
	}
	return res.Landing()
}

// JudgeVersion is the landing of version version of the change number of
// the workspace, whose commits are those from base ("" for none) to head,
// as a land of that version is judged, with the revision of the policy
// that judged it. The change is read, and the version judged, in one store
// transaction, so that a version recorded meanwhile cannot be judged in
// place of the one the land lands. While version is the change's current
// one, it is ReevaluateIn: the landing is stored and the change announced.
// For an older version, as for a land whose change moved on since it was
// asked, the files base..head are evaluated with the evidence of that
// version against the current revision, with no structural cause, which
// the change component measures at the current head only, and nothing is
// stored. The target branch is judged as it is at that moment
// (judgingBranch). The changes of landing land right before it, in the same
// land: an obligation that comes from one of them counts as due, in the
// answer alone, since the change does not owe it while they are not landed.
// A change that does not exist is ErrChangeNotFound and one that
// closed ErrChangeClosed, whatever the version.
func (c *Component) JudgeVersion(ctx context.Context, workspace string, number, version int64, base, head string, landing ...int64) (Result, int64, error) {
	var (
		res Result
		rev int64
	)
	err := c.judgingBranch(ctx, workspace, number, func(tx *sql.Tx, ch change.Change, governing Revision) (err error) {
		if ch.Version == version {
			if res, rev, err = c.reevaluate(ctx, tx, ch, governing); err != nil || len(landing) == 0 || !governing.Document.asksForObligations() {
				return err
			}
			cause, err := c.deps.Changes.LandingCause(ctx, tx, ch)
			if err != nil {
				return err
			}
			files, err := c.filesOf(ctx, ch)
			if err != nil {
				return err
			}
			res, err = c.evaluate(ctx, tx, governing, ch, version, cause, listedFiles(files), landing...)
			return err
		}
		files, err := c.filesBetween(ctx, ch.WorkspaceSlug, base, head)
		if err != nil {
			return err
		}
		rev = governing.Number
		res, err = c.evaluate(ctx, tx, governing, ch, version, nil, listedFiles(files), landing...)
		return err
	})
	if err != nil {
		return Result{}, 0, err
	}
	return res, rev, nil
}

// evaluate evaluates, through q, the version of the change ch with cause
// and the files files reads, against rev: the current revision of the
// policy that governs changes into its target workspace, as governing reads
// it through q. The changes of landing count as landed for what the change
// owes.
func (c *Component) evaluate(ctx context.Context, q Querier, rev Revision, ch change.Change, version int64, cause *string, files ChangeFiles, landing ...int64) (Result, error) {
	facts := factsOf(ch, version, cause)
	var err error
	if facts.red, err = c.redRules(ctx, q, &rev.Document, ch.WorkspaceSlug, ch.TargetBranch); err != nil {
		return Result{}, err
	}
	if rev.Document.asksForObligations() {
		if facts.obligations, err = c.dueObligations(ctx, q, ch.WorkspaceSlug, ch.Number, landing...); err != nil {
			return Result{}, err
		}
	}
	return Evaluate(ctx, q, &rev.Document, facts, files, c.InstalledEvidence())
}

// governing reads, through q, the current revision of the policy that
// governs the changes into the workspace slug: its own, or revision 0 for
// a task fork, which has no policy of its own.
func (c *Component) governing(ctx context.Context, q Querier, slug string) (Revision, error) {
	w, found, err := c.deps.Workspaces.Workspace(ctx, q, slug)
	if err != nil {
		return Revision{}, err
	}
	if found && w.Kind == access.KindFork {
		return revisionZero, nil
	}
	return CurrentRevision(ctx, q, slug)
}
