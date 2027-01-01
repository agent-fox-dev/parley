package policy

import (
	"slices"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/identity"
)

// What became of the verdict of an agent.
const (
	outcomeUpheld     = "upheld"
	outcomeOverruled  = "overruled"
	outcomeReverted   = "reverted"
	outcomeAnswered   = "answered"
	outcomeSuperseded = "superseded"
	outcomeOpen       = "open"
)

// outcomes are the outcomes, in the order they are documented.
var outcomes = []string{outcomeUpheld, outcomeOverruled, outcomeReverted, outcomeAnswered, outcomeSuperseded, outcomeOpen}

// The ways a verdict is overruled.
const (
	overruledByOverride  = "override"
	overruledByPolicy    = "policy"
	overruledByRejection = "rejection"
)

// overruling is who or what overruled a verdict, and why: the land with an
// override, the policy, which let the version land without asking for the
// agent and so has neither, or a person's rejection.
type overruling struct {
	Kind   string  `json:"kind"`
	By     *Writer `json:"by"`
	Reason *string `json:"reason"`
}

// aftermath is what the hub stores about a change that tells what became of
// the verdicts on it.
type aftermath struct {
	change   change.Change
	versions []change.Version
	// verdicts are all the verdicts on the change, people's and agents',
	// newest first.
	verdicts []storedVerdict
	// landed is how the change landed, nil while it did not, and reverted
	// whether a change that reverts it landed.
	landed   *LandedVersion
	reverted bool
}

// outcomeOf is what became of v, an agent's verdict on the version it was
// given on, and who overruled it. The verdict covers its version and every
// version patch-equivalent to it. The first of its cases that holds
// decides, so their order is part of the contract.
func (a aftermath) outcomeOf(v storedVerdict) (string, *overruling) {
	covered := equivalents(a.versions, v.Version)
	landed := a.landed != nil && slices.Contains(covered, a.landed.Version)
	rejected := a.rejection(covered)
	// Other content came after the verdict, or nothing more will.
	over := a.change.State == change.StateAbandoned ||
		slices.ContainsFunc(a.versions, func(n change.Version) bool { return n.Number > v.Version && !slices.Contains(covered, n.Number) })
	switch {
	case v.Verdict == verdictApprove && landed && a.reverted:
		return outcomeReverted, nil
	case v.Verdict == verdictApprove && rejected != nil:
		by := approvalOf(*rejected, nil).By
		return outcomeOverruled, &overruling{Kind: overruledByRejection, By: &by, Reason: &rejected.Comment}
	case v.Verdict == verdictApprove && landed,
		v.Verdict == verdictReject && !landed && over:
		return outcomeUpheld, nil
	case v.Verdict == verdictNeedsPerson && a.answered(v, covered):
		return outcomeAnswered, nil
	case v.Verdict == verdictNeedsPerson && rejected != nil:
		return outcomeUpheld, nil
	case landed:
		if a.landed.Override == nil {
			return outcomeOverruled, &overruling{Kind: overruledByPolicy}
		}
		return outcomeOverruled, &overruling{Kind: overruledByOverride, By: &a.landed.By, Reason: a.landed.Override}
	case over:
		return outcomeSuperseded, nil
	}
	return outcomeOpen, nil
}

// rejection is the newest verdict of a person on the covered versions that
// rejects them, nil for none. Only the last word of each person stands: one
// who rejected a version and approves the same content after a rebase has
// taken the rejection back. The instants are compared, since the verdicts
// are in the order of the lists, where those of one second go by id.
func (a aftermath) rejection(covered []int64) *storedVerdict {
	last := map[string]storedVerdict{}
	for _, p := range a.verdicts {
		if p.Kind != identity.KindPerson || !slices.Contains(covered, p.Version) {
			continue
		}
		if l, spoke := last[p.UserID]; !spoke || p.CreatedAt.After(l.CreatedAt) {
			last[p.UserID] = p
		}
	}
	var newest *storedVerdict
	for _, p := range last {
		if p.Verdict == verdictReject && (newest == nil || p.CreatedAt.After(newest.CreatedAt)) {
			newest = &p
		}
	}
	return newest
}

// answered reports whether a person's approval answers the question v asks,
// on its own version or on one of the covered versions its copies are on.
func (a aftermath) answered(v storedVerdict, covered []int64) bool {
	var copies []string
	for _, q := range a.verdicts {
		if q.asksTheSameAs(v) {
			copies = append(copies, q.ID)
		}
	}
	return slices.ContainsFunc(a.verdicts, func(p storedVerdict) bool {
		return p.Kind == identity.KindPerson && p.Verdict == verdictApprove && slices.Contains(covered, p.Version) &&
			slices.ContainsFunc(p.Answers, func(id string) bool { return slices.Contains(copies, id) })
	})
}

// equivalents are the version of versions and every version that is
// patch-equivalent to it, earlier and later: each version names one earlier
// version it is equivalent to, and versions that reach the same one have
// the same content.
func equivalents(versions []change.Version, version int64) []int64 {
	first := func(n int64) int64 {
		chain := equivalenceChain(versions, n)
		return chain[len(chain)-1]
	}
	out := []int64{version}
	for _, v := range versions {
		if v.Number != version && first(v.Number) == first(version) {
			out = append(out, v.Number)
		}
	}
	return out
}
