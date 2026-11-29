package policy

import (
	"context"

	"github.com/agent-fox-dev/parley/internal/access"
)

// Facts is the evidence source of the verdicts and check results the
// component records, which the hub registers in place of NoEvidence
// (RegisterEvidence). It reads the component's dependencies when it is
// asked, so it may be made before Bind.
func (c *Component) Facts() Evidence { return facts{c} }

// facts answers the evaluator from the verdicts stored on the version it
// asks about, carried copies included, and from the check results that
// apply to that version.
type facts struct{ c *Component }

// Evidence counts the verdicts on in.Version, read through q, the caller's
// transaction: the approve verdicts that count toward a requirement whose
// approvers are in.Approvers, and whether a reject verdict counts toward
// it; it gives the status of each check in.Checks names that has a
// result applying to in.Version, and of each agent in.Agents names that
// has a verdict there. The version is always the one asked,
// never the change's current one, since a land of an older version is
// judged with that version's evidence; a verdict on any other version
// contributes nothing.
func (f facts) Evidence(ctx context.Context, q Querier, in EvidenceQuery) (EvidenceAnswer, error) {
	checks, err := f.checkStatuses(ctx, q, in)
	if err != nil {
		return EvidenceAnswer{}, err
	}
	a := EvidenceAnswer{Checks: checks}
	verdicts, err := readVerdicts(ctx, q, in.Workspace, in.Number, verdictFilter{Version: in.Version})
	if err != nil || len(verdicts) == 0 {
		return a, err
	}
	k, err := f.c.newCounter(ctx, q, in.Workspace, in.Number, in.Version, nil)
	if err != nil {
		return EvidenceAnswer{}, err
	}
	for _, v := range verdicts {
		ok, err := k.counts(ctx, v, in.Approvers)
		switch {
		case err != nil:
			return EvidenceAnswer{}, err
		case !ok:
		case v.Verdict == verdictApprove:
			a.Counted++
		case v.Verdict == verdictReject:
			a.RejectionOutstanding = true
		}
	}
	if a.Agents, err = agentStatuses(ctx, q, in, verdicts); err != nil {
		return EvidenceAnswer{}, err
	}
	return a, nil
}

// agentStatuses is the status of each agent in.Agents names that has a
// verdict among verdicts, those on in.Version: approved or rejected after
// it. A name is left out, which the evaluator reads as pending, when it
// names no agent assigned to in.Workspace, when that agent has no verdict
// there, and, with in.FreshAgents, when its verdict is a copy carried from
// another version. The verdict is matched by the agent's user id, never by
// the username stored on it, so that an agent created later under the
// username of a deleted one does not take over its verdicts.
func agentStatuses(ctx context.Context, q Querier, in EvidenceQuery, verdicts []storedVerdict) (map[string]string, error) {
	if len(in.Agents) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, name := range in.Agents {
		id, found, err := access.AssignedAgent(ctx, q, in.Workspace, name)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		for _, v := range verdicts {
			switch {
			case v.UserID != id, in.FreshAgents && v.CarriedFrom != nil:
			case v.Verdict == verdictApprove:
				out[name] = agentApproved
			case v.Verdict == verdictReject:
				out[name] = agentRejected
			}
		}
	}
	return out, nil
}

// checkStatuses is the status of each check in.Checks names that has a
// result applying to in.Version, read through q; a name with none is
// left out, which the evaluator reads as pending. Only the named checks
// on the versions of in.Version's equivalence chain are read; with
// in.FreshChecks only a result reported on in.Version itself applies, so
// the chain is that version alone and the versions are not read.
func (f facts) checkStatuses(ctx context.Context, q Querier, in EvidenceQuery) (map[string]string, error) {
	if len(in.Checks) == 0 {
		return nil, nil
	}
	chain := []int64{in.Version}
	if !in.FreshChecks {
		versions, err := f.c.deps.Changes.ReadVersions(ctx, q, in.Workspace, in.Number)
		if err != nil {
			return nil, err
		}
		chain = equivalenceChain(versions, in.Version)
	}
	results, err := readCheckStatuses(ctx, q, in.Workspace, in.Number, chain, in.Checks)
	if err != nil || len(results) == 0 {
		return nil, err
	}
	x := indexChecks(chain, results)
	out := map[string]string{}
	for _, name := range in.Checks {
		if r, ok := x.applying(name); ok {
			out[name] = r.Status
		}
	}
	return out, nil
}
