package policy

import (
	"context"
	"slices"

	"github.com/agent-fox-dev/parley/internal/change"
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

// Evidence is the answer of a session of its own (factsSession.Evidence).
func (f facts) Evidence(ctx context.Context, q Querier, in EvidenceQuery) (EvidenceAnswer, error) {
	return f.session().Evidence(ctx, q, in)
}

// session is a session for the requirements of one evaluation.
func (f facts) session() Evidence { return &factsSession{c: f.c} }

// sessionSource is an evidence source that answers the requirements of one
// evaluation from one session, which reads what they share once: Evaluate
// asks for a session when its source is one.
type sessionSource interface {
	session() Evidence
}

// factsSession answers the requirements of one evaluation, all asked
// about the same version of the same change through the same querier: it
// reads the verdicts on the version, the versions of the change and the
// counter the first time one requirement needs them, and keeps them for
// the next, so that the counter's lookups of users are kept too.
type factsSession struct {
	c        *Component
	verdicts []storedVerdict
	versions []change.Version
	k        *counter
	// verdictsRead and versionsRead say that verdicts and versions were
	// read, either of which may be empty.
	verdictsRead, versionsRead bool
}

// Evidence counts the verdicts on in.Version, read through q, the caller's
// transaction: the approve verdicts that count toward a requirement whose
// approvers are in.Approvers, and whether a reject verdict counts toward
// it; it gives the status of each check in.Checks names that has a
// result applying to in.Version, and of each agent in.Agents names that
// has a verdict there. The version is always the one asked,
// never the change's current one, since a land of an older version is
// judged with that version's evidence; a verdict on any other version
// contributes nothing.
func (s *factsSession) Evidence(ctx context.Context, q Querier, in EvidenceQuery) (EvidenceAnswer, error) {
	checks, err := s.checkStatuses(ctx, q, in)
	if err != nil {
		return EvidenceAnswer{}, err
	}
	a := EvidenceAnswer{Checks: checks}
	verdicts, err := s.readVerdicts(ctx, q, in)
	if err != nil || len(verdicts) == 0 {
		return a, err
	}
	k, err := s.counter(ctx, q, in)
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
	if a.Agents, a.Questions, err = agentStatuses(ctx, k, in, verdicts); err != nil {
		return EvidenceAnswer{}, err
	}
	return a, nil
}

// readVerdicts is the verdicts on in.Version, read through q once.
func (s *factsSession) readVerdicts(ctx context.Context, q Querier, in EvidenceQuery) ([]storedVerdict, error) {
	if !s.verdictsRead {
		v, err := readVerdicts(ctx, q, in.Workspace, in.Number, verdictFilter{Version: in.Version})
		if err != nil {
			return nil, err
		}
		s.verdicts, s.verdictsRead = v, true
	}
	return s.verdicts, nil
}

// readVersions is the versions of the change, read through q once.
func (s *factsSession) readVersions(ctx context.Context, q Querier, in EvidenceQuery) ([]change.Version, error) {
	if !s.versionsRead {
		v, err := s.c.deps.Changes.ReadVersions(ctx, q, in.Workspace, in.Number)
		if err != nil {
			return nil, err
		}
		s.versions, s.versionsRead = v, true
	}
	return s.versions, nil
}

// counter is the counter of the verdicts on in.Version, made once.
func (s *factsSession) counter(ctx context.Context, q Querier, in EvidenceQuery) (*counter, error) {
	if s.k == nil {
		versions, err := s.readVersions(ctx, q, in)
		if err != nil {
			return nil, err
		}
		if s.k, err = counterOf(ctx, q, in.Workspace, in.Version, versions, nil); err != nil {
			return nil, err
		}
	}
	return s.k, nil
}

// agentStatuses is the status of each agent in.Agents names that has a
// verdict among verdicts, those on in.Version: approved or rejected after
// it, and for a question approved once an approval that counts toward
// in.Approvers names it, else needs_person, with the question in the second
// answer. A name is left out, which the evaluator reads as pending, when it
// names no agent assigned to in.Workspace, when that agent has no verdict
// there, and, with in.FreshAgents, when its verdict is a copy carried from
// another version. The verdict is matched by the agent's user id, never by
// the username stored on it, so that an agent created later under the
// username of a deleted one does not take over its verdicts. The agents
// are looked up through k, the counter of in.Version.
func agentStatuses(ctx context.Context, k *counter, in EvidenceQuery, verdicts []storedVerdict) (map[string]string, map[string]OpenQuestion, error) {
	if len(in.Agents) == 0 {
		return nil, nil, nil
	}
	out, open := map[string]string{}, map[string]OpenQuestion{}
	for _, name := range in.Agents {
		id, err := k.assignedAgent(ctx, name)
		if err != nil {
			return nil, nil, err
		}
		if id == "" {
			continue
		}
		for _, v := range verdicts {
			switch {
			case v.UserID != id, in.FreshAgents && v.CarriedFrom != nil:
			case v.Verdict == verdictApprove:
				out[name] = agentApproved
			case v.Verdict == verdictReject:
				out[name] = agentRejected
			case v.Question != nil:
				yes, err := answered(ctx, k, in, verdicts, v.ID)
				if err != nil {
					return nil, nil, err
				}
				if yes {
					out[name] = agentApproved
				} else {
					out[name], open[name] = agentNeedsPerson, OpenQuestion{ApprovalID: v.ID, Question: *v.Question}
				}
			}
		}
	}
	return out, open, nil
}

// answered reports whether an approval among verdicts that counts toward a
// requirement whose approvers are in.Approvers answers the question.
func answered(ctx context.Context, k *counter, in EvidenceQuery, verdicts []storedVerdict, question string) (bool, error) {
	for _, v := range verdicts {
		if v.Verdict != verdictApprove || !slices.Contains(v.Answers, question) {
			continue
		}
		if ok, err := k.counts(ctx, v, in.Approvers); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// checkStatuses is the status of each check in.Checks names that has a
// result applying to in.Version, read through q; a name with none is
// left out, which the evaluator reads as pending. Only the named checks
// on the versions of in.Version's equivalence chain are read; with
// in.FreshChecks only a result reported on in.Version itself applies, so
// the chain is that version alone and the versions are not read.
func (s *factsSession) checkStatuses(ctx context.Context, q Querier, in EvidenceQuery) (map[string]string, error) {
	if len(in.Checks) == 0 {
		return nil, nil
	}
	chain := []int64{in.Version}
	if !in.FreshChecks {
		versions, err := s.readVersions(ctx, q, in)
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
