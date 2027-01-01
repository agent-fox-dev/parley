package policy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/policy"
)

// knownUsers answers the validator's lookups from fixed sets of usernames:
// names are the persons, agents the agents, and assigned the agents assigned
// to each workspace. err, when set, is the failure of every lookup.
type knownUsers struct {
	names    map[string]bool
	agents   map[string]bool
	assigned map[string]map[string]bool
	err      error
}

func (u knownUsers) UserKind(_ context.Context, username string) (string, error) {
	switch {
	case u.err != nil:
		return "", u.err
	case u.agents[username]:
		return identity.KindAgent, nil
	case u.names[username]:
		return identity.KindPerson, nil
	}
	return "", nil
}

func (u knownUsers) AssignedAgent(_ context.Context, workspace, username string) (bool, error) {
	if u.err != nil {
		return false, u.err
	}
	return u.agents[username] && u.assigned[workspace][username], nil
}

// users are the persons dana and blocked-bob and the agents rev, sec and a0
// to a10, assigned to api, loose, assigned to no workspace, and away,
// assigned to web only.
var users = func() knownUsers {
	u := knownUsers{
		names:    map[string]bool{"dana": true, "blocked-bob": true},
		agents:   map[string]bool{"rev": true, "sec": true, "loose": true, "away": true},
		assigned: map[string]map[string]bool{"api": {"rev": true, "sec": true}, "web": {"away": true}},
	}
	for i := range 11 {
		name := "a" + strconv.Itoa(i)
		u.agents[name], u.assigned["api"][name] = true, true
	}
	return u
}()

// agentList is the JSON list of the agents a0 to a(n-1).
func agentList(n int) string {
	names := make([]string, n)
	for i := range names {
		names[i] = `"a` + strconv.Itoa(i) + `"`
	}
	return "[" + strings.Join(names, ", ") + "]"
}

// threeRules is a document with a rule for docs, one for billing limited to
// some targets, and one that blocks secrets.
const threeRules = `{
  "default": {"approvals": 0},
  "rules": [
    {"name": "docs", "paths": ["docs/**", "**/*.md"], "exclude": ["docs/internal/**"], "require": {}},
    {"name": "billing", "paths": ["billing/**"], "targets": ["main", "release/*"],
     "require": {"approvals": 1, "approvers": ["owner", "user:dana"], "checks": ["test", "billing-e2e"], "fresh_checks": true}},
    {"name": "secrets", "paths": ["deploy/secrets/**"], "require": {"block": true}}
  ]
}`

// owner is the requirement every absent member leaves.
func owner() policy.Require {
	return policy.Require{Approvers: []string{"owner"}, Checks: []string{}, Agents: []string{}, Obligations: "none"}
}

// obliging is owner with what it asks of obligations.
func obliging(level string) policy.Require {
	r := owner()
	r.Obligations = level
	return r
}

// validate validates raw as a document for the workspace api.
func validate(t *testing.T, raw string) (*policy.Document, error) {
	t.Helper()
	return policy.Validate(context.Background(), []byte(raw), "api", users)
}

func TestValidate_AcceptsADocumentAndReturnsItsNormalForm(t *testing.T) {
	long := strings.Repeat("n", 63)
	glob := strings.Repeat("g", 255)
	none, all := []policy.AfterLandingRule{}, []string{"**"}
	var twenty []policy.AfterLandingRule
	for i := range 20 {
		twenty = append(twenty, policy.AfterLandingRule{Name: fmt.Sprintf("r%d", i), Paths: all, Exclude: []string{}})
		for k := range 20 {
			twenty[i].Checks = append(twenty[i].Checks, fmt.Sprintf("c%d", k))
		}
	}
	cases := []struct {
		name string
		raw  string
		want policy.Document
	}{
		{"empty object, the never-set document", `{}`, policy.NeverSet},
		{"three rules", threeRules, policy.Document{AfterLanding: none, Default: owner(), Rules: []policy.Rule{
			{Name: "docs", Paths: []string{"docs/**", "**/*.md"}, Exclude: []string{"docs/internal/**"}, Require: owner()},
			{Name: "billing", Paths: []string{"billing/**"}, Exclude: []string{}, Targets: []string{"main", "release/*"},
				Require: policy.Require{Approvals: 1, Approvers: []string{"owner", "user:dana"}, Checks: []string{"test", "billing-e2e"}, FreshChecks: true, Agents: []string{}, Obligations: "none"}},
			{Name: "secrets", Paths: []string{"deploy/secrets/**"}, Exclude: []string{}, Require: policy.Require{Approvers: []string{"owner"}, Checks: []string{}, Block: true, Agents: []string{}, Obligations: "none"}},
		}}},
		{"rule of name, paths and an empty require", `{"rules": [{"name": "a", "paths": ["a/**"], "require": {}}]}`,
			policy.Document{AfterLanding: none, Default: owner(), Rules: []policy.Rule{{Name: "a", Paths: []string{"a/**"}, Exclude: []string{}, Require: owner()}}}},
		{"members the format does not define", `{"comment": "x", "rules": [{"name": "a", "owner_team": "t", "paths": ["a"], "require": {}}]}`,
			policy.Document{AfterLanding: none, Default: owner(), Rules: []policy.Rule{{Name: "a", Paths: []string{"a"}, Exclude: []string{}, Require: owner()}}}},
		{"ten approvals and a name of 63 characters", `{"rules": [{"name": "` + long + `", "paths": ["a"], "require": {"approvals": 10, "approvers": ["member"]}}]}`,
			policy.Document{AfterLanding: none, Default: owner(), Rules: []policy.Rule{{Name: long, Paths: []string{"a"}, Exclude: []string{},
				Require: policy.Require{Approvals: 10, Approvers: []string{"member"}, Checks: []string{}, Agents: []string{}, Obligations: "none"}}}}},
		{"path glob of 255 characters", `{"rules": [{"name": "a", "paths": ["` + glob + `"], "require": {}}]}`,
			policy.Document{AfterLanding: none, Default: owner(), Rules: []policy.Rule{{Name: "a", Paths: []string{glob}, Exclude: []string{}, Require: owner()}}}},
		{"a requirement that names no agent", `{"default": {"approvals": 1}, "rules": [{"name": "a", "paths": ["a"], "require": {"checks": ["test"]}}]}`,
			policy.Document{AfterLanding: none, Default: policy.Require{Approvals: 1, Approvers: []string{"owner"}, Checks: []string{}, Agents: []string{}, Obligations: "none"},
				Rules: []policy.Rule{{Name: "a", Paths: []string{"a"}, Exclude: []string{},
					Require: policy.Require{Approvers: []string{"owner"}, Checks: []string{"test"}, Agents: []string{}, Obligations: "none"}}}}},
		{"no agents and fresh_agents false, as written", `{"default": {"agents": [], "fresh_agents": false}, "rules": [{"name": "a", "paths": ["a"], "require": {"agents": [], "fresh_agents": false}}]}`,
			policy.Document{AfterLanding: none, Default: owner(), Rules: []policy.Rule{{Name: "a", Paths: []string{"a"}, Exclude: []string{}, Require: owner()}}}},
		{"agents in the order given, and fresh_agents", `{"default": {"agents": ["rev"]}, "rules": [{"name": "a", "paths": ["a"], "require": {"agents": ["sec", "rev"], "fresh_agents": true}}]}`,
			policy.Document{AfterLanding: none, Default: policy.Require{Approvers: []string{"owner"}, Checks: []string{}, Agents: []string{"rev"}, Obligations: "none"},
				Rules: []policy.Rule{{Name: "a", Paths: []string{"a"}, Exclude: []string{},
					Require: policy.Require{Approvers: []string{"owner"}, Checks: []string{}, Agents: []string{"sec", "rev"}, FreshAgents: true, Obligations: "none"}}}}},
		{"ten agents", `{"default": {"agents": ` + agentList(10) + `}}`,
			policy.Document{AfterLanding: none, Default: policy.Require{Approvers: []string{"owner"}, Checks: []string{},
				Agents: []string{"a0", "a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9"}, Obligations: "none"}, Rules: []policy.Rule{}}},
		{"what a rule asks of obligations", `{"default": {"obligations": "confirmed"}, "rules": [{"name": "a", "paths": ["a"], "require": {"obligations": "answered"}}, {"name": "b", "paths": ["b"], "require": {"obligations": "none"}}]}`,
			policy.Document{AfterLanding: none, Default: obliging("confirmed"), Rules: []policy.Rule{
				{Name: "a", Paths: []string{"a"}, Exclude: []string{}, Require: obliging("answered")},
				{Name: "b", Paths: []string{"b"}, Exclude: []string{}, Require: owner()}}}},
		{"rules for after landing", `{"after_landing": [{"name": "build", "checks": ["build", "e2e"]}, {"name": "default", "targets": ["release/*", "main"], "checks": ["build"]}]}`,
			policy.Document{Default: owner(), Rules: []policy.Rule{}, AfterLanding: []policy.AfterLandingRule{
				{Name: "build", Checks: []string{"build", "e2e"}, Paths: all, Exclude: []string{}},
				{Name: "default", Targets: []string{"release/*", "main"}, Checks: []string{"build"}, Paths: all, Exclude: []string{}}}}},
		{"rules for after landing that pause", `{"after_landing": [{"name": "all", "checks": ["c"], "pause": true}, {"name": "api", "checks": ["c"], "pause": true, "paths": ["api/**"], "exclude": ["**/*.md"]}]}`,
			policy.Document{Default: owner(), Rules: []policy.Rule{}, AfterLanding: []policy.AfterLandingRule{
				{Name: "all", Checks: []string{"c"}, Pause: true, Paths: all, Exclude: []string{}},
				{Name: "api", Checks: []string{"c"}, Pause: true, Paths: []string{"api/**"}, Exclude: []string{"**/*.md"}}}}},
		{"the defaults of a rule that does not pause written out", inAfterLanding(`"name": "b", "checks": ["c"], "pause": false, "paths": ["**"], "exclude": []`),
			policy.Document{Default: owner(), Rules: []policy.Rule{}, AfterLanding: []policy.AfterLandingRule{{Name: "b", Checks: []string{"c"}, Paths: all, Exclude: []string{}}}}},
		{"twenty rules of twenty checks for after landing", afterLanding(20, 20), policy.Document{Default: owner(), Rules: []policy.Rule{}, AfterLanding: twenty}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nf, err := validate(t, tc.raw)
			if err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if !reflect.DeepEqual(*nf, tc.want) {
				t.Fatalf("normal form = %+v, want %+v", *nf, tc.want)
			}
			again, err := validate(t, string(mustMarshal(t, nf)))
			if err != nil || !reflect.DeepEqual(again, nf) {
				t.Fatalf("validating the normal form again = %+v, %v, want %+v", again, err, nf)
			}
		})
	}
}

// violation is where a refused document breaks the format.
type violation struct {
	rule  *string
	index *int
	field string
}

func at(rule string, index int, field string) violation { return violation{&rule, &index, field} }

func inDefault(field string) violation { return violation{new("default"), nil, field} }

func wantViolation(t *testing.T, nf *policy.Document, err error, want violation) {
	t.Helper()
	if nf != nil {
		t.Errorf("normal form = %+v, want none", *nf)
	}
	var invalid *policy.InvalidPolicyError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want an invalid-policy error", err)
	}
	got := violation{invalid.Rule, invalid.Index, invalid.Field}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("violation = %s, want %s", show(got), show(want))
	}
}

func show(v violation) string {
	r, i := "null", "null"
	if v.rule != nil {
		r = fmt.Sprintf("%q", *v.rule)
	}
	if v.index != nil {
		i = fmt.Sprint(*v.index)
	}
	return fmt.Sprintf("(%s, %s, %q)", r, i, v.field)
}

// inRule is a document with one rule r whose members are given.
func inRule(members string) string {
	return `{"rules": [{"name": "r", "paths": ["a"], ` + members + `}]}`
}

// afterLanding is a document of rules rules for after landing, r0, r1 and
// so on, each of the checks c0, c1 and so on.
func afterLanding(rules, checks int) string {
	var names, list []string
	for k := range checks {
		names = append(names, fmt.Sprintf(`"c%d"`, k))
	}
	for i := range rules {
		list = append(list, fmt.Sprintf(`{"name": "r%d", "checks": [%s]}`, i, strings.Join(names, ",")))
	}
	return `{"after_landing": [` + strings.Join(list, ",") + `]}`
}

// inAfterLanding is a document with one rule for after landing of the
// members.
func inAfterLanding(members string) string { return `{"after_landing": [{` + members + `}]}` }

func TestValidate_RefusesADocumentThatBreaksTheFormat(t *testing.T) {
	type row struct {
		name string
		raw  string
		want violation
	}
	rows := []row{
		{"not an object: list", `[]`, violation{field: "document"}},
		{"not an object: string", `"x"`, violation{field: "document"}},
		{"not an object: null", `null`, violation{field: "document"}},
		{"not JSON", `{"rules": [}`, violation{field: "document"}},
		{"rules an object", `{"rules": {}}`, violation{field: "rules"}},
		{"default a list", `{"default": []}`, inDefault("default")},
		{"rule without name", `{"rules": [{"paths": ["a"], "require": {}}]}`, violation{nil, new(0), "name"}},
		{"name not a string", `{"rules": [{"name": 7, "paths": ["a"], "require": {}}]}`, violation{nil, new(0), "name"}},
		{"name upper case", `{"rules": [{"name": "Docs", "paths": ["a"], "require": {}}]}`, at("Docs", 0, "name")},
		{"name of 64 characters", `{"rules": [{"name": "` + strings.Repeat("a", 64) + `", "paths": ["a"], "require": {}}]}`, at(strings.Repeat("a", 64), 0, "name")},
		{"name starting with -", `{"rules": [{"name": "-x", "paths": ["a"], "require": {}}]}`, at("-x", 0, "name")},
		{"name default", `{"rules": [{"name": "default", "paths": ["a"], "require": {}}]}`, at("default", 0, "name")},
		{"repeated name", `{"rules": [{"name": "docs", "paths": ["a"], "require": {}}, {"name": "docs", "paths": ["b"], "require": {}}]}`, at("docs", 1, "name")},
		{"no paths", `{"rules": [{"name": "r", "require": {}}]}`, at("r", 0, "paths")},
		{"empty paths", `{"rules": [{"name": "r", "paths": [], "require": {}}]}`, at("r", 0, "paths")},
		{"empty path glob", `{"rules": [{"name": "r", "paths": ["ok", ""], "require": {}}]}`, at("r", 0, "paths[1]")},
		{"absolute path glob", `{"rules": [{"name": "r", "paths": ["/abs"], "require": {}}]}`, at("r", 0, "paths[0]")},
		{"path glob of 256 characters", `{"rules": [{"name": "r", "paths": ["` + strings.Repeat("g", 256) + `"], "require": {}}]}`, at("r", 0, "paths[0]")},
		{"paths a string", `{"rules": [{"name": "r", "paths": "docs/**", "require": {}}]}`, at("r", 0, "paths")},
		{"path glob not a string", `{"rules": [{"name": "r", "paths": [3], "require": {}}]}`, at("r", 0, "paths[0]")},
		{"absolute exclude", inRule(`"exclude": ["/x"], "require": {}`), at("r", 0, "exclude[0]")},
		{"exclude a string", inRule(`"exclude": "x", "require": {}`), at("r", 0, "exclude")},
		{"empty targets", inRule(`"targets": [], "require": {}`), at("r", 0, "targets")},
		{"target with a space", inRule(`"targets": ["a b"], "require": {}`), at("r", 0, "targets[0]")},
		{"target with ..", inRule(`"targets": ["a..b"], "require": {}`), at("r", 0, "targets[0]")},
		{"target ending .lock", inRule(`"targets": ["x.lock"], "require": {}`), at("r", 0, "targets[0]")},
		{"target starting with -", inRule(`"targets": ["-x"], "require": {}`), at("r", 0, "targets[0]")},
		{"target with ?", inRule(`"targets": ["a?"], "require": {}`), at("r", 0, "targets[0]")},
		{"rule without require", inRule(`"exclude": []`), at("r", 0, "require")},
		{"require a list", inRule(`"require": []`), at("r", 0, "require")},
		{"rule not an object", `{"rules": ["docs"]}`, violation{nil, new(0), "rules[0]"}},
		{"after_landing an object", `{"after_landing": {}}`, violation{field: "after_landing"}},
		{"after_landing null", `{"after_landing": null}`, violation{field: "after_landing"}},
		{"21 rules for after landing", afterLanding(21, 1), violation{field: "after_landing"}},
		{"a rule for after landing that is no object", `{"after_landing": ["build"]}`, violation{nil, new(0), "after_landing[0]"}},
		{"a rule for after landing without name", inAfterLanding(`"checks": ["c"]`), violation{nil, new(0), "after_landing.name"}},
		{"a malformed name for after landing", inAfterLanding(`"name": "Build", "checks": ["c"]`), at("Build", 0, "after_landing.name")},
		{"a repeated name for after landing", `{"after_landing": [{"name": "b", "checks": ["c"]}, {"name": "b", "checks": ["c"]}]}`, at("b", 1, "after_landing.name")},
		{"no targets for after landing", inAfterLanding(`"name": "b", "targets": [], "checks": ["c"]`), at("b", 0, "after_landing.targets")},
		{"a target for after landing that is no glob", inAfterLanding(`"name": "b", "targets": ["main", "a..b"], "checks": ["c"]`), at("b", 0, "after_landing.targets[1]")},
		{"no checks member for after landing", inAfterLanding(`"name": "b"`), at("b", 0, "after_landing.checks")},
		{"no check for after landing", inAfterLanding(`"name": "b", "checks": []`), at("b", 0, "after_landing.checks")},
		{"21 checks for after landing", afterLanding(1, 21), at("r0", 0, "after_landing.checks")},
		{"a malformed check for after landing", inAfterLanding(`"name": "b", "checks": ["c", "No"]`), at("b", 0, "after_landing.checks[1]")},
		{"a repeated check for after landing", inAfterLanding(`"name": "b", "checks": ["c", "d", "c"]`), at("b", 0, "after_landing.checks[2]")},
		{"a pause that is no boolean", inAfterLanding(`"name": "b", "checks": ["c"], "pause": "yes"`), at("b", 0, "after_landing.pause")},
		{"a paused path that starts with /", inAfterLanding(`"name": "b", "checks": ["c"], "pause": true, "paths": ["a", "/b"]`), at("b", 0, "after_landing.paths[1]")},
		{"a paused path of 256 characters", inAfterLanding(`"name": "b", "checks": ["c"], "pause": true, "paths": ["` + strings.Repeat("é", 256) + `"]`), at("b", 0, "after_landing.paths[0]")},
		{"no paused paths", inAfterLanding(`"name": "b", "checks": ["c"], "pause": true, "paths": []`), at("b", 0, "after_landing.paths")},
		{"a paused exclude that is no list", inAfterLanding(`"name": "b", "checks": ["c"], "pause": true, "exclude": "a"`), at("b", 0, "after_landing.exclude")},
		{"an empty paused exclude entry", inAfterLanding(`"name": "b", "checks": ["c"], "pause": true, "exclude": [""]`), at("b", 0, "after_landing.exclude[0]")},
		{"paths without pause", inAfterLanding(`"name": "b", "checks": ["c"], "paths": ["a"]`), at("b", 0, "after_landing.paths")},
		{"exclude without pause", inAfterLanding(`"name": "b", "checks": ["c"], "pause": false, "exclude": ["a"]`), at("b", 0, "after_landing.exclude")},
		{"an unknown member for after landing", inAfterLanding(`"name": "b", "checks": ["c"], "require": {}`), at("b", 0, "after_landing.require")},
	}
	// Each requirement violation once inside a rule and once in default.
	requirements := []struct{ name, members, field string }{
		{"approvals -1", `"approvals": -1`, "approvals"},
		{"approvals 11", `"approvals": 11`, "approvals"},
		{"approvals 1.5", `"approvals": 1.5`, "approvals"},
		{"approvals a string", `"approvals": "1"`, "approvals"},
		{"empty approvers", `"approvers": []`, "approvers"},
		{"approver of a team", `"approvers": ["team:x"]`, "approvers[0]"},
		{"approver user: without a name", `"approvers": ["user:"]`, "approvers[0]"},
		{"approver not a string", `"approvers": [3]`, "approvers[0]"},
		{"approvers a string", `"approvers": "owner"`, "approvers"},
		{"check upper case", `"checks": ["Test"]`, "checks[0]"},
		{"empty check", `"checks": [""]`, "checks[0]"},
		{"check of 64 characters", `"checks": ["` + strings.Repeat("c", 64) + `"]`, "checks[0]"},
		{"checks a string", `"checks": "test"`, "checks"},
		{"fresh_checks a string", `"fresh_checks": "yes"`, "fresh_checks"},
		{"block a number", `"block": 1`, "block"},
		{"agents a string", `"agents": "rev"`, "agents"},
		{"agents an object", `"agents": {}`, "agents"},
		{"agents null", `"agents": null`, "agents"},
		{"eleven agents", `"agents": ` + agentList(11), "agents"},
		{"eleven agents, one of them not a string", `"agents": [3, "a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9", "a10"]`, "agents"},
		{"agent not a string", `"agents": ["rev", 3]`, "agents[1]"},
		{"agent nobody is before one not a string", `"agents": ["nobody", 3]`, "agents[1]"},
		{"agent named twice", `"agents": ["rev", "sec", "rev"]`, "agents[2]"},
		{"agent nobody is", `"agents": ["rev", "nobody"]`, "agents[1]"},
		{"agent that is a person", `"agents": ["dana"]`, "agents[0]"},
		{"agent that is not assigned", `"agents": ["loose"]`, "agents[0]"},
		{"agent assigned to another workspace only", `"agents": ["away"]`, "agents[0]"},
		{"agent in another letter case", `"agents": ["REV"]`, "agents[0]"},
		{"agent with the user: prefix", `"agents": ["user:rev"]`, "agents[0]"},
		{"fresh_agents a string", `"fresh_agents": "yes"`, "fresh_agents"},
		{"fresh_agents null", `"fresh_agents": null`, "fresh_agents"},
		{"obligations of another level", `"obligations": "met"`, "obligations"},
		{"obligations null", `"obligations": null`, "obligations"},
		{"obligations true", `"obligations": true`, "obligations"},
		{"approver that is an agent", `"approvers": ["owner", "user:rev"]`, "approvers[1]"},
		{"approver that is an agent of no workspace", `"approvers": ["user:loose"]`, "approvers[0]"},
	}
	for _, r := range requirements {
		rows = append(rows,
			row{"rule: " + r.name, inRule(`"require": {` + r.members + `}`), at("r", 0, "require."+r.field)},
			row{"default: " + r.name, `{"default": {` + r.members + `}}`, inDefault(r.field)})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			nf, err := validate(t, tc.raw)
			wantViolation(t, nf, err, tc.want)
		})
	}
}

func TestValidate_RefusesAnApproverWhoIsNoUser(t *testing.T) {
	billing := `{"rules": [{"name": "billing", "paths": ["billing/**"], "require": {"approvers": ["owner", "user:nobody"]}}]}`
	nf, err := validate(t, billing)
	wantViolation(t, nf, err, at("billing", 0, "require.approvers[1]"))

	nf, err = validate(t, `{"default": {"approvers": ["user:nobody"]}}`)
	wantViolation(t, nf, err, inDefault("approvers[0]"))

	for _, name := range []string{"dana", "blocked-bob"} {
		if _, err := validate(t, `{"default": {"approvers": ["user:`+name+`"]}}`); err != nil {
			t.Errorf("approver user:%s: %v", name, err)
		}
	}

	failure := errors.New("disk I/O error")
	nf, err = policy.Validate(context.Background(), []byte(billing), "api", knownUsers{err: failure})
	var invalid *policy.InvalidPolicyError
	if nf != nil || !errors.Is(err, failure) || errors.As(err, &invalid) {
		t.Fatalf("with a failing lookup: %v, %v; want the lookup's failure", nf, err)
	}
}

func TestValidate_FailsWhenAnAgentOrAnAssignmentCannotBeLookedUp(t *testing.T) {
	failure := errors.New("disk I/O error")
	failing := users
	failing.err = failure
	for name, raw := range map[string]string{
		"a required agent":            `{"rules": [{"name": "deploy", "paths": ["deploy/**"], "require": {"agents": ["rev"]}}]}`,
		"a required agent in default": `{"default": {"agents": ["rev"]}}`,
		"a required agent nobody is":  `{"default": {"agents": ["nobody"]}}`,
		"an approver named as a user": `{"default": {"approvers": ["user:dana"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			nf, err := policy.Validate(context.Background(), []byte(raw), "api", failing)
			var invalid *policy.InvalidPolicyError
			if nf != nil || !errors.Is(err, failure) || errors.As(err, &invalid) {
				t.Fatalf("= %v, %v; want the lookup's failure and no refusal of the document", nf, err)
			}
		})
	}
}

// rules is a document of n rules named r0 to r(n-1).
func rules(n int) string {
	list := make([]string, n)
	for i := range list {
		list[i] = fmt.Sprintf(`{"name": "r%d", "paths": ["a/**"], "require": {}}`, i)
	}
	return `{"rules": [` + strings.Join(list, ",") + `]}`
}

// padded is raw followed by white space up to size bytes.
func padded(raw string, size int) string { return raw + strings.Repeat(" ", size-len(raw)) }

func TestValidate_LimitsTheRuleCountAndTheSize(t *testing.T) {
	nf, err := validate(t, rules(200))
	if err != nil || len(nf.Rules) != 200 {
		t.Fatalf("200 rules: %v", err)
	}
	nf, err = validate(t, rules(201))
	wantViolation(t, nf, err, violation{field: "rules"})

	if _, err := validate(t, padded(inRule(`"require": {}`), 65536)); err != nil {
		t.Fatalf("65 536 bytes: %v", err)
	}
	nf, err = validate(t, padded(inRule(`"require": {}`), 65537))
	wantViolation(t, nf, err, violation{field: "document"})
	nf, err = validate(t, padded(rules(201), 65537))
	wantViolation(t, nf, err, violation{field: "document"})
}

func TestValidate_ReportsTheFirstViolation(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want violation
	}{
		{"default before the rules", `{"default": {"approvals": 11}, "rules": [{"name": "X", "paths": ["a"], "require": {}}]}`, inDefault("approvals")},
		{"rules in order", `{"rules": [{"name": "a", "paths": [], "require": {}}, {"name": "X", "paths": ["a"], "require": {}}]}`, at("a", 0, "paths")},
		{"name before paths", `{"rules": [{"name": "X", "paths": [], "require": {}}]}`, at("X", 0, "name")},
		{"exclude before require", inRule(`"exclude": ["/a"], "require": {"approvals": 11}`), at("r", 0, "exclude[0]")},
		{"approvers before checks", `{"default": {"checks": ["A"], "approvers": []}}`, inDefault("approvers")},
		{"block before agents", `{"default": {"agents": "rev", "block": 1}}`, inDefault("block")},
		{"agents before fresh_agents", `{"default": {"fresh_agents": 1, "agents": "rev"}}`, inDefault("agents")},
		{"the rules before those for after landing", `{"after_landing": [{"name": "X"}], "rules": [{"name": "a", "paths": [], "require": {}}]}`, at("a", 0, "paths")},
		{"targets before checks for after landing", inAfterLanding(`"name": "b", "checks": [], "targets": []`), at("b", 0, "after_landing.targets")},
		{"checks before an unknown member for after landing", inAfterLanding(`"name": "b", "checks": [], "a": 1`), at("b", 0, "after_landing.checks")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for range 20 {
				nf, err := validate(t, tc.raw)
				wantViolation(t, nf, err, tc.want)
			}
		})
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
