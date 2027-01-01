package policy

import (
	"context"
	"database/sql"
	"slices"
	"uuid"

	"github.com/agent-fox-dev/parley/internal/change"
)

// VersionObserver is the change component's version observer that carries
// verdicts over (AddVersionObserver): a new version that is
// patch-equivalent to an earlier one receives that version's verdicts, so
// that an approval survives a pure rebase and nothing survives a change of
// content. It reads the component's dependencies when it is told, so it
// may be made before Bind.
func (c *Component) VersionObserver() change.VersionObserver { return carrier{c} }

// carrier carries the verdicts of a version to the versions
// patch-equivalent to it.
type carrier struct{ c *Component }

// VersionRecorded copies, in tx, every verdict of the version the new
// version v is patch-equivalent to onto v, the answers among them pointing
// at the copies of the questions, and then evaluates the change's
// landing again, since the change component stored it before telling its
// observers. The copies write no event: nobody gave them. Any error is
// returned unchanged, so that the version is not recorded without them.
func (o carrier) VersionRecorded(ctx context.Context, tx *sql.Tx, ch change.Change, v change.Version, _ change.Credential) error {
	versions, err := o.c.deps.Changes.ReadVersions(ctx, tx, ch.WorkspaceSlug, ch.Number)
	if err != nil {
		return err
	}
	// The version as stored, not v: the stack linker may have measured it
	// against a new base after v was built, and patch_equivalent_to with it.
	source := equivalentOf(versions, v.Number)
	if source == 0 {
		return nil
	}
	verdicts, err := readVerdicts(ctx, tx, ch.WorkspaceSlug, ch.Number, verdictFilter{Version: source})
	if err != nil || len(verdicts) == 0 {
		return err
	}
	copies := make([]storedVerdict, len(verdicts))
	for i, src := range verdicts {
		copies[i] = carriedTo(src, v.Number, src.origin())
		if err := insertVerdict(ctx, tx, copies[i]); err != nil {
			return err
		}
	}
	// A question may come after the approval that answers it.
	for _, copied := range copies {
		copied.Answers = carriedAnswers(copied.Answers, verdicts, copies)
		if err := insertAnswers(ctx, tx, copied); err != nil {
			return err
		}
	}
	_, _, err = o.c.ReevaluateIn(ctx, tx, ch.WorkspaceSlug, ch.Number)
	return err
}

// carryForward copies v, just recorded on an earlier version of its
// change, onto every version from the one after v's up to the change's
// current version current, in place of the verdict v's user had on each,
// when current reaches v's version through patch_equivalent_to: v still
// applies to each of them, and a land of any of them is judged with that
// version's own verdicts, so none may keep a copy v replaced. What v
// answers it answers on each version that still has the question's copy: an
// agent that asked anew there has not been answered.
func (c *Component) carryForward(ctx context.Context, tx *sql.Tx, v storedVerdict, current int64) error {
	if v.Version == current {
		return nil
	}
	versions, err := c.deps.Changes.ReadVersions(ctx, tx, v.Workspace, v.Number)
	if err != nil {
		return err
	}
	chain := equivalenceChain(versions, current)
	i := slices.Index(chain, v.Version)
	if i < 0 {
		return nil
	}
	var asked []storedVerdict
	if len(v.Answers) > 0 {
		if asked, err = readVerdicts(ctx, tx, v.Workspace, v.Number, verdictFilter{Version: v.Version}); err != nil {
			return err
		}
	}
	for _, n := range chain[:i] {
		copied := carriedTo(v, n, v.origin())
		if len(v.Answers) > 0 {
			there, err := readVerdicts(ctx, tx, v.Workspace, v.Number, verdictFilter{Version: n})
			if err != nil {
				return err
			}
			copied.Answers = carriedAnswers(v.Answers, asked, there)
		}
		if _, _, err := replaceVerdict(ctx, tx, copied); err != nil {
			return err
		}
	}
	return nil
}

// carriedAnswers is answers, ids of questions among the verdicts from of
// one version, as the ids of their copies among the verdicts to of another.
// One without a copy is left out.
func carriedAnswers(answers []string, from, to []storedVerdict) []string {
	var out []string
	for _, id := range answers {
		i := slices.IndexFunc(from, func(v storedVerdict) bool { return v.ID == id })
		if i < 0 {
			continue
		}
		q := from[i]
		if j := slices.IndexFunc(to, func(v storedVerdict) bool { return v.asksTheSameAs(q) }); j >= 0 {
			out = append(out, to[j].ID)
		}
	}
	return out
}

// asksTheSameAs reports whether v is the question q or a copy of it: its
// agent asked it at the same instant on the same version.
func (v storedVerdict) asksTheSameAs(q storedVerdict) bool {
	return v.Question != nil && v.UserID == q.UserID && v.origin() == q.origin() && v.CreatedAt.Equal(q.CreatedAt)
}

// origin is the version v was first given on: the one it was carried
// from, else its own.
func (v storedVerdict) origin() int64 {
	if v.CarriedFrom != nil {
		return *v.CarriedFrom
	}
	return v.Version
}

// carriedTo is a copy of v on version version of its change, carried from
// version from: a verdict of its own, with a new id, that keeps what v's
// user gave, with what credential and when. Its answers still name the
// questions of v's version (carriedAnswers).
func carriedTo(v storedVerdict, version, from int64) storedVerdict {
	v.ID, v.Version, v.CarriedFrom = uuid.NewV4().String(), version, &from
	return v
}

// equivalentOf is the earlier version that version of versions, a change's
// versions as ReadVersions reads them, is patch-equivalent to, 0 for none.
func equivalentOf(versions []change.Version, version int64) int64 {
	for _, v := range versions {
		if v.Number == version && v.PatchEquivalentTo != nil && *v.PatchEquivalentTo < version {
			return *v.PatchEquivalentTo
		}
	}
	return 0
}

// equivalenceChain is version of versions followed by the versions it
// reaches through patch_equivalent_to, nearest first: those whose
// evidence still applies to it. Each step names an earlier version, so
// the chain ends.
func equivalenceChain(versions []change.Version, version int64) []int64 {
	chain := []int64{version}
	for n := equivalentOf(versions, version); n != 0; n = equivalentOf(versions, n) {
		chain = append(chain, n)
	}
	return chain
}
