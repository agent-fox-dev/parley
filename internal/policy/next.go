package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/parley/internal/change"
)

// standing is what the next move of a draft or open change is derived from:
// the change as it is stored, the requirements of its landing, what holds it
// back while its target branch is broken, what is below it in its stack, and
// its due obligations, which say who reported one.
type standing struct {
	change change.Change
	reqs   []Requirement
	paused []Pause
	below  change.Below
	due    []DueObligation
}

// reasonKind is a kind of reason a change waits for: its name, the party it
// is addressed to, and the reasons of the kind a change has, in the
// landing's order, whose Kind and Who nextMove fills in.
type reasonKind struct {
	kind, who string
	of        func(standing) []change.Reason
}

// causeBelowAbandoned is the cause of a cannot_land that the change's stack
// gives and not its landing.
const causeBelowAbandoned = "below_abandoned"

// The kinds of a reason the inbox addresses by more than their party.
const (
	reasonVerdict  = "verdict"
	reasonApproval = "approval"
	reasonQuestion = "question"
	reasonBlocked  = "blocked"
	reasonLand     = "land"
	reasonConfirm  = "obligation_confirm"
	// reasonBrokeBranch is the one reason of a landed change, which has no
	// next move: the inbox alone gives it.
	reasonBrokeBranch = "broke_branch"
)

// reasonKinds are the kinds of reason, in the order next lists them: by the
// party, in the order of change.Parties, then as they stand here. A feature
// that knows another reason adds its row.
var reasonKinds = []reasonKind{
	{"draft", change.WhoAuthor, when(func(s standing) bool { return s.change.State == change.StateDraft })},
	{"cannot_land", change.WhoAuthor, func(s standing) []change.Reason {
		// A draft is blocked for being one, which is a reason of its own.
		if cause := s.change.Landing.Reason; cause != nil && *cause != reasonDraft {
			return []change.Reason{{Cause: *cause}}
		}
		// Nothing lands on an abandoned change until its author restores it
		// or moves this one off it, which no other reason would tell.
		if s.below.Abandoned != nil {
			return []change.Reason{{Cause: causeBelowAbandoned, Number: *s.below.Abandoned}}
		}
		return nil
	}},
	{"conflict", change.WhoAuthor, when(func(s standing) bool { return s.change.Mergeable == change.MergeableConflict })},
	{"restack", change.WhoAuthor, func(s standing) []change.Reason {
		if s.change.NeedsRestack && s.change.RestackReason != nil {
			return []change.Reason{{Cause: *s.change.RestackReason}}
		}
		return nil
	}},
	{"check_failed", change.WhoAuthor, checksThatAre(CheckFailed)},
	{"agent_rejected", change.WhoAuthor, agentsThatAre(agentRejected)},
	{"rejected", change.WhoAuthor, func(s standing) []change.Reason {
		var rules []string
		for _, r := range s.reqs {
			if rejected(r) {
				rules = append(rules, r.Rule)
			}
		}
		if rules == nil {
			return nil
		}
		return []change.Reason{{Rules: rules}}
	}},
	{"obligation", change.WhoAuthor, func(s standing) []change.Reason {
		return s.obligationsThatAre(ObligationOpen, func(r *change.Reason, o OutstandingObligation) bool {
			r.From = o.From
			return true
		})
	}},
	{"check_pending", change.WhoRunner, checksThatAre(CheckPending)},
	{reasonVerdict, change.WhoReviewer, agentsThatAre(agentPending)},
	// Who reported an answered obligation says whether the answer is enough.
	{reasonConfirm, change.WhoReviewer, answersTo(true)},
	{reasonApproval, change.WhoPerson, func(s standing) []change.Reason {
		var out []change.Reason
		for _, r := range s.reqs {
			if missing := r.Approvals.Required - r.Approvals.Counted; missing > 0 {
				out = append(out, change.Reason{Rule: r.Rule, Missing: missing, Approvers: r.Approvals.Approvers})
			}
		}
		return out
	}},
	{reasonQuestion, change.WhoPerson, func(s standing) []change.Reason {
		// Every rule that waits for the question has approvers of its own;
		// the reason names them all, since each can answer for theirs.
		var out []change.Reason
		for _, r := range s.reqs {
			for _, a := range r.Agents {
				if a.Status != agentNeedsPerson {
					continue
				}
				i := slices.IndexFunc(out, func(o change.Reason) bool { return o.ApprovalID == a.ApprovalID })
				if i < 0 {
					i, out = len(out), append(out, change.Reason{Agent: a.Username, ApprovalID: a.ApprovalID, Question: a.Question})
				}
				out[i].Rules = append(out[i].Rules, r.Rule)
				out[i].Approvers = distinct(slices.Concat(out[i].Approvers, r.Approvals.Approvers))
			}
		}
		return out
	}},
	{reasonConfirm, change.WhoPerson, answersTo(false)},
	{reasonBlocked, change.WhoPerson, func(s standing) []change.Reason {
		var out []change.Reason
		for _, r := range s.reqs {
			if r.Block {
				out = append(out, change.Reason{Rule: r.Rule})
			}
		}
		return out
	}},
	{"mergeability", change.WhoHub, when(func(s standing) bool { return s.change.Mergeable == change.MergeableUnknown })},
	{"restacking", change.WhoHub, when(func(s standing) bool { return s.change.NeedsRestack && s.change.RestackReason == nil })},
	{"below", change.WhoHub, func(s standing) []change.Reason {
		if s.below.Held == nil {
			return nil
		}
		return []change.Reason{{Number: *s.below.Held}}
	}},
	// Nobody acts on a held change: it lets go once the branch is repaired.
	{"paused", change.WhoHub, func(s standing) []change.Reason {
		var out []change.Reason
		for _, p := range s.paused {
			out = append(out, change.Reason{Rule: p.Rule, Branch: p.Branch, Checks: p.Checks})
		}
		return out
	}},
	{"auto_land", change.WhoHub, when(func(s standing) bool { return s.lands() && s.change.AutoLand })},
	{reasonLand, change.WhoReady, when(func(s standing) bool { return s.lands() && !s.change.AutoLand })},
}

// lands reports whether nothing keeps the change from landing, the changes
// below it included.
func (s standing) lands() bool { return s.change.Landable() && s.below == (change.Below{}) }

// NextMove is the next move of the change ch, for the change component
// (change.NextMover). It is derived from what ch holds and, when an answer
// has to be confirmed, from who reported the obligation, which it reads
// through q.
func (c *Component) NextMove(ctx context.Context, q change.Querier, ch change.Change, below change.Below) (*change.NextMove, error) {
	reqs, err := requirementsOf(ch.Landing)
	if err != nil {
		return nil, err
	}
	var due []DueObligation
	if slices.ContainsFunc(reqs, func(r Requirement) bool {
		return slices.ContainsFunc(r.Obligations.Outstanding, func(o OutstandingObligation) bool { return o.State == ObligationAnswered })
	}) {
		if due, err = c.dueObligations(ctx, q, ch.WorkspaceSlug, ch.Number); err != nil {
			return nil, err
		}
	}
	return nextMove(ch, reqs, below, due)
}

// nextMove derives who has to act next on the draft or open change ch and
// why, from its stored members, its landing's requirements reqs, what is
// below it and its due obligations. A
// draft lists only what is its author's: nobody else is asked about a draft.
func nextMove(ch change.Change, reqs []Requirement, below change.Below, due []DueObligation) (*change.NextMove, error) {
	s := standing{change: ch, reqs: reqs, below: below, due: due}
	for _, raw := range ch.Landing.Paused {
		// A Pause shows its time in a form that is written only, and no
		// reason names it.
		var p struct {
			Rule   string   `json:"rule"`
			Branch string   `json:"branch"`
			Checks []string `json:"checks"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("decode what pauses %s: %w", ch.Ref, err)
		}
		s.paused = append(s.paused, Pause{Rule: p.Rule, Branch: p.Branch, Checks: p.Checks})
	}
	next := &change.NextMove{Reasons: []change.Reason{}}
	for _, k := range reasonKinds {
		if ch.State == change.StateDraft && k.who != change.WhoAuthor {
			continue
		}
		for _, r := range k.of(s) {
			r.Kind, r.Who = k.kind, k.who
			next.Reasons = append(next.Reasons, r)
		}
	}
	if len(next.Reasons) > 0 {
		next.Who = next.Reasons[0].Who
	}
	return next, nil
}

// when is the one reason, without members, of a change that holds.
func when(holds func(standing) bool) func(standing) []change.Reason {
	return func(s standing) []change.Reason {
		if !holds(s) {
			return nil
		}
		return []change.Reason{{}}
	}
}

// checksThatAre are the checks with the status, each once with every rule
// that names it.
func checksThatAre(status string) func(standing) []change.Reason {
	return func(s standing) []change.Reason {
		var out []change.Reason
		for _, r := range s.reqs {
			for _, c := range r.Checks {
				if c.Status == status {
					out = addRule(out, change.Reason{Name: c.Name}, r.Rule)
				}
			}
		}
		return out
	}
}

// agentsThatAre are the agents with the status, each once with every rule
// that names it.
func agentsThatAre(status string) func(standing) []change.Reason {
	return func(s standing) []change.Reason {
		var out []change.Reason
		for _, r := range s.reqs {
			for _, a := range r.Agents {
				if a.Status == status {
					out = addRule(out, change.Reason{Agent: a.Username}, r.Rule)
				}
			}
		}
		return out
	}
}

// obligationsThatAre are the outstanding obligations in state that fill
// accepts, each once with every rule that waits for it.
func (s standing) obligationsThatAre(state string, fill func(*change.Reason, OutstandingObligation) bool) []change.Reason {
	var out []change.Reason
	for _, r := range s.reqs {
		for _, o := range r.Obligations.Outstanding {
			about := change.Reason{Key: o.Key}
			if o.State == state && fill(&about, o) {
				out = addRule(out, about, r.Rule)
			}
		}
	}
	return out
}

// answersTo are the answered obligations that have to be confirmed and that
// an agent reported, or a person.
func answersTo(agent bool) func(standing) []change.Reason {
	return func(s standing) []change.Reason {
		return s.obligationsThatAre(ObligationAnswered, func(r *change.Reason, o OutstandingObligation) bool {
			i := slices.IndexFunc(s.due, func(d DueObligation) bool { return d.Key == o.Key })
			if i >= 0 {
				r.Reporter = s.due[i].Reporter
			}
			return agent == (i >= 0 && s.due[i].ByAgent)
		})
	}
}

// addRule adds rule to the reason of reasons about the check, the agent or
// the obligation that about names, which it adds after the others when it is not there.
func addRule(reasons []change.Reason, about change.Reason, rule string) []change.Reason {
	i := slices.IndexFunc(reasons, func(r change.Reason) bool {
		return r.Name == about.Name && r.Agent == about.Agent && r.Key == about.Key
	})
	if i < 0 {
		i, reasons = len(reasons), append(reasons, about)
	}
	reasons[i].Rules = append(reasons[i].Rules, rule)
	return reasons
}

// rejected reports whether a person's counted rejection holds r back. A
// requirement stored before it showed rejections does not say so; one that
// is not satisfied although nothing it shows is missing has no other cause.
func rejected(r Requirement) bool {
	if r.Approvals.Rejected {
		return true
	}
	return !r.Satisfied && !r.Block && len(r.Obligations.Outstanding) == 0 && r.Approvals.Counted >= r.Approvals.Required &&
		!slices.ContainsFunc(r.Checks, func(c Check) bool { return c.Status != CheckPassed }) &&
		!slices.ContainsFunc(r.Agents, func(a AgentStatus) bool { return a.Status != agentApproved })
}
