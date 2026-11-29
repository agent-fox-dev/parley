# Errata: 64_required_agents_in_policy

Where the implementation of package 64
(`.specs/64_required_agents_in_policy`) differs from what the package
says, or decides what it leaves open.

## A field of `default` has no `require.` prefix

The package names the field of a refused document `require.agents`,
`require.agents[i]`, `require.fresh_agents` and `require.approvers[i]`, for
a rule and for `default` alike. The validator reports every field of
`default` without the prefix, since `default` is the requirement itself and
has no `require` member (`approvals`, `approvers[0]`), and the new fields
follow it: in a rule `require.agents`, `require.agents[i]`,
`require.fresh_agents`, in `default` `agents`, `agents[i]`, `fresh_agents`.
Test: `TestValidate_RefusesADocumentThatBreaksTheFormat`, whose rows run
once in a rule and once in `default`.

## The agents of a document are looked up before its write transaction

"At that moment" of the check that a username names an assigned agent is
the moment the document is validated, which `PUT …/policy` does before its
write transaction, as it looks up the users of `user:` entries. An agent
unassigned between the validation and the commit is in the stored text as
one unassigned later is: its entry is `pending`.

## A candidate document on a task fork can name no agent

`POST …/policy/evaluate` validates its candidate against the workspace of
the route. A task fork has no assignments of its own, so on a fork every
entry of `agents` in a candidate is refused (`agents[i]`).

## The verdict of a deleted agent is counted by its stored username

Whether a verdict is an agent's is read from the user's record when the
verdict is counted; the verdict stores the user's id and username, not its
kind. A verdict whose user was deleted is counted as before this package,
by the username stored on it. So the verdict of an agent that was deleted
would count toward a `user:<name>` entry of that same username, were such
an entry in the stored document (which needs a person of that name when the
document was written, deleted since, and an agent created under the freed
name, which approved and was deleted in turn). The package asks that no
verdict of an agent ever counts toward an approver form. Closing the gap
needs the kind stored on the verdict, or the verdicts of a deleted agent
removed with it; neither is in the package, and it is tracked as an issue.

## How the exclusion of agents from the approver forms is shown

An agent cannot be a member of an org, so no agent is ever matched by the
form `member` through the hub's routes; the same holds for `owner`. The
route-level test shows the exclusion through a `user:` entry stored before
its username became an agent's, and the forms `owner` and `member` are
covered where the counting rule is tested directly, with a verdict marked
as an agent's. Tests: `TestAgents_AgentsAndPeopleCountApart`,
`TestCounts_MatchesTheOwnerTheOrganizationsMembersAndExactUsernames`.

## The preview is shown to ignore evidence with a stub

The package's check of `POST …/policy/evaluate` has the agent approve an
open change first. The test world of that route replaces the evidence
source with a stub, which approves every agent of the change; the row shows
that the preview answers `pending` all the same. Test: `TestEvaluatePolicy`.

## The override needed no change

A landing held back only by its agents is `pending`, and the override rule
passes every pending landing; `land.PendingOverride` is unchanged. Its test
could therefore not fail first. Test:
`TestPolicy_AnOverrideLandsAChangeThatWaitsForAnAgentAndNeverABlockedOne`.

## The automatic lander reads an agent's manager

Not asked by the package, and left to it by package 62: the automatic
lander lands as the user who set `auto_land`, if that user may still act.
For an agent it now also reads the manager: an agent whose manager is
blocked or gone may not act, as authentication refuses its tokens
(`landUsers.User`, `internal/hub/landrules.go`). The status of an agent's
entry in `agents` does not follow a block: a stored verdict keeps its
status while the agent or its manager is blocked, as a blocked person's
stored approval keeps counting, and no block evaluates a change again.
Test: `TestAutoLand_ClearsTheFlagWhenTheSetterMayNoLongerLand`.

## The creator rule does not apply to a required agent

A person's approval does not count when its credential created the version
or an earlier one. The status of a required agent is taken from the agent's
verdict without that rule. It cannot be met: an agent's token holds only
`workspaces:read`, `git:read`, `changes:read`, `audit:read`,
`sessions:read` and `changes:approve` (`agentScopes`,
`internal/identity/scope.go`), none of which pushes, commits, opens a
change or creates a fork, so no agent creates a version it could then
approve.
