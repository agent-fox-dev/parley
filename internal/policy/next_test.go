package policy

import (
	"encoding/json"
	"testing"

	"github.com/agent-fox-dev/parley/internal/change"
)

// landable is an open change with no reason but its land, changed by edits.
func landable(edits ...func(*change.Change)) change.Change {
	ch := change.Change{State: change.StateOpen, Mergeable: change.MergeableClean, Landing: change.Landing{Status: change.LandingReady}}
	for _, edit := range edits {
		edit(&ch)
	}
	return ch
}

// requiring gives the change the landing the evaluator derives from reqs.
func requiring(t *testing.T, reqs ...Requirement) func(*change.Change) {
	t.Helper()
	l, err := result(reqs, nil, nil).Landing()
	if err != nil {
		t.Fatal(err)
	}
	return func(ch *change.Change) { ch.Landing = l }
}

// pausing is requiring for a change that two rules hold back while main is red.
func pausing(t *testing.T, reqs ...Requirement) func(*change.Change) {
	t.Helper()
	l, err := result(reqs, nil, []Pause{{Rule: "main-build", Branch: "main", Checks: []string{"build", "e2e"}}, {Rule: "lint", Branch: "main", Checks: []string{"lint"}}}).Landing()
	if err != nil {
		t.Fatal(err)
	}
	return func(ch *change.Change) { ch.Landing = l }
}

// unsatisfied is a requirement of rule that is not satisfied for what edit
// sets; on its own it needs no approval, check or agent.
func unsatisfied(rule string, edit func(*Requirement)) Requirement {
	r := Requirement{Rule: rule, Approvals: Approvals{Approvers: []string{"owner"}}}
	edit(&r)
	return r
}

// wantNext reports an error unless the next move of ch, above the change
// below (0 for none), is want as JSON.
func wantNext(t *testing.T, ch change.Change, below int64, want string, due ...DueObligation) {
	t.Helper()
	var under change.Below
	if below != 0 {
		under.Held = &below
	}
	reqs, err := requirementsOf(ch.Landing)
	if err != nil {
		t.Fatal(err)
	}
	next, err := nextMove(ch, reqs, under, due)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("next = %s\nwant   %s", got, want)
	}
}

func TestNextMove_AsksTheFirstPartyAReasonIsAddressedTo(t *testing.T) {
	check := func(status string) func(*Requirement) {
		return func(r *Requirement) { r.Checks = []Check{{"ci", status}} }
	}
	pendingAgent := func(r *Requirement) { r.Agents = []AgentStatus{{Username: "sec", Status: agentPending}} }
	missing := func(r *Requirement) { r.Approvals.Required = 1 }
	unknown := func(ch *change.Change) { ch.Mergeable = change.MergeableUnknown }
	asked := func(r *Requirement) {
		r.Agents = []AgentStatus{{Username: "sec", Status: agentNeedsPerson, ApprovalID: "q1", Question: "May it?"}}
	}
	const question = `{"kind":"question","who":"person","agent":"sec","rules":["a"],"approvers":["owner"],"approval_id":"q1","question":"May it?"}`
	const approval = `{"kind":"approval","who":"person","rule":"a","missing":1,"approvers":["owner"]}`
	const paused = `{"kind":"paused","who":"hub","rule":"main-build","branch":"main","checks":["build","e2e"]},` +
		`{"kind":"paused","who":"hub","rule":"lint","branch":"main","checks":["lint"]}`
	for _, tc := range []struct {
		name  string
		ch    change.Change
		below int64
		want  string
	}{
		{"a failed check and a missing approval",
			landable(requiring(t, unsatisfied("a", func(r *Requirement) { check("failed")(r); missing(r) }))), 0,
			`{"who":"author","reasons":[{"kind":"check_failed","who":"author","name":"ci","rules":["a"]},` + approval + `]}`},
		{"a pending check and a pending agent",
			landable(requiring(t, unsatisfied("a", func(r *Requirement) { check(CheckPending)(r); pendingAgent(r) }))), 0,
			`{"who":"runner","reasons":[{"kind":"check_pending","who":"runner","name":"ci","rules":["a"]},{"kind":"verdict","who":"reviewer","agent":"sec","rules":["a"]}]}`},
		{"an open question", landable(requiring(t, unsatisfied("a", asked))), 0, `{"who":"person","reasons":[` + question + `]}`},
		{"a pending check, a missing approval and an open question",
			landable(requiring(t, unsatisfied("a", func(r *Requirement) { check(CheckPending)(r); missing(r); asked(r) }))), 0,
			`{"who":"runner","reasons":[{"kind":"check_pending","who":"runner","name":"ci","rules":["a"]},` + approval + `,` + question + `]}`},
		{"a pending agent and a missing approval",
			landable(requiring(t, unsatisfied("a", func(r *Requirement) { pendingAgent(r); missing(r) }))), 0,
			`{"who":"reviewer","reasons":[{"kind":"verdict","who":"reviewer","agent":"sec","rules":["a"]},` + approval + `]}`},
		{"a missing approval before the mergeability is known",
			landable(unknown, requiring(t, unsatisfied("a", missing))), 0,
			`{"who":"person","reasons":[` + approval + `,{"kind":"mergeability","who":"hub"}]}`},
		{"the mergeability is not known", landable(unknown), 0, `{"who":"hub","reasons":[{"kind":"mergeability","who":"hub"}]}`},
		{"a change below cannot land", landable(), 7, `{"who":"hub","reasons":[{"kind":"below","who":"hub","number":7}]}`},
		{"a red branch holds it", landable(pausing(t)), 0, `{"who":"hub","reasons":[` + paused + `]}`},
		{"a red branch holds it, and it would land by itself", landable(pausing(t), func(ch *change.Change) { ch.AutoLand = true }), 0,
			`{"who":"hub","reasons":[` + paused + `]}`},
		{"a missing approval and a red branch", landable(pausing(t, unsatisfied("a", missing))), 0,
			`{"who":"person","reasons":[` + approval + `,` + paused + `]}`},
		{"it can land", landable(), 0, `{"who":"ready","reasons":[{"kind":"land","who":"ready"}]}`},
		{"it lands by itself", landable(func(ch *change.Change) { ch.AutoLand = true }), 0,
			`{"who":"hub","reasons":[{"kind":"auto_land","who":"hub"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) { wantNext(t, tc.ch, tc.below, tc.want) })
	}
}

func TestNextMove_ListsWhatEachRequirementWaitsFor(t *testing.T) {
	asked := []AgentStatus{{Username: "sec", Status: agentNeedsPerson, ApprovalID: "q1", Question: "May it?"}}
	both := func(r *Requirement) {
		r.Checks, r.Agents = []Check{{"ci", CheckPending}}, []AgentStatus{{Username: "sec", Status: agentPending}}
	}
	for _, tc := range []struct {
		name string
		reqs []Requirement
		want string
	}{
		{"a check that failed", []Requirement{unsatisfied("a", func(r *Requirement) { r.Checks = []Check{{"ci", "failed"}, {"lint", CheckPassed}} })},
			`{"who":"author","reasons":[{"kind":"check_failed","who":"author","name":"ci","rules":["a"]}]}`},
		{"an agent that rejected", []Requirement{unsatisfied("a", func(r *Requirement) { r.Agents = []AgentStatus{{Username: "sec", Status: agentRejected}} })},
			`{"who":"author","reasons":[{"kind":"agent_rejected","who":"author","agent":"sec","rules":["a"]}]}`},
		{"a person's rejection in two rules", []Requirement{
			unsatisfied("a", func(r *Requirement) { r.Approvals.Rejected = true }), {Rule: "b", Satisfied: true},
			unsatisfied("c", func(r *Requirement) { r.Approvals.Rejected = true })},
			`{"who":"author","reasons":[{"kind":"rejected","who":"author","rules":["a","c"]}]}`},
		{"one of two approvals", []Requirement{unsatisfied("a", func(r *Requirement) { r.Approvals.Required, r.Approvals.Counted = 2, 1 })},
			`{"who":"person","reasons":[{"kind":"approval","who":"person","rule":"a","missing":1,"approvers":["owner"]}]}`},
		{"two rules that block", []Requirement{
			unsatisfied("a", func(r *Requirement) { r.Block = true }), unsatisfied("b", func(r *Requirement) { r.Block = true })},
			`{"who":"person","reasons":[{"kind":"blocked","who":"person","rule":"a"},{"kind":"blocked","who":"person","rule":"b"}]}`},
		{"two rules that wait for the same question", []Requirement{
			unsatisfied("a", func(r *Requirement) { r.Agents = asked }),
			unsatisfied("b", func(r *Requirement) { r.Agents, r.Approvals.Approvers = asked, []string{"owner", "user:mel"} })},
			`{"who":"person","reasons":[{"kind":"question","who":"person","agent":"sec","rules":["a","b"],"approvers":["owner","user:mel"],"approval_id":"q1","question":"May it?"}]}`},
		{"two rules that name the same check and agent", []Requirement{unsatisfied("a", both), unsatisfied("b", both)},
			`{"who":"runner","reasons":[{"kind":"check_pending","who":"runner","name":"ci","rules":["a","b"]},` +
				`{"kind":"verdict","who":"reviewer","agent":"sec","rules":["a","b"]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) { wantNext(t, landable(requiring(t, tc.reqs...)), 0, tc.want) })
	}
}

func TestNextMove_ReadsARequirementStoredBeforeItShowedRejections(t *testing.T) {
	stored := func(counted string) change.Change {
		return landable(func(ch *change.Change) {
			ch.Landing = change.Landing{Status: change.LandingPending, Requirements: []json.RawMessage{json.RawMessage(
				`{"rule":"a","paths":[],"approvals":{"required":1,"counted":` + counted + `,"approvers":["owner"]},"checks":[],"block":false,"satisfied":false}`)}}
		})
	}
	wantNext(t, stored("0"), 0, `{"who":"person","reasons":[{"kind":"approval","who":"person","rule":"a","missing":1,"approvers":["owner"]}]}`)
	// Nothing it shows is missing, so a rejection is all that can hold it.
	wantNext(t, stored("1"), 0, `{"who":"author","reasons":[{"kind":"rejected","who":"author","rules":["a"]}]}`)
}

func TestNextMove_ListsWhatHoldsTheChangeOutsideThePolicy(t *testing.T) {
	cause := func(s string) func(*change.Change) {
		return func(ch *change.Change) { ch.Landing = change.Landing{Status: change.LandingBlocked, Reason: &s} }
	}
	mergeable := func(s string) func(*change.Change) { return func(ch *change.Change) { ch.Mergeable = s } }
	restack := func(reason *string) func(*change.Change) {
		return func(ch *change.Change) { ch.NeedsRestack, ch.RestackReason = true, reason }
	}
	const land = `,{"kind":"land","who":"ready"}]}`
	for _, tc := range []struct {
		name string
		ch   change.Change
		want string
	}{
		{"nothing to land", landable(cause("nothing_to_land")), `{"who":"author","reasons":[{"kind":"cannot_land","who":"author","cause":"nothing_to_land"}]}`},
		{"no target", landable(cause("target_not_found")), `{"who":"author","reasons":[{"kind":"cannot_land","who":"author","cause":"target_not_found"}]}`},
		{"merge commits", landable(cause("merge_commits")), `{"who":"author","reasons":[{"kind":"cannot_land","who":"author","cause":"merge_commits"}]}`},
		{"unrelated history", landable(cause("unrelated_history")), `{"who":"author","reasons":[{"kind":"cannot_land","who":"author","cause":"unrelated_history"}]}`},
		{"a conflict", landable(mergeable(change.MergeableConflict)), `{"who":"author","reasons":[{"kind":"conflict","who":"author"}]}`},
		{"no mergeability yet", landable(mergeable(change.MergeableUnknown)), `{"who":"hub","reasons":[{"kind":"mergeability","who":"hub"}]}`},
		{"a restack that conflicted", landable(mergeable(change.MergeableConflict), restack(new(change.RestackConflict))),
			`{"who":"author","reasons":[{"kind":"conflict","who":"author"},{"kind":"restack","who":"author","cause":"conflict"}]}`},
		// These two change nothing of whether the change can land.
		{"no automatic restack", landable(restack(new(change.RestackAutoOff))), `{"who":"author","reasons":[{"kind":"restack","who":"author","cause":"auto_restack_off"}` + land},
		{"too deep a stack", landable(restack(new(change.RestackTooDeep))), `{"who":"author","reasons":[{"kind":"restack","who":"author","cause":"stack_too_deep"}` + land},
		{"a restack that waits", landable(mergeable(change.MergeableUnknown), restack(nil)),
			`{"who":"hub","reasons":[{"kind":"mergeability","who":"hub"},{"kind":"restacking","who":"hub"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) { wantNext(t, tc.ch, 0, tc.want) })
	}
}

func TestNextMove_AsksOnlyTheAuthorOfADraft(t *testing.T) {
	waiting := requiring(t, unsatisfied("a", func(r *Requirement) {
		r.Checks, r.Approvals.Required = []Check{{"ci", CheckPending}}, 1
	}))
	draft := landable(waiting, func(ch *change.Change) {
		ch.State, ch.Mergeable = change.StateDraft, change.MergeableConflict
		ch.Landing.Status, ch.Landing.Reason = change.LandingBlocked, new(reasonDraft)
	})
	wantNext(t, draft, 3, `{"who":"author","reasons":[{"kind":"draft","who":"author"},{"kind":"conflict","who":"author"}]}`)
}

func TestNextMove_AsksForWhatItsObligationsWaitFor(t *testing.T) {
	waits := func(rule string, out ...OutstandingObligation) Requirement {
		return unsatisfied(rule, func(r *Requirement) {
			r.Obligations = RequiredObligations{Level: ObligationsConfirmed, Outstanding: out}
		})
	}
	open := OutstandingObligation{Key: "rename", State: ObligationOpen, From: new(int64(12))}
	byAgent, byPerson := OutstandingObligation{Key: "a", State: ObligationAnswered}, OutstandingObligation{Key: "p", State: ObligationAnswered}
	due := []DueObligation{{Key: "a", State: ObligationAnswered, Reporter: "rev", ByAgent: true}, {Key: "p", State: ObligationAnswered, Reporter: "dana"}}
	const author = `{"kind":"obligation","who":"author","key":"rename","from":12,"rules":["x","y"]}`
	const reviewer = `{"kind":"obligation_confirm","who":"reviewer","key":"a","reporter":"rev","rules":["x"]}`
	const person = `{"kind":"obligation_confirm","who":"person","key":"p","reporter":"dana","rules":["x"]}`
	for _, tc := range []struct {
		name string
		ch   change.Change
		want string
	}{
		{"an open one in two rules", landable(requiring(t, waits("x", open), waits("y", open))), `{"who":"author","reasons":[` + author + `]}`},
		{"one without a source", landable(requiring(t, waits("x", OutstandingObligation{Key: "k", State: ObligationOpen}))),
			`{"who":"author","reasons":[{"kind":"obligation","who":"author","key":"k","rules":["x"]}]}`},
		{"an answer to an agent", landable(requiring(t, waits("x", byAgent))), `{"who":"reviewer","reasons":[` + reviewer + `]}`},
		{"an answer to a person", landable(requiring(t, waits("x", byPerson))), `{"who":"person","reasons":[` + person + `]}`},
		{"one of each", landable(requiring(t, waits("x", byPerson, byAgent, open), waits("y", open))),
			`{"who":"author","reasons":[` + author + `,` + reviewer + `,` + person + `]}`},
		{"a draft asks its author alone", landable(requiring(t, waits("x", byPerson, byAgent, open), waits("y", open)), func(ch *change.Change) { ch.State = change.StateDraft }),
			`{"who":"author","reasons":[{"kind":"draft","who":"author"},` + author + `]}`},
	} {
		t.Run(tc.name, func(t *testing.T) { wantNext(t, tc.ch, 0, tc.want, due...) })
	}
}
