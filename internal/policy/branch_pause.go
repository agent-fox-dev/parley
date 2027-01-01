package policy

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
)

// ErrBranchOvertaken says that a commit was reported on a branch since git
// was asked for its order, so that the branch has to be measured again.
var ErrBranchOvertaken = errors.New("another commit was reported in between")

// BrokenCheck is a check that fails on a branch: the last commit it passed
// on, nil for none known, the first one it failed on after that, and the
// numbers of the landed changes that can have broken it.
type BrokenCheck struct {
	Check     string  `json:"check"`
	LastGreen *string `json:"last_green"`
	FirstRed  string  `json:"first_red"`
	Suspects  []int64 `json:"suspects"`
}

// RedBranch is a branch that is red under a rule for after landing, since
// when, and the checks that fail on it in the rule's order.
type RedBranch struct {
	Branch, Rule string
	Since        time.Time
	Checks       []BrokenCheck
}

// Failed are the names of the checks that fail.
func (r RedBranch) Failed() []string {
	out := make([]string, 0, len(r.Checks))
	for _, c := range r.Checks {
		out = append(out, c.Check)
	}
	return out
}

// changes are the landed changes that can have broken any check of r, each
// once.
func (r RedBranch) changes() []int64 {
	var out []int64
	for _, c := range r.Checks {
		out = append(out, c.Suspects...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// suspecting are the checks of r that can have been broken by the change
// number.
func (r RedBranch) suspecting(number int64) []BrokenCheck {
	return slices.DeleteFunc(slices.Clone(r.Checks), func(c BrokenCheck) bool { return !slices.Contains(c.Suspects, number) })
}

// BranchStates is where the policy reads which branches the checks after
// landing found broken. It is another feature's, which registers itself
// while the hub is composed
// (docs/adr/08-register-the-push-collaborators-on-the-ref-writer.md).
type BranchStates interface {
	// RedBranches are the branches of the workspace slug that were last
	// found red, branch alone unless it is "", read through q: nothing is
	// asked of git.
	RedBranches(ctx context.Context, q Querier, slug, branch string) ([]RedBranch, error)
	// Measure asks git about branch, or about every branch for "", before
	// a transaction that depends on what state rules give it now.
	Measure(ctx context.Context, slug, branch string, rules []AfterLandingRule) (BranchMeasure, error)
}

// BranchMeasure is what Measure found out. Store stores in tx the states
// that the results tx sees give, which RedBranches then reads, and says
// whether a branch is red, or no longer, or is broken by something else than
// was found last; it fails with ErrBranchOvertaken when git has to be asked
// again.
type BranchMeasure interface {
	Store(ctx context.Context, tx *sql.Tx) (changed bool, err error)
}

// noBranchStates are the states of a hub where nothing judges a branch:
// none is red.
type noBranchStates struct{}

func (noBranchStates) RedBranches(context.Context, Querier, string, string) ([]RedBranch, error) {
	return nil, nil
}

func (noBranchStates) Measure(context.Context, string, string, []AfterLandingRule) (BranchMeasure, error) {
	return noBranchStates{}, nil
}

func (noBranchStates) Store(context.Context, *sql.Tx) (bool, error) { return false, nil }

// RegisterBranchStates makes s what the component reads the states of the
// branches from. It is called while the hub is composed.
func (c *Component) RegisterBranchStates(s BranchStates) { c.states = s }

func (c *Component) branchStates() BranchStates {
	if c.states == nil {
		return noBranchStates{}
	}
	return c.states
}

// Pause is a rule for after landing that holds a change back, with the
// branch it found broken, the checks that fail there and since when.
type Pause struct {
	Rule   string       `json:"rule"`
	Branch string       `json:"branch"`
	Checks []string     `json:"checks"`
	Since  timefmt.Time `json:"since"`
}

// redRule is a rule for after landing with the branch that is red under it.
type redRule struct {
	AfterLandingRule
	red RedBranch
}

// redRules are the rules of doc under which a branch of the workspace slug
// was last found red, branch alone unless it is "", by branch and then the
// rule's place in the document. What was found under a rule that the
// document no longer has, or that is not about the branch, is left out.
func (c *Component) redRules(ctx context.Context, q Querier, doc *Document, slug, branch string) ([]redRule, error) {
	if len(doc.AfterLanding) == 0 {
		return nil, nil
	}
	reds, err := c.branchStates().RedBranches(ctx, q, slug, branch)
	if err != nil || len(reds) == 0 {
		return nil, err
	}
	ws, _, err := c.deps.Workspaces.Workspace(ctx, q, slug)
	if err != nil {
		return nil, err
	}
	var out []redRule
	for _, red := range reds {
		i := doc.placeAfterLanding(red.Rule)
		if i >= 0 && doc.AfterLanding[i].Matches(red.Branch, ws.DefaultBranch) {
			out = append(out, redRule{doc.AfterLanding[i], red})
		}
	}
	slices.SortStableFunc(out, func(a, b redRule) int {
		if a.red.Branch != b.red.Branch {
			return 0
		}
		return doc.placeAfterLanding(a.Name) - doc.placeAfterLanding(b.Name)
	})
	return out, nil
}

// placeAfterLanding is the place of the rule for after landing name.
func (d *Document) placeAfterLanding(name string) int {
	return slices.IndexFunc(d.AfterLanding, func(r AfterLandingRule) bool { return r.Name == name })
}

// pauses are the rules of reds that hold the change ch back: those that
// pause and select one of its files. One does not that suspects the change
// ch reverts, since that revert is what repairs the branch.
func pauses(reds []redRule, ch ChangeFacts, files []string) []Pause {
	out := []Pause{}
	for _, r := range reds {
		if !r.Pause || ch.Reverts != nil && len(r.red.suspecting(*ch.Reverts)) > 0 || !r.selects(files) {
			continue
		}
		out = append(out, Pause{Rule: r.Name, Branch: r.red.Branch, Checks: r.red.Failed(), Since: timefmt.Time(r.red.Since)})
	}
	return out
}

// selects reports whether the rule holds back a change of files.
func (r AfterLandingRule) selects(files []string) bool {
	gs := newGlobSet()
	paths, exclude := gs.compileAll(r.Paths), gs.compileAll(r.Exclude)
	s := gs.subject()
	return slices.ContainsFunc(files, func(f string) bool {
		s.reset(f)
		return s.matchAny(paths) && !s.matchAny(exclude)
	})
}

// judgingBranch runs fn in a store transaction that has the state the
// target branch of the change number has now under the rules that hold
// changes back, and not the one last found: a branch that was moved has
// another, and only git tells. Git is asked before the transaction, and
// again when a report, a new policy or a new target came in between. When
// the state is another, every change into the branch is evaluated again in
// that transaction: the next report finds the state stored here, so nobody
// else would.
func (c *Component) judgingBranch(ctx context.Context, workspace string, number int64, fn func(tx *sql.Tx, ch change.Change, rev Revision) error) error {
	read := func(q Querier) (change.Change, Revision, []AfterLandingRule, error) {
		ch, err := c.openChange(ctx, q, workspace, number)
		if err != nil {
			return change.Change{}, Revision{}, nil, err
		}
		rev, err := c.governing(ctx, q, ch.WorkspaceSlug)
		if err != nil {
			return change.Change{}, Revision{}, nil, err
		}
		holding := slices.DeleteFunc(slices.Clone(rev.Document.AfterLanding), func(r AfterLandingRule) bool { return !r.Pause })
		return ch, rev, holding, nil
	}
	for {
		before, asked, rules, err := read(c.deps.Store.Main())
		if err != nil {
			return err
		}
		var m BranchMeasure = noBranchStates{}
		if len(rules) > 0 {
			if m, err = c.branchStates().Measure(ctx, before.WorkspaceSlug, before.TargetBranch, rules); err != nil {
				return err
			}
		}
		err = c.deps.Store.Tx(ctx, func(tx *sql.Tx) error {
			ch, rev, _, err := read(tx)
			if err != nil {
				return err
			}
			if rev.Number != asked.Number || ch.TargetBranch != before.TargetBranch {
				return ErrBranchOvertaken
			}
			changed, err := m.Store(ctx, tx)
			if err != nil {
				return err
			}
			if changed {
				if err := c.ReevaluateBranch(ctx, tx, ch.WorkspaceSlug, ch.TargetBranch); err != nil {
					return err
				}
				if ch, _, _, err = read(tx); err != nil {
					return err
				}
			}
			return fn(tx, ch, rev)
		})
		if !errors.Is(err, ErrBranchOvertaken) {
			return err
		}
	}
}
