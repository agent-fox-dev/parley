// Package policy decides what may land by path. A workspace owner states
// once, as a document of ordered rules, what each part of the repository
// needs before a change touching it may land: nothing, named checks, a
// person's approval, the verdict of named agents, or a block. The package
// validates such a document and keeps it in one normal form, so that what
// is stored is always a document the evaluation can apply and a refused
// one names the rule and member to fix.
package policy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agent-fox-dev/parley/internal/identity"
	"github.com/agent-fox-dev/parley/internal/server"
	"github.com/agent-fox-dev/parley/internal/workspace"
)

// Require is what a rule, or the default, demands of a change: a number of
// approvals from the approvers, named checks (on the current version only
// when FreshChecks is set), the approval of every agent of Agents (given on
// the current version only when FreshAgents is set), a block, or that the
// change's due obligations are answered or confirmed (Obligations).
type Require struct {
	Approvals   int      `json:"approvals"`
	Approvers   []string `json:"approvers"`
	Checks      []string `json:"checks"`
	FreshChecks bool     `json:"fresh_checks"`
	Block       bool     `json:"block"`
	Agents      []string `json:"agents"`
	FreshAgents bool     `json:"fresh_agents"`
	// Obligations is ObligationsNone, ObligationsAnswered or
	// ObligationsConfirmed.
	Obligations string `json:"obligations"`
}

// What a requirement asks of the due obligations of a change: nothing, that
// none is open, or that none is open or only answered.
const (
	ObligationsNone      = "none"
	ObligationsAnswered  = "answered"
	ObligationsConfirmed = "confirmed"
)

// UnmarshalJSON reads a requirement of a stored document. A document stored
// before a requirement could name agents, or ask for obligations, has no
// such member; it is read as one that names none, so that it is answered in
// the normal form without being written again.
func (r *Require) UnmarshalJSON(raw []byte) error {
	type plain Require
	var p plain
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	if p.Agents == nil {
		p.Agents = []string{}
	}
	p.Obligations = cmp.Or(p.Obligations, ObligationsNone)
	*r = Require(p)
	return nil
}

// Rule is one rule of a policy document: the files its Paths match and its
// Exclude does not, on the target branches its Targets match (every branch
// when Targets is nil), are governed by Require.
type Rule struct {
	Name    string   `json:"name"`
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude"`
	Targets []string `json:"targets,omitempty"`
	Require Require  `json:"require"`
}

// AfterLandingRule is a rule for after landing: the branches its Targets
// match, or the workspace's default branch when Targets is nil, are good
// while every check of Checks, reported on their commits, passed. It
// selects no change and asks nothing of one. With Pause it holds back,
// while such a branch is broken, the changes into it that touch a file
// Paths select and Exclude does not.
type AfterLandingRule struct {
	Name    string   `json:"name"`
	Targets []string `json:"targets,omitempty"`
	Checks  []string `json:"checks"`
	Pause   bool     `json:"pause"`
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude"`
}

// UnmarshalJSON reads a stored rule, one stored before a rule could pause
// as one that does not.
func (r *AfterLandingRule) UnmarshalJSON(raw []byte) error {
	type plain AfterLandingRule
	p := plain{Paths: allPaths(), Exclude: []string{}}
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	*r = AfterLandingRule(p)
	return nil
}

// allPaths is the Paths of a rule for after landing that names none.
func allPaths() []string { return []string{"**"} }

// Matches reports whether the rule is about branch in a workspace whose
// default branch is defaultBranch.
func (r AfterLandingRule) Matches(branch, defaultBranch string) bool {
	if r.Targets == nil {
		return branch == defaultBranch
	}
	return workspace.MatchAnyBranchGlob(r.Targets, branch)
}

// Document is a policy document in its normal form: Default and
// AfterLanding always present, every requirement member filled, every
// Exclude a list, and Targets kept only where the author gave it. Its JSON
// encoding validates to an equal Document.
type Document struct {
	Default      Require            `json:"default"`
	Rules        []Rule             `json:"rules"`
	AfterLanding []AfterLandingRule `json:"after_landing"`
}

// UnmarshalJSON reads a stored document. One stored before a document could
// hold rules for after landing is read as one that holds none, so that it
// is answered in the normal form without being written again.
func (d *Document) UnmarshalJSON(raw []byte) error {
	type plain Document
	var p plain
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	if p.AfterLanding == nil {
		p.AfterLanding = []AfterLandingRule{}
	}
	*d = Document(p)
	return nil
}

// asksForObligations reports whether a requirement of the document depends
// on the obligations of a change.
func (d *Document) asksForObligations() bool {
	asks := func(r Require) bool {
		return r.Obligations == ObligationsAnswered || r.Obligations == ObligationsConfirmed
	}
	return asks(d.Default) || slices.ContainsFunc(d.Rules, func(r Rule) bool { return asks(r.Require) })
}

// NeverSet is the document of a workspace that never set a policy, revision
// 0, and of every task fork: no rules, and a default that requires nothing,
// so every change may land. Callers must not modify it.
var NeverSet = Document{
	Default:      Require{Approvers: []string{"owner"}, Checks: []string{}, Agents: []string{}, Obligations: ObligationsNone},
	Rules:        []Rule{},
	AfterLanding: []AfterLandingRule{},
}

// The limits of a document. The size is the byte length of the JSON text as
// sent, the only size a caller can know beforehand.
const (
	maxDocumentBytes = 65536
	maxRules         = 200
	maxGlobRunes     = 255
	maxApprovals     = 10
	maxAgents        = 10

	maxAfterLandingRules  = 20
	maxAfterLandingChecks = 20
)

var (
	ruleName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	checkName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
)

// defaultRule is the name the default requirement is reported under, and
// so a name no rule may take.
const defaultRule = "default"

// InvalidPolicyError is a document that breaks a rule of the format. It
// names the first violation only: Rule is the rule's name ("default" for
// the default requirement, nil for the document as a whole or a rule
// without a usable name), Index the rule's zero-based position in its list
// (nil outside a rule), and Field the member at fault, prefixed "require."
// inside a rule's requirement and "after_landing." inside a rule for after
// landing, which a rule of the other list may share its name and position
// with, and followed by "[i]" when one entry of a list is.
type InvalidPolicyError struct {
	Rule   *string
	Index  *int
	Field  string
	Reason string
}

func (e *InvalidPolicyError) Error() string {
	where := "document"
	switch {
	case e.Rule != nil && e.Index != nil:
		where = fmt.Sprintf("rule %q (index %d)", *e.Rule, *e.Index)
	case e.Rule != nil:
		where = fmt.Sprintf("rule %q", *e.Rule)
	case e.Index != nil:
		where = fmt.Sprintf("rule at index %d", *e.Index)
	}
	return fmt.Sprintf("invalid policy: %s, field %s: %s", where, e.Field, e.Reason)
}

// APIError is the error the REST API answers for e: 400 invalid_policy with
// details {rule, index, field}, absent ones written as null, so that a
// client finds the violation without parsing the message.
func (e *InvalidPolicyError) APIError() *server.Error {
	return server.NewError("invalid_policy", 400, e.Error()).WithDetails(struct {
		Rule  *string `json:"rule"`
		Index *int    `json:"index"`
		Field string  `json:"field"`
	}{e.Rule, e.Index, e.Field})
}

// Validate checks the JSON text raw against the format of a policy document
// and returns its normal form. A document that breaks the format is refused
// with an *InvalidPolicyError naming the first violation, in a fixed order:
// size, the types of rules and default, rule count, default, then each rule
// in document order, and last the rules for after landing. The agents a requirement names are checked against the
// assignments of the workspace slug, the one the document is for. A failure
// of a lookup of users or assignments is returned as it is.
func Validate(ctx context.Context, raw []byte, slug string, users Users) (*Document, error) {
	if len(raw) > maxDocumentBytes {
		return nil, invalid(nil, nil, "document", fmt.Sprintf("is longer than %d bytes", maxDocumentBytes))
	}
	top, ok := decodeObject(raw)
	if !ok {
		return nil, invalid(nil, nil, "document", "is not a JSON object")
	}
	var list []any
	if v, present := top["rules"]; present {
		if list, ok = v.([]any); !ok {
			return nil, invalid(nil, nil, "rules", "is not a list")
		}
	}
	var def map[string]any
	if v, present := top["default"]; present {
		if def, ok = v.(map[string]any); !ok {
			return nil, invalid(new(defaultRule), nil, "default", "is not an object")
		}
	}
	if len(list) > maxRules {
		return nil, invalid(nil, nil, "rules", fmt.Sprintf("holds more than %d rules", maxRules))
	}

	v := validator{ctx: ctx, users: users, workspace: slug}
	doc := &Document{Rules: make([]Rule, 0, len(list))}
	var err error
	if doc.Default, err = v.require(def, new(defaultRule), nil, ""); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(list))
	for i, item := range list {
		r, err := v.rule(item, i, seen)
		if err != nil {
			return nil, err
		}
		doc.Rules = append(doc.Rules, r)
	}
	if doc.AfterLanding, err = afterLandingRules(top); err != nil {
		return nil, err
	}
	return doc, nil
}

// afterLandingRules reads the rules for after landing of the document top,
// an empty list for one without them.
func afterLandingRules(top map[string]any) ([]AfterLandingRule, error) {
	const member = "after_landing"
	out := []AfterLandingRule{}
	v, present := top[member]
	if !present {
		return out, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, invalid(nil, nil, member, "is not a list")
	}
	if len(list) > maxAfterLandingRules {
		return nil, invalid(nil, nil, member, fmt.Sprintf("holds more than %d rules", maxAfterLandingRules))
	}
	seen := make(map[string]bool, len(list))
	for i, item := range list {
		r, err := afterLandingRule(item, i, seen)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// afterLandingRule checks the rule for after landing at index i, in the
// order name, targets, checks, pause, paths, exclude, members it does not
// know by name. Unlike a
// rule's, an unknown member is refused: one that seems to ask something of
// a change would be taken for a requirement. seen holds the names of the
// earlier rules and gets this one's.
func afterLandingRule(item any, i int, seen map[string]bool) (AfterLandingRule, error) {
	const prefix = "after_landing."
	obj, ok := item.(map[string]any)
	if !ok {
		return AfterLandingRule{}, invalid(nil, &i, entry("after_landing", i), "is not an object")
	}
	name, ok := obj["name"].(string)
	if !ok {
		return AfterLandingRule{}, invalid(nil, &i, prefix+"name", "is missing or not a string")
	}
	fail := func(field, reason string) (AfterLandingRule, error) {
		return AfterLandingRule{}, invalid(&name, &i, prefix+field, reason)
	}
	switch {
	case !ruleName.MatchString(name):
		return fail("name", "must match "+ruleName.String())
	case seen[name]:
		return fail("name", "an earlier rule for after landing has the same name")
	}
	seen[name] = true

	r := AfterLandingRule{Name: name}
	var field, reason string
	if r.Targets, field, reason = targets(obj); field != "" {
		return fail(field, reason)
	}
	checks, present, field, reason := stringList(obj, "checks")
	switch {
	case field != "":
		return fail(field, reason)
	case !present || len(checks) == 0:
		return fail("checks", "must name at least one check")
	case len(checks) > maxAfterLandingChecks:
		return fail("checks", fmt.Sprintf("holds more than %d checks", maxAfterLandingChecks))
	}
	for k, c := range checks {
		switch {
		case !checkName.MatchString(c):
			return fail(entry("checks", k), "must match "+checkName.String())
		case slices.Contains(checks[:k], c):
			return fail(entry("checks", k), "an earlier entry names the same check")
		}
	}
	r.Checks = checks
	if field, reason := pause(obj, &r); field != "" {
		return fail(field, reason)
	}
	for _, member := range slices.Sorted(maps.Keys(obj)) {
		if !slices.Contains([]string{"name", "targets", "checks", "pause", "paths", "exclude"}, member) {
			return fail(member, "is no member of a rule for after landing")
		}
	}
	return r, nil
}

// decodeObject decodes raw as one JSON object, numbers kept as written so
// that an integer is told apart from a fraction.
func decodeObject(raw []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	m, ok := v.(map[string]any)
	return m, ok
}

func invalid(rule *string, index *int, field, reason string) *InvalidPolicyError {
	return &InvalidPolicyError{Rule: rule, Index: index, Field: field, Reason: reason}
}

// validator holds what checking a requirement needs beyond the document.
type validator struct {
	ctx   context.Context
	users Users
	// workspace is the slug of the workspace the document is for.
	workspace string
}

// rule checks the rule at index i, in the order name, paths, exclude,
// targets, require. seen holds the names of the earlier rules and gets this
// one's.
func (v validator) rule(item any, i int, seen map[string]bool) (Rule, error) {
	obj, ok := item.(map[string]any)
	if !ok {
		return Rule{}, invalid(nil, &i, fmt.Sprintf("rules[%d]", i), "is not an object")
	}
	name, ok := obj["name"].(string)
	if !ok {
		return Rule{}, invalid(nil, &i, "name", "is missing or not a string")
	}
	fail := func(field, reason string) (Rule, error) {
		return Rule{}, invalid(&name, &i, field, reason)
	}
	switch {
	case !ruleName.MatchString(name):
		return fail("name", "must match "+ruleName.String())
	case name == defaultRule:
		return fail("name", `"default" is the name of the default requirement`)
	case seen[name]:
		return fail("name", "an earlier rule has the same name")
	}
	seen[name] = true

	r := Rule{Name: name}
	var field, reason string
	if r.Paths, field, reason = globs(obj, "paths", true); field != "" {
		return fail(field, reason)
	}
	if r.Exclude, field, reason = globs(obj, "exclude", false); field != "" {
		return fail(field, reason)
	}
	if r.Exclude == nil {
		r.Exclude = []string{}
	}
	if r.Targets, field, reason = targets(obj); field != "" {
		return fail(field, reason)
	}
	req, present := obj["require"]
	reqObj, ok := req.(map[string]any)
	if !present || !ok {
		return fail("require", "is missing or not an object")
	}
	var err error
	if r.Require, err = v.require(reqObj, &name, &i, "require."); err != nil {
		return Rule{}, err
	}
	return r, nil
}

// pause reads what a rule for after landing holds back into r. Paths and
// exclude mean nothing without pause, so they are refused then, but for
// the defaults, with which a stored document is written.
func pause(obj map[string]any, r *AfterLandingRule) (field, reason string) {
	if v, present := obj["pause"]; present {
		on, ok := v.(bool)
		if !ok {
			return "pause", "is not a boolean"
		}
		r.Pause = on
	}
	_, given := obj["paths"]
	if r.Paths, field, reason = globs(obj, "paths", given); field != "" {
		return field, reason
	}
	if !given {
		r.Paths = allPaths()
	}
	if r.Exclude, field, reason = globs(obj, "exclude", false); field != "" {
		return field, reason
	}
	switch {
	case r.Exclude == nil:
		r.Exclude = []string{}
	case r.Pause:
	case len(r.Exclude) > 0:
		return "exclude", "has no effect without pause"
	}
	if !r.Pause && !slices.Equal(r.Paths, allPaths()) {
		return "paths", "has no effect without pause"
	}
	return "", ""
}

// globs reads the path-glob list member of obj: each entry 1 to 255
// characters, not starting with /. An absent member is nil, or a violation
// when required. A violation is returned as its field and reason.
func globs(obj map[string]any, member string, required bool) ([]string, string, string) {
	entries, present, field, reason := stringList(obj, member)
	switch {
	case field != "":
		return nil, field, reason
	case !present && required:
		return nil, member, "is missing"
	case present && required && len(entries) == 0:
		return nil, member, "is empty"
	}
	for i, g := range entries {
		if fault := GlobFault(g); fault != "" {
			return nil, entry(member, i), fault
		}
	}
	return entries, "", ""
}

// GlobFault is what is wrong with the path glob g, "" for nothing.
func GlobFault(g string) string {
	if n := utf8.RuneCountInString(g); n < 1 || n > maxGlobRunes || strings.HasPrefix(g, "/") {
		return fmt.Sprintf("must be 1 to %d characters and not start with /", maxGlobRunes)
	}
	return ""
}

// targets reads the branch globs of a rule, checked by the hub's one
// validator of branch globs so that a target means what a protected branch
// glob means.
func targets(obj map[string]any) ([]string, string, string) {
	entries, present, field, reason := stringList(obj, "targets")
	switch {
	case field != "":
		return nil, field, reason
	case !present:
		return nil, "", ""
	case len(entries) == 0:
		return nil, "targets", "is empty"
	}
	for i, g := range entries {
		if err := workspace.ValidateBranchGlob(g); err != nil {
			return nil, entry("targets", i), err.Error()
		}
	}
	return entries, "", ""
}

// stringList reads member of obj as a list of strings; present is false when
// the member is absent. A member that is not a list, or an entry that is not
// a string, is returned as a violation.
func stringList(obj map[string]any, member string) (entries []string, present bool, field, reason string) {
	v, present := obj[member]
	if !present {
		return nil, false, "", ""
	}
	list, ok := v.([]any)
	if !ok {
		return nil, true, member, "is not a list"
	}
	entries = make([]string, len(list))
	for i, item := range list {
		if entries[i], ok = item.(string); !ok {
			return nil, true, entry(member, i), "is not a string"
		}
	}
	return entries, true, "", ""
}

func entry(member string, i int) string { return fmt.Sprintf("%s[%d]", member, i) }

// require checks a requirement, the default (obj nil when absent) or a
// rule's, in the order approvals, approvers, checks, fresh_checks, block,
// agents, fresh_agents, obligations; prefix is put before each field it names.
func (v validator) require(obj map[string]any, rule *string, index *int, prefix string) (Require, error) {
	fail := func(field, reason string) (Require, error) {
		return Require{}, invalid(rule, index, prefix+field, reason)
	}
	r := Require{Approvers: []string{"owner"}, Checks: []string{}, Agents: []string{}, Obligations: ObligationsNone}

	if raw, present := obj["approvals"]; present {
		n, ok := raw.(json.Number)
		count, err := strconv.Atoi(string(n))
		if !ok || err != nil || count < 0 || count > maxApprovals {
			return fail("approvals", fmt.Sprintf("must be an integer from 0 to %d", maxApprovals))
		}
		r.Approvals = count
	}

	approvers, present, field, reason := stringList(obj, "approvers")
	switch {
	case field != "":
		return fail(field, reason)
	case present && len(approvers) == 0:
		return fail("approvers", "is empty")
	case present:
		r.Approvers = approvers
	}
	for i, a := range approvers {
		ok, err := v.approver(a)
		if err != nil {
			return Require{}, err
		}
		if !ok {
			return fail(entry("approvers", i), `must be "owner", "member" or "user:" followed by the username of an existing user that is no agent; an agent is named in agents`)
		}
	}

	checks, _, field, reason := stringList(obj, "checks")
	if field != "" {
		return fail(field, reason)
	}
	for i, c := range checks {
		if !checkName.MatchString(c) {
			return fail(entry("checks", i), "must match "+checkName.String())
		}
	}
	if checks != nil {
		r.Checks = checks
	}

	flag := func(member string, to *bool) bool {
		raw, present := obj[member]
		if !present {
			return true
		}
		b, ok := raw.(bool)
		*to = b
		return ok
	}
	for _, f := range []struct {
		member string
		to     *bool
	}{{"fresh_checks", &r.FreshChecks}, {"block", &r.Block}} {
		if !flag(f.member, f.to) {
			return fail(f.member, "is not a boolean")
		}
	}

	// agents is a list of at most maxAgents distinct usernames, each exactly
	// that of an agent assigned to the document's workspace when the
	// document is validated, so that a policy never waits for a reviewer
	// that cannot read the change. An empty list is valid. A list that is
	// too long is refused for that before its entries are looked at.
	if list, ok := obj["agents"].([]any); ok && len(list) > maxAgents {
		return fail("agents", fmt.Sprintf("holds more than %d agents", maxAgents))
	}
	agents, _, field, reason := stringList(obj, "agents")
	if field != "" {
		return fail(field, reason)
	}
	for i, name := range agents {
		if slices.Contains(agents[:i], name) {
			return fail(entry("agents", i), "an earlier entry names the same agent")
		}
		assigned, err := v.users.AssignedAgent(v.ctx, v.workspace, name)
		if err != nil {
			return Require{}, fmt.Errorf("look up the agent %q of %s: %w", name, v.workspace, err)
		}
		if !assigned {
			return fail(entry("agents", i), "must be the username of an agent assigned to the workspace")
		}
	}
	if agents != nil {
		r.Agents = agents
	}
	if !flag("fresh_agents", &r.FreshAgents) {
		return fail("fresh_agents", "is not a boolean")
	}
	if raw, present := obj["obligations"]; present {
		level, _ := raw.(string)
		if !slices.Contains([]string{ObligationsNone, ObligationsAnswered, ObligationsConfirmed}, level) {
			return fail("obligations", fmt.Sprintf("must be %q, %q or %q", ObligationsNone, ObligationsAnswered, ObligationsConfirmed))
		}
		r.Obligations = level
	}
	return r, nil
}

// approver reports whether a is an approver the format knows. A user entry
// is valid when the username exists, whatever the user's status, since a
// later change of status does not make the text wrong, and is not an
// agent's: an agent's verdict counts only where agents names it, never as a
// person's approval.
func (v validator) approver(a string) (bool, error) {
	switch a {
	case "owner", "member":
		return true, nil
	}
	username, ok := strings.CutPrefix(a, "user:")
	if !ok || username == "" {
		return false, nil
	}
	kind, err := v.users.UserKind(v.ctx, username)
	if err != nil {
		return false, fmt.Errorf("look up approver %q: %w", username, err)
	}
	return kind != "" && kind != identity.KindAgent, nil
}
