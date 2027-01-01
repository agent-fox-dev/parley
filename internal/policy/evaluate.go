package policy

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// Select returns the name of the rule of doc that governs file on a change
// into the target branch: the first rule in document order whose targets
// match target, whose paths match file and whose exclude does not, or
// "default" when no rule qualifies.
func Select(doc *Document, target, file string) string {
	return newSelector(doc, target).selectRule(file)
}

// selector selects the rule of each file of one evaluation: the rules whose
// targets match its target branch, decided once, with their globs compiled
// once.
type selector struct {
	rules []compiledRule
	path  *subject
}

// compiledRule is a rule whose targets match, with its globs compiled.
type compiledRule struct {
	name           string
	paths, exclude []pathGlob
}

func newSelector(doc *Document, target string) *selector {
	gs := newGlobSet()
	rules := make([]compiledRule, 0, len(doc.Rules))
	for _, r := range doc.Rules {
		if targetMatches(r.Targets, target) {
			rules = append(rules, compiledRule{name: r.Name, paths: gs.compileAll(r.Paths), exclude: gs.compileAll(r.Exclude)})
		}
	}
	return &selector{rules: rules, path: gs.subject()}
}

// selectRule is Select for file.
func (sel *selector) selectRule(file string) string {
	sel.path.reset(file)
	for _, r := range sel.rules {
		if sel.path.matchAny(r.paths) && !sel.path.matchAny(r.exclude) {
			return r.name
		}
	}
	return defaultRule
}

// targetMatches reports whether a rule with the targets globs applies to a
// change into branch: absent targets apply to every branch. A targets entry
// is a branch glob, matched by the one branch-glob matcher of the hub so that
// it means what the same glob means in protected_branches.
func targetMatches(globs []string, branch string) bool {
	return globs == nil || workspace.MatchAnyBranchGlob(globs, branch)
}

// Result is the landing of a change: its status, the structural reason it
// is blocked for (null otherwise), one requirement per selected rule, and
// the rules for after landing that hold it back while its target branch is
// broken.
type Result struct {
	Status       string        `json:"status"`
	Reason       *string       `json:"reason"`
	Requirements []Requirement `json:"requirements"`
	Paused       []Pause       `json:"paused"`
}

// Requirement is what one selected rule, or the default, demands of a
// change, and whether the change meets it. Agents has one entry per agent
// the rule names, in the rule's order.
type Requirement struct {
	Rule      string        `json:"rule"`
	Paths     []string      `json:"paths"`
	Approvals Approvals     `json:"approvals"`
	Checks    []Check       `json:"checks"`
	Block     bool          `json:"block"`
	Satisfied bool          `json:"satisfied"`
	Agents    []AgentStatus `json:"agents"`
	// Obligations is what the rule asks of the due obligations of the
	// change, and those that do not have it yet.
	Obligations RequiredObligations `json:"obligations"`
}

// RequiredObligations is the level a rule asks for, one of ObligationsNone,
// ObligationsAnswered and ObligationsConfirmed, with the due obligations
// that hold the change back, by key.
type RequiredObligations struct {
	Level       string                  `json:"level"`
	Outstanding []OutstandingObligation `json:"outstanding"`
}

// OutstandingObligation is a due obligation that is not yet in the state a
// rule asks for, with the change it comes from, nil for none.
type OutstandingObligation struct {
	Key   string `json:"key"`
	State string `json:"state"`
	From  *int64 `json:"from"`
}

// MarshalJSON writes the requirement with agents and obligations never
// null, also for one decoded from a landing stored before a requirement had
// them.
func (r Requirement) MarshalJSON() ([]byte, error) {
	type plain Requirement
	if r.Agents == nil {
		r.Agents = []AgentStatus{}
	}
	r.Obligations.Level = cmp.Or(r.Obligations.Level, ObligationsNone)
	if r.Obligations.Outstanding == nil {
		r.Obligations.Outstanding = []OutstandingObligation{}
	}
	return json.Marshal(plain(r))
}

// AgentStatus is an agent a requirement names, by the username the rule
// gives, with the status of its verdict on the version evaluated:
// "approved", "rejected", "needs_person" while the question it asked is
// open, with the id of that verdict and the question, or "pending" while
// it has none that counts. An agent whose question is answered approved.
type AgentStatus struct {
	Username   string `json:"username"`
	Status     string `json:"status"`
	ApprovalID string `json:"approval_id,omitempty"`
	Question   string `json:"question,omitempty"`
}

// Approvals is how many approvals a requirement needs, from whom, how many
// count, and whether a person's counted rejection is outstanding.
type Approvals struct {
	Required  int      `json:"required"`
	Counted   int      `json:"counted"`
	Approvers []string `json:"approvers"`
	Rejected  bool     `json:"rejected"`
}

// Check is a named check of a requirement with its status.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Evaluate computes the landing of a change from doc: the files of its
// current version, read through files, are grouped by the rule each
// selects; each group becomes a requirement whose approvals, checks and
// agents are counted from ev, asked once per requirement through q; a
// source that keeps a session per evaluation (the component's Facts) is
// asked through one, so that what the requirements share is read once. A
// draft, or a change with a structural cause, is blocked whatever its
// requirements say, and they are still listed. A failure to read the files
// or the evidence, or the end of ctx, fails the evaluation as a whole, with
// the zero Result. The document's rules for after landing make no
// requirement: those of ch that pause and under which the target branch is
// broken keep a change that meets every requirement pending.
func Evaluate(ctx context.Context, q Querier, doc *Document, ch ChangeFacts, files ChangeFiles, ev Evidence) (Result, error) {
	if s, ok := ev.(sessionSource); ok {
		ev = s.session()
	}
	paths, err := files.Files(ctx, q, ch.Workspace, ch.Number)
	if err != nil {
		return Result{}, fmt.Errorf("read the files of change %d: %w", ch.Number, err)
	}
	groups, err := group(ctx, doc, ch.TargetBranch, paths)
	if err != nil {
		return Result{}, err
	}
	reqs := make([]Requirement, 0)
	for _, g := range groups {
		a, err := ev.Evidence(ctx, q, EvidenceQuery{
			Workspace: ch.Workspace, Number: ch.Number, Version: ch.Version,
			Approvers: g.require.Approvers, Checks: distinct(g.require.Checks), FreshChecks: g.require.FreshChecks,
			Agents: g.require.Agents, FreshAgents: g.require.FreshAgents,
		})
		if err != nil {
			return Result{}, fmt.Errorf("evidence for rule %q of change %d: %w", g.rule, ch.Number, err)
		}
		reqs = append(reqs, requirement(g, a, ch.obligations))
	}
	cause := ch.Cause
	if ch.State == change.StateDraft {
		cause = new(reasonDraft)
	}
	return result(reqs, cause, pauses(ch.red, ch, paths)), nil
}

// Preview computes what the files would need on a change into target under
// doc, before or apart from any change: no evidence is asked, so nothing is
// counted, every check and every agent is pending, and no structural cause
// applies. The
// end of ctx stops it with the zero Result and ctx's error, so that a
// request its caller abandoned stops costing the hub.
func Preview(ctx context.Context, doc *Document, target string, files []string) (Result, error) {
	groups, err := group(ctx, doc, target, files)
	if err != nil {
		return Result{}, err
	}
	reqs := make([]Requirement, 0)
	for _, g := range groups {
		reqs = append(reqs, requirement(g, EvidenceAnswer{}, nil))
	}
	return result(reqs, nil, []Pause{}), nil
}

// Landing is r as the change record stores it.
func (r Result) Landing() (change.Landing, error) {
	reqs := make([]json.RawMessage, 0, len(r.Requirements))
	for _, q := range r.Requirements {
		b, err := json.Marshal(q)
		if err != nil {
			return change.Landing{}, err
		}
		reqs = append(reqs, b)
	}
	paused := make([]json.RawMessage, 0, len(r.Paused))
	for _, p := range r.Paused {
		b, err := json.Marshal(p)
		if err != nil {
			return change.Landing{}, err
		}
		paused = append(paused, b)
	}
	return change.Landing{Status: r.Status, Reason: r.Reason, Requirements: reqs, Paused: paused}, nil
}

// MarshalJSON writes the result with requirements and paused never null.
func (r Result) MarshalJSON() ([]byte, error) {
	type plain Result
	if r.Requirements == nil {
		r.Requirements = []Requirement{}
	}
	if r.Paused == nil {
		r.Paused = []Pause{}
	}
	return json.Marshal(plain(r))
}

// maxRequirementPaths is how many of its files a requirement lists.
const maxRequirementPaths = 50

// selection is the files that selected one rule, or the default.
type selection struct {
	rule    string
	require Require
	files   []string
}

// group selects a rule for each file and returns one selection per rule
// selected, in document order with the default last, each with its files in
// ascending byte order, a repeated file once, cut to the first
// maxRequirementPaths. It looks at ctx before each file, and returns its
// error once it has ended.
func group(ctx context.Context, doc *Document, target string, files []string) ([]selection, error) {
	sel := newSelector(doc, target)
	byRule := map[string][]string{}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r := sel.selectRule(f)
		byRule[r] = append(byRule[r], f)
	}
	var out []selection
	add := func(rule string, req Require) {
		fs, ok := byRule[rule]
		if !ok {
			return
		}
		slices.Sort(fs)
		fs = slices.Compact(fs)
		out = append(out, selection{rule: rule, require: req, files: fs[:min(len(fs), maxRequirementPaths)]})
	}
	for _, r := range doc.Rules {
		add(r.Name, r.Require)
	}
	add(defaultRule, doc.Default)
	return out, nil
}

// requirement is the requirement of a selection given its evidence and the
// due obligations of the change that are open or answered. A named
// check with no result is pending, and so is a named agent with no status.
// It is satisfied only when every agent approved as well: an agent that is
// pending, rejected or needs a person holds the requirement back as a missing approval
// does, so that the landing is pending and never blocked for it. So does an
// outstanding obligation, whatever its paths are: they tell the author
// where to look.
func requirement(g selection, a EvidenceAnswer, due []DueObligation) Requirement {
	r := Requirement{
		Rule:  g.rule,
		Paths: g.files,
		Approvals: Approvals{
			Required:  g.require.Approvals,
			Counted:   a.Counted,
			Approvers: append([]string{}, g.require.Approvers...),
			Rejected:  a.RejectionOutstanding,
		},
		Checks: []Check{},
		Block:  g.require.Block,
		Agents: make([]AgentStatus, 0, len(g.require.Agents)),
		Obligations: RequiredObligations{
			Level: cmp.Or(g.require.Obligations, ObligationsNone), Outstanding: outstanding(g.require.Obligations, due),
		},
	}
	passed := true
	for _, name := range distinct(g.require.Checks) {
		status, ok := a.Checks[name]
		if !ok {
			status = CheckPending
		}
		passed = passed && status == CheckPassed
		r.Checks = append(r.Checks, Check{Name: name, Status: status})
	}
	for _, name := range g.require.Agents {
		status, ok := a.Agents[name]
		if !ok {
			status = agentPending
		}
		passed = passed && status == agentApproved
		asked := a.Questions[name]
		r.Agents = append(r.Agents, AgentStatus{Username: name, Status: status, ApprovalID: asked.ApprovalID, Question: asked.Question})
	}
	r.Satisfied = !r.Block && a.Counted >= r.Approvals.Required && !a.RejectionOutstanding && passed && len(r.Obligations.Outstanding) == 0
	return r
}

// outstanding are the obligations of due that do not have the level yet.
func outstanding(level string, due []DueObligation) []OutstandingObligation {
	out := []OutstandingObligation{}
	for _, o := range due {
		if level == ObligationsConfirmed || level == ObligationsAnswered && o.State == ObligationOpen {
			out = append(out, OutstandingObligation{Key: o.Key, State: o.State, From: o.From})
		}
	}
	return out
}

// reasonDraft is the reason a draft is blocked for, which wins over any
// structural cause: a draft is not measured for landing at all.
const reasonDraft = "draft"

// The statuses of a check.
const (
	CheckPassed  = "passed"
	CheckPending = "pending"
)

// The statuses of an agent a requirement names.
const (
	agentApproved = "approved"
	agentRejected = "rejected"
	agentPending  = "pending"
	// agentNeedsPerson is the status of one whose question is open.
	agentNeedsPerson = "needs_person"
)

// distinct is names with each name once, at its first position.
func distinct(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// result derives the status of reqs: blocked with cause when there is one,
// else blocked when a requirement blocks, pending when one is unsatisfied,
// ready when every one is satisfied or there is none. A change that paused
// holds back is pending where it would be ready, so that the owner may land
// it with an override, as past a missing approval.
func result(reqs []Requirement, cause *string, paused []Pause) Result {
	res := Result{Status: change.LandingReady, Requirements: reqs, Paused: paused}
	switch {
	case cause != nil:
		res.Status, res.Reason = change.LandingBlocked, cause
	case slices.ContainsFunc(reqs, func(r Requirement) bool { return r.Block }):
		res.Status = change.LandingBlocked
	case len(paused) > 0 || slices.ContainsFunc(reqs, func(r Requirement) bool { return !r.Satisfied }):
		res.Status = change.LandingPending
	}
	return res
}
