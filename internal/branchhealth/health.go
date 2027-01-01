package branchhealth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/agent-fox-dev/parley/internal/change"
	"github.com/agent-fox-dev/parley/internal/event"
	"github.com/agent-fox-dev/parley/internal/gitrepo"
	"github.com/agent-fox-dev/parley/internal/policy"
	"github.com/agent-fox-dev/parley/internal/server/timefmt"
)

// The states of a branch under a rule: red when the latest result of a
// check of the rule is failed, green when that of every check is passed,
// and unknown otherwise.
const (
	Green   = "green"
	Red     = "red"
	Unknown = "unknown"
)

// maxSuspects is how many commits of a range are read for one check.
const maxSuspects = 100

// State is the state of a branch under one rule, as the routes answer it.
// Since is when it began, null while it is unknown.
type State struct {
	Branch  string        `json:"branch"`
	HeadSHA string        `json:"head_sha"`
	Rule    string        `json:"rule"`
	State   string        `json:"state"`
	Since   *timefmt.Time `json:"since"`
	Checks  []CheckState  `json:"checks"`
}

// CheckState is a check of a rule on a branch: its latest result, all null
// while it has none, and, when that is failed, the last good commit before
// it, the first bad one after that, and what came in between.
type CheckState struct {
	Name      string    `json:"name"`
	Status    *string   `json:"status"`
	SHA       *string   `json:"sha"`
	URL       *string   `json:"url"`
	LastGreen *string   `json:"last_green"`
	FirstRed  *string   `json:"first_red"`
	Suspects  *Suspects `json:"suspects"`
}

// Suspects are the commits that can have broken a check: the landed changes
// they belong to, newest first, and the commits of none. Complete is false
// when no good commit is known, so that FirstRed alone is looked at, and
// Truncated is true when there are more commits than were read.
type Suspects struct {
	Changes   []Suspect `json:"changes"`
	Commits   []string  `json:"commits"`
	Complete  bool      `json:"complete"`
	Truncated bool      `json:"truncated"`
}

// Suspect is a landed change that can have broken a check.
type Suspect struct {
	Number     int64        `json:"number"`
	Ref        string       `json:"ref"`
	Title      string       `json:"title"`
	Author     change.Actor `json:"author"`
	SessionID  *string      `json:"session_id"`
	LandedSHA  string       `json:"landed_sha"`
	RevertedBy *int64       `json:"reverted_by"`
}

// result is the last result of a check on a commit that was passed or
// failed: when it was reported, and the number of the report among those
// of the check on the branch.
type result struct {
	sha, status string
	url         *string
	at          time.Time
	report      int64
}

// line is what a branch holds as git tells it: the commits from its head
// down to the oldest commit that was asked about, each before its parents,
// and the place of each. It answers for the commits of asked alone.
type line struct {
	commits []gitrepo.Ancestry
	place   map[string]int
	asked   map[string]bool
}

// lineOf reads the line of the branch at head that answers for shas.
func lineOf(ctx context.Context, repo *gitrepo.Repo, head string, shas []string) (line, error) {
	l := line{place: map[string]int{}, asked: map[string]bool{}}
	if len(shas) == 0 {
		return l, nil
	}
	for _, sha := range shas {
		l.asked[sha] = true
	}
	var err error
	if l.commits, err = repo.Descent(ctx, head, slices.Collect(maps.Keys(l.asked))); err != nil {
		return line{}, err
	}
	for i, c := range l.commits {
		l.place[c.ID] = i
	}
	return l, nil
}

// reached marks the commits that those at the places from reach, without
// themselves unless another of them reaches them.
func (l line) reached(from ...int) []bool {
	out, start := make([]bool, len(l.commits)), make([]bool, len(l.commits))
	for _, i := range from {
		start[i] = true
	}
	for i, c := range l.commits {
		if !out[i] && !start[i] {
			continue
		}
		for _, p := range c.Parents {
			if k, ok := l.place[p]; ok {
				out[k] = true
			}
		}
	}
	return out
}

// latest is the result on the commit that no other commit of results
// descends from, the one reported last among several such commits; results
// are all on the line.
func (l line) latest(results []result) (result, bool) {
	from := make([]int, len(results))
	for i, r := range results {
		from[i] = l.place[r.sha]
	}
	below := l.reached(from...)
	var best result
	found := false
	for _, r := range results {
		if !below[l.place[r.sha]] && (!found || r.report > best.report) {
			best, found = r, true
		}
	}
	return best, found
}

// judged is a check judged on a line: its latest result, nil for none, and
// when that is failed the last good commit, "" for none, the first bad one
// with when it became known that the check fails, and the commits that came
// in between, newest first.
type judged struct {
	name                string
	latest              *result
	lastGreen, firstRed string
	failedAt            time.Time
	suspects            []string
	complete, truncated bool
}

func (j judged) failed() bool { return j.latest != nil && j.latest.status == policy.CheckFailed }

// judge judges the check name from its results. One on a commit that is
// not on the line, as after the branch was moved by force, counts for
// nothing.
func (l line) judge(name string, results []result) judged {
	j := judged{name: name}
	results = slices.DeleteFunc(slices.Clone(results), func(r result) bool { _, on := l.place[r.sha]; return !on })
	latest, found := l.latest(results)
	if !found {
		return j
	}
	j.latest = &latest
	if !j.failed() {
		return j
	}
	at := l.place[latest.sha]
	before := l.reached(at)
	good, known := l.latest(slices.DeleteFunc(slices.Clone(results), func(r result) bool {
		return r.status != policy.CheckPassed || !before[l.place[r.sha]]
	}))
	// after is whether the commit at a place came after the last good one.
	after := func(int) bool { return true }
	if known {
		j.lastGreen = good.sha
		kept := l.reached(l.place[good.sha])
		kept[l.place[good.sha]] = true
		after = func(i int) bool { return !kept[i] }
	}
	// The results are looked at from the oldest commit on, so that the first
	// failed one in the range has no other before it.
	first := latest
	for _, r := range results {
		i := l.place[r.sha]
		if r.status == policy.CheckFailed && before[i] && after(i) && i > l.place[first.sha] {
			first = r
		}
	}
	j.firstRed, j.failedAt = first.sha, latest.at
	if first.at.Before(j.failedAt) {
		j.failedAt = first.at
	}
	if j.complete = known; !known {
		j.suspects = []string{first.sha}
		return j
	}
	in := l.reached(l.place[first.sha])
	in[l.place[first.sha]] = true
	for i, c := range l.commits {
		if !in[i] || !after(i) {
			continue
		}
		if len(j.suspects) == maxSuspects {
			j.truncated = true
			break
		}
		j.suspects = append(j.suspects, c.ID)
	}
	return j
}

// standing is a branch judged under a rule: its state, and the checks in
// the rule's order.
type standing struct {
	rule   policy.AfterLandingRule
	state  string
	checks []judged
}

// judgeRule judges the line under the rule, from the results by check.
func (l line) judgeRule(rule policy.AfterLandingRule, results map[string][]result) standing {
	s := standing{rule: rule, state: Green}
	for _, name := range rule.Checks {
		j := l.judge(name, results[name])
		s.checks = append(s.checks, j)
		switch {
		case j.failed():
			s.state = Red
		case j.latest == nil && s.state == Green:
			s.state = Unknown
		}
	}
	return s
}

// began is when the state began as far as the results tell: for red when
// the first check that fails was known to, for green when the last one
// passed.
func (s standing) began() time.Time {
	var out time.Time
	for _, j := range s.checks {
		switch {
		case s.state == Red && j.failed() && (out.IsZero() || j.failedAt.Before(out)):
			out = j.failedAt
		case s.state == Green && j.latest.at.After(out):
			out = j.latest.at
		}
	}
	return out
}

// decided is the last passed or failed result of each check of names on
// the commits of branch, by check, read through q.
func decided(ctx context.Context, q policy.Querier, workspace, branch string, names []string) (map[string][]result, error) {
	in, err := json.Marshal(names)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT name, sha, decided, decided_url, decided_at, decided_report FROM branch_checks
WHERE workspace_slug = ? AND branch = ? AND name IN (SELECT value FROM json_each(?)) AND decided IS NOT NULL`, workspace, branch, string(in))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]result{}
	for rows.Next() {
		var name string
		var r result
		var at int64
		if err := rows.Scan(&name, &r.sha, &r.status, &r.url, &at, &r.report); err != nil {
			return nil, err
		}
		r.at = time.Unix(0, at).UTC()
		out[name] = append(out[name], r)
	}
	return out, rows.Err()
}

// commitsOf are the commits that results are on.
func commitsOf(results map[string][]result) []string {
	var out []string
	for _, list := range results {
		for _, r := range list {
			out = append(out, r.sha)
		}
	}
	return out
}

// checksOf are the checks rules name, each once.
func checksOf(rules []policy.AfterLandingRule) []string {
	var out []string
	for _, r := range rules {
		out = append(out, r.Checks...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// place is a state's place in the list of a workspace: its branch, then
// its rule's index in the policy.
type place struct {
	Branch string
	Index  int
}

// survey is what the states of a workspace are computed from: its
// repository, the heads of its branches, the rules for after landing, and
// the place of each state, in order.
type survey struct {
	repo   *gitrepo.Repo
	heads  map[string]string
	rules  []policy.AfterLandingRule
	places []place
}

// survey reads, through q, the rules for after landing of the workspace
// slug and which of its branches they are about, branch alone unless it is
// "". A workspace without rules is answered without its repository.
func (c *Component) survey(ctx context.Context, q policy.Querier, slug, branch string) (survey, error) {
	ws, _, err := c.deps.Workspaces.Workspace(ctx, q, slug)
	if err != nil {
		return survey{}, err
	}
	rev, err := policy.CurrentRevision(ctx, q, slug)
	if err != nil || ws.Fork || len(rev.Document.AfterLanding) == 0 {
		return survey{}, err
	}
	if ws.Readable != nil {
		return survey{}, ws.Readable
	}
	s := survey{rules: rev.Document.AfterLanding}
	if s.repo, err = c.deps.Repos(ctx, slug); err != nil {
		return survey{}, err
	}
	if s.heads, err = s.repo.Branches(ctx); err != nil {
		return survey{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(s.heads)) {
		if branch != "" && name != branch {
			continue
		}
		for i, r := range s.rules {
			if r.Matches(name, ws.DefaultBranch) {
				s.places = append(s.places, place{name, i})
			}
		}
	}
	return s, nil
}

// States are the states of the branch of the workspace slug under each
// rule for after landing that is about it, in the policy's order, computed
// from the results read through q and from what the branch holds now.
func (c *Component) States(ctx context.Context, q policy.Querier, slug, branch string) ([]State, error) {
	s, err := c.survey(ctx, q, slug, branch)
	if err != nil {
		return nil, err
	}
	return c.states(ctx, q, slug, s, s.places)
}

// states are the states at places, a part of those of s, whose places of
// one branch follow one another.
func (c *Component) states(ctx context.Context, q policy.Querier, slug string, s survey, places []place) ([]State, error) {
	out := []State{}
	for len(places) > 0 {
		branch := places[0].Branch
		var rules []policy.AfterLandingRule
		for len(places) > 0 && places[0].Branch == branch {
			rules, places = append(rules, s.rules[places[0].Index]), places[1:]
		}
		results, err := decided(ctx, q, slug, branch, checksOf(rules))
		if err != nil {
			return nil, err
		}
		l, err := lineOf(ctx, s.repo, s.heads[branch], commitsOf(results))
		if err != nil {
			return nil, err
		}
		for _, rule := range rules {
			state, err := c.answer(ctx, q, slug, branch, l.judgeRule(rule, results))
			if err != nil {
				return nil, err
			}
			state.HeadSHA = s.heads[branch]
			out = append(out, state)
		}
	}
	return out, nil
}

// answer is s, the standing of branch, as the routes answer it, without
// the branch's head.
func (c *Component) answer(ctx context.Context, q policy.Querier, slug, branch string, s standing) (State, error) {
	out := State{Branch: branch, Rule: s.rule.Name, State: s.state, Checks: []CheckState{}}
	if s.state != Unknown {
		since := s.began()
		last, found, err := readAnnounced(ctx, q, slug, branch, s.rule.Name)
		if err != nil {
			return State{}, err
		}
		if found && last.state == s.state {
			since = last.since
		}
		out.Since = timefmt.Optional(&since)
	}
	for _, j := range s.checks {
		cs := CheckState{Name: j.name}
		if j.latest != nil {
			cs.Status, cs.SHA, cs.URL = &j.latest.status, &j.latest.sha, j.latest.url
		}
		if j.failed() {
			cs.LastGreen, cs.FirstRed = named(j.lastGreen), named(j.firstRed)
			suspects, err := c.suspectsOf(ctx, q, slug, j)
			if err != nil {
				return State{}, err
			}
			cs.Suspects = &suspects
		}
		out.Checks = append(out.Checks, cs)
	}
	return out, nil
}

// named is sha, nil for "".
func named(sha string) *string {
	if sha == "" {
		return nil
	}
	return &sha
}

// landedIn are the numbers of the changes that landed the commits shas, in
// the order of the commits and each once, and the commits that no change
// landed.
func (c *Component) landedIn(ctx context.Context, q policy.Querier, slug string, shas []string) (numbers []int64, others []string, err error) {
	by, err := c.deps.Changes.LandedBy(ctx, q, slug, shas)
	if err != nil {
		return nil, nil, err
	}
	numbers, others = []int64{}, []string{}
	for _, sha := range shas {
		n, landed := by[sha]
		switch {
		case !landed:
			others = append(others, sha)
		case !slices.Contains(numbers, n):
			numbers = append(numbers, n)
		}
	}
	return numbers, others, nil
}

// suspectsOf is what came in between the last good commit of j and the
// first bad one.
func (c *Component) suspectsOf(ctx context.Context, q policy.Querier, slug string, j judged) (Suspects, error) {
	numbers, others, err := c.landedIn(ctx, q, slug, j.suspects)
	if err != nil {
		return Suspects{}, err
	}
	out := Suspects{Changes: []Suspect{}, Commits: others, Complete: j.complete, Truncated: j.truncated}
	for _, n := range numbers {
		ch, err := c.deps.Changes.ReadChange(ctx, q, slug, n)
		if err != nil {
			return Suspects{}, err
		}
		s := Suspect{Number: n, Ref: ch.Ref, Title: ch.Title, Author: ch.Author, SessionID: ch.SessionID, RevertedBy: ch.RevertedBy}
		if ch.Landed != nil {
			s.LandedSHA = ch.Landed.SHA
		}
		out.Changes = append(out.Changes, s)
	}
	return out, nil
}

// The events that tell whoever has to react that a branch broke under a
// rule, and that it is good again.
const (
	eventRed   = "parley.branch.red"
	eventGreen = "parley.branch.green"
)

// errOvertaken says that a result was stored on a commit git was not asked
// about since a report asked it.
var errOvertaken = errors.New("another commit was reported in between")

// report stores s, prunes the results of its check and announces the
// states that the report finds changed, all in one transaction. Git is
// asked for the order of the reported commits before it, and the states
// are judged in it from the results it sees; a report on another commit in
// between has git asked again, so that of two reports at once the second
// judges with the result of the first.
func (c *Component) report(ctx context.Context, s stored, defaultBranch string) error {
	for {
		// The results are read before the head: one that is stored in
		// between, on a commit the head does not have yet, is then one git
		// was not asked about, and not one that seems to have left the
		// branch.
		_, results, err := c.ruling(ctx, c.deps.Store.Main(), s, defaultBranch)
		if err != nil {
			return err
		}
		repo, head, err := c.onBranch(ctx, s.Workspace, s.Branch, s.SHA)
		if err != nil {
			return err
		}
		l, err := lineOf(ctx, repo, head, append(commitsOf(results), s.SHA))
		if err != nil {
			return err
		}
		err = c.deps.Store.Tx(ctx, func(tx *sql.Tx) error { return c.reportIn(ctx, tx, s, defaultBranch, l) })
		if !errors.Is(err, errOvertaken) {
			return err
		}
	}
}

// ruling reads, through q, the rules for after landing that name the check
// of s and are about its branch, and the results of all their checks.
func (c *Component) ruling(ctx context.Context, q policy.Querier, s stored, defaultBranch string) ([]policy.AfterLandingRule, map[string][]result, error) {
	rev, err := policy.CurrentRevision(ctx, q, s.Workspace)
	if err != nil {
		return nil, nil, err
	}
	var rules []policy.AfterLandingRule
	for _, r := range rev.Document.AfterLanding {
		if r.Matches(s.Branch, defaultBranch) && slices.Contains(r.Checks, s.Name) {
			rules = append(rules, r)
		}
	}
	results, err := decided(ctx, q, s.Workspace, s.Branch, checksOf(rules))
	return rules, results, err
}

// reportIn is report in its transaction tx, with the line l read before
// it. It fails with errOvertaken when l does not answer for a result.
func (c *Component) reportIn(ctx context.Context, tx *sql.Tx, s stored, defaultBranch string, l line) error {
	// The workspace may have been archived or deleted since git was asked.
	if _, err := c.ready(ctx, tx, s.Workspace); err != nil {
		return err
	}
	if err := put(ctx, tx, s); err != nil {
		return err
	}
	rules, results, err := c.ruling(ctx, tx, s, defaultBranch)
	if err != nil {
		return err
	}
	for _, sha := range commitsOf(results) {
		if !l.asked[sha] {
			return errOvertaken
		}
	}
	if _, err := c.deps.Events.Emit(ctx, tx, event.Input{
		Type: eventCheck, Workspace: &s.Workspace, ActorType: s.By.ActorType, ActorID: s.By.ActorID,
		ResourceType: "branch", ResourceID: s.Branch,
		Metadata: map[string]any{"branch": s.Branch, "sha": s.SHA, "name": s.Name, "status": s.Status},
	}); err != nil {
		return err
	}
	var keep []string
	for _, rule := range rules {
		now := l.judgeRule(rule, results)
		if err := c.announce(ctx, tx, s, now); err != nil {
			return err
		}
		for _, j := range now.checks {
			if j.name == s.Name && j.failed() {
				keep = []string{j.lastGreen, j.firstRed}
			}
		}
	}
	return prune(ctx, tx, s.Workspace, s.Branch, s.Name, keep)
}

// announce stores the state now that the report s finds the branch in, and
// writes its event when it is red and was not announced so, or green after
// it was announced red. An unknown state is not stored, so that a branch
// whose state was unknown for a while is not announced twice.
func (c *Component) announce(ctx context.Context, tx *sql.Tx, s stored, now standing) error {
	if now.state == Unknown {
		return nil
	}
	last, found, err := readAnnounced(ctx, tx, s.Workspace, s.Branch, now.rule.Name)
	if err != nil {
		return err
	}
	a := announced{state: now.state, since: now.began(), checks: now.rule.Checks, suspects: []int64{}}
	if found && last.state == now.state {
		a.since = last.since
	}
	if now.state == Red {
		if err := c.broken(ctx, tx, s.Workspace, now, &a); err != nil {
			return err
		}
	}
	if err := writeAnnounced(ctx, tx, s.Workspace, s.Branch, now.rule.Name, a); err != nil {
		return err
	}
	in := event.Input{Workspace: &s.Workspace, ActorType: event.ActorSystem, ResourceType: "branch", ResourceID: s.Branch}
	meta := map[string]any{"branch": s.Branch, "rule": now.rule.Name, "checks": a.checks, "sha": s.SHA}
	switch {
	case now.state == Red && last.state != Red:
		in.Type = eventRed
		meta["last_green"], meta["first_red"], meta["suspects"] = a.lastGreen, a.firstRed, a.suspects
	case now.state == Green && last.state == Red:
		in.Type = eventGreen
	default:
		return nil
	}
	in.Metadata = meta
	_, err = c.deps.Events.Emit(ctx, tx, in)
	return err
}

// broken fills in what the red state now is red for.
func (c *Component) broken(ctx context.Context, tx *sql.Tx, slug string, now standing, a *announced) error {
	a.checks = nil
	for _, j := range now.checks {
		if !j.failed() {
			continue
		}
		if a.checks == nil {
			a.lastGreen, a.firstRed = named(j.lastGreen), named(j.firstRed)
		}
		a.checks = append(a.checks, j.name)
		numbers, _, err := c.landedIn(ctx, tx, slug, j.suspects)
		if err != nil {
			return err
		}
		for _, n := range numbers {
			if len(a.suspects) < maxSuspects && !slices.Contains(a.suspects, n) {
				a.suspects = append(a.suspects, n)
			}
		}
	}
	return nil
}
