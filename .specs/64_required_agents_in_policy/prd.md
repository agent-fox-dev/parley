---
spec_id: "64"
spec_name: "required_agents_in_policy"
title: "Require the verdict of named agents in the landing policy"
status: "active"
created_at: "2026-11-28T18:17:49Z"
intent_hash: "edcfdc77840119745b60b29d05e783ab3dcf50abfd964e47cf8f360bc99d457d"
contract_hash:
  requirements.json: "cec7833d3afa5071296d19ebf3ee3ce831f8055f30ab767f94b22af6311d75dd"
  tasks.json: "a20458e9de2f9f76e3c5d29a78da37bbd9c855d507878b2b0cd8d544361ed9db"
schema_version: 3
source: "docs/prd/23_review_agents.md"
---

# Require the verdict of named agents in the landing policy

## Intent

A workspace owner can say in the landing policy that a part of the
repository needs the verdict of a named review agent, as distinct from a
person's approval. The hub counts an agent's verdict only where the policy
names that agent and never as a person's approval, so agent review is a
rule the hub enforces, not a convention between two tokens of one person.

## Goals

- A policy requirement lists the agents that must approve in
  `require.agents`; a document naming an agent that is not assigned to the
  workspace is refused with `400 invalid_policy`.
- Each requirement of a change shows the status of every agent its rule
  names, and is satisfied only when every one has approved the current
  version.
- An agent's verdict never counts toward `require.approvals`, and a
  person's never toward `require.agents`.
- With `require.fresh_agents`, only a verdict given on the current version
  counts; without it, a verdict carried to a patch-equivalent version
  counts as an approval does.
- A change is evaluated again when an agent it may wait for is assigned,
  unassigned or deleted.
- An override skips unsatisfied agents as it skips unmet approvals and
  checks.

## Non-goals

- Agent users and their tokens (package 62) and the assignment of an
  agent to a workspace (package 63).
- Telling an agent that a change waits for it: the event
  `parley.change.review_requested`, `GET /user/review-requests` and
  `parley change review-requests`. It is the next scope of PRD 23,
  package 65 `agent_review_requests`.
- Changing how `owner`, `member` and `user:<username>` count for people,
  and the rule that a credential which created a version cannot certify
  it.
- Timing a review out. As with checks, a requirement whose agent never
  answers stays `pending`.
- Changing the verdict routes. An agent gives, replaces and withdraws a
  verdict with the routes of package 28, unchanged.
- Changing `parley policy get|set|evaluate`, which pass the document
  through.
- The change to Nightshift that makes its reviewer give its verdict as an
  agent: a PRD of the `agent-fox-dev/nightshift` repository.

## Background

A policy requirement (`internal/policy/document.go`, `Require`) has
`approvals`, `approvers`, `checks`, `fresh_checks` and `block`. The
approver forms are `owner`, `member` and `user:<username>`.
`internal/policy/counting.go` counts a verdict when its user matches a
form and its credential created no version numbered at or below the
verdict's own. `Validate` returns the document's normal form, in which
every member of every requirement is present, and names the rule, its
index and the field of the first violation in `400 invalid_policy`. It
asks a `Users` port whether a `user:` entry names a user.

The landing of a change is computed by `policy.Evaluate`
(`internal/policy/evaluate.go`): one `Requirement` per rule the change's
files select, with `approvals` (`required`, `counted`, `approvers`),
`checks`, `block` and `satisfied`. The status is `blocked` for a block or
a structural cause, `pending` while a requirement is unsatisfied and
`ready` otherwise. The evidence of one requirement is asked of the
evidence source (`internal/policy/facts.go`), which reads the verdicts on
the version evaluated. A verdict is copied to a new version that is
patch-equivalent to the one it was given on, the copy marked with
`carried_from` (`internal/policy/carry.go`). Each verdict shows
`counts_for`, the rules it counts toward.

A change is evaluated again in the transaction of whatever may change its
landing: a new version, a verdict, a check result, a policy replacement,
which re-evaluates every draft and open change of the workspace
(`reevaluateWorkspace` in `internal/policy/reevaluate.go`). The override
rule (`land.PendingOverride`) lets an accepted override pass a landing
that is `pending` and never one that is `blocked`.

Package 62 gives users a `kind`; package 63 lets a workspace owner assign
an agent to a workspace, which gives it the level `member`. Nothing in the
policy tells an agent's verdict from a person's: an assigned agent's
approval is a verdict no approver form names, and counts for nothing.

## Requirements

### Required agents in the policy

- `require.agents` is a list of agent usernames, on a rule and on
  `default`. Absent means `[]`. At most 10 entries, no username twice.
- `require.fresh_agents` is a boolean, default `false`.
- Both members are part of the document's normal form: `GET …/policy`
  shows them on every requirement, and a document stored before this
  change reads with `agents: []` and `fresh_agents: false` at its
  unchanged revision.
- `PUT …/policy` refuses with `400 invalid_policy`, naming the rule, its
  index and the field: `require.agents` that is not a list or holds more
  than 10 entries (field `require.agents`); an entry that is not a
  string, is a duplicate, or names no agent assigned to the workspace at
  that moment (field `require.agents[i]`); `require.fresh_agents` that is
  not a boolean; and an entry `user:<username>` of `require.approvers`
  whose user is an agent (field `require.approvers[i]`). Nothing is
  stored.
- Usernames are checked when the document is written only. An agent that
  is later unassigned or deleted stays in the text.
- A workspace that never set a policy, and every task fork, has
  `agents: []`.

### Counting an agent's verdict

- An agent gives a verdict with `POST …/changes/:number/approvals`,
  unchanged. It has one verdict per version, replaces it with a new one
  and withdraws it with `DELETE …/approvals/:id`.
- Each requirement of a change gains
  `agents: [{"username", "status"}]`, one entry per agent the rule
  names, in the rule's order. `status` is `approved` or `rejected` after
  the agent's verdict on the current version, and `pending` when it has
  none.
- A verdict carried to the current version from a patch-equivalent one
  gives its status when `fresh_agents` is `false`. When it is `true`,
  only a verdict given on the current version does; a carried one leaves
  `pending`.
- An agent that is no longer assigned to the workspace, or was deleted,
  has status `pending` whatever verdicts it gave. An agent created later
  under the same username does not inherit them.
- A requirement is satisfied when, in addition to today's conditions,
  every entry of `agents` is `approved`.
- An agent's verdict is never part of `approvals.counted` and never
  keeps a requirement unsatisfied as a person's counted rejection does,
  except through its own entry in `agents`. A person's verdict never
  changes an entry of `agents`.
- The `counts_for` of an agent's verdict lists the rules whose `agents`
  entry for that agent takes its status from this verdict.
- `POST …/policy/evaluate` shows every named agent as `pending`.
- An override (LAND-FR-002) skips unsatisfied `agents` as it skips unmet
  approvals and checks, never a block, and is recorded as today.

### Re-evaluation

- Removing an assignment (`DELETE /workspaces/:slug/agents/:username`)
  does not change the policy document. Every `draft` and `open` change of
  the workspace is re-evaluated in the same transaction.
- Deleting an agent re-evaluates, in the transaction of the delete, every
  `draft` and `open` change of each workspace it was assigned to.
- Assigning an agent re-evaluates every `draft` and `open` change of the
  workspace in the same transaction.

### End-to-end flows

1. **A review.** A developer sets a policy whose rule `deploy` has
   `"agents": ["sec-review"]`. A contributor opens a change on `demo`
   that touches `deploy/`. Its landing is `pending` with
   `agents: [{"username": "sec-review", "status": "pending"}]`. The agent
   reads the diff with its token and posts `approve`. The landing is
   `ready` and `parley.change.ready` is written.
2. **A person cannot stand in, and a rebase.** The owner approves the
   same version with an API key. `approvals.counted` rises; the `agents`
   entry stays `pending` and the landing stays `pending`. After the
   agent's approval the hub restacks the change to a patch-equivalent
   version 2. With `fresh_agents` unset the carried verdict counts. With
   `fresh_agents: true` the agent is `pending` again.
3. **The reviewer is removed.** The owner removes the assignment. The
   change's landing is `pending` again with the agent `pending`, the
   policy document is unchanged, and the owner lands with an override.

## Design Decisions

1. **Required agents are a list of their own, `require.agents`** (owner's
   decision, PRD 23), not a form of `approvers`: a rule can then say "one
   person and the security agent", which one pooled count cannot. The
   entries are bare usernames because the list holds nothing else.
2. **A carried verdict counts unless the rule sets `fresh_agents`**
   (owner's decision), mirroring `fresh_checks`.
3. **An override skips unsatisfied agents** (owner's decision): one rule
   for approvals, checks and agents.
4. **An agent's verdict counts toward no approver form, and
   `user:<agent>` is refused.** It follows from decision 1: were it to
   count as `member`, assigning a reviewer would quietly satisfy rules
   written for people.
5. **An unassigned or deleted agent stays in the policy text and its
   requirement stays `pending`**, as a deleted `user:` approver does
   today. The owner sees it in the requirement and removes the name.
6. **Limit:** 10 agents per requirement.
7. **A `user:` entry stored before its username became an agent's counts
   nothing** (decided in this run). A person can be deleted and an agent
   created under the freed username; decision 4 must hold for the stored
   document too, so the counting rule excludes every verdict of an agent
   from every approver form, whatever the document says.
8. **An agent is matched by its user, not by the name on the verdict**
   (decided in this run). An entry of `require.agents` is resolved, at
   each evaluation, to the user of kind `agent` that has exactly that
   username and is assigned to the change's target workspace; only a
   verdict of that user gives the status. This is what keeps a later
   agent of the same username from inheriting verdicts.
9. **A requirement held back only by its agents leaves the landing
   `pending`, a `rejected` entry included** (decided in this run), as a
   person's counted rejection does today. `blocked` stays what no
   override passes: a block or a structural cause. Decision 3 then needs
   no change to the override rule.
10. **A first assignment re-evaluates the workspace's changes** (decided
    in this run, from PRD 23's "a request follows … an assignment"). An
    agent that was unassigned and is assigned again is still named by the
    policy, and its standing verdicts must count again at once.
11. **The candidate document of `POST …/policy/evaluate` is refused by
    the same rules as `PUT …/policy`** (decided from
    `internal/policy/handlers.go`, where both call `Validate`). A caller
    who may read the workspace may list its assignments, so the refusal
    tells nothing new.
12. **The new members are validated after the existing members of a
    requirement**, `agents` before `fresh_agents`; the agent check of a
    `user:` entry is made where that entry is checked today (decided in
    this run). The first violation is reported, as today.
13. **Landings stored before this package are not rewritten** (decided in
    this run). Their requirements show no `agents` member until the
    change is next evaluated; no rule named an agent when they were
    stored, so a reader takes an absent member as `[]`. Landed and
    abandoned changes keep the landing they closed with.
14. **`counts_for` of a carried copy of an agent's verdict under
    `fresh_agents` does not list the rule** (decided in this run): the
    entry does not take its status from it.

## Dependencies

- Package 27 `landing_policy` (active): the document, its validation, the
  requirement object, the evaluation and the re-evaluation of a
  workspace's changes, all of which this changes.
- Package 28 `approvals_and_checks` (active): the verdicts, their
  carrying and the evidence they give the evaluation, which gains the
  status per agent.
- Package 29 `auto_land_revert_and_path_limits` (active): the override,
  which passes a landing held back by agents because it is `pending`.
- Package 62 `agent_users_and_tokens` (active): the kind of a user.
- Package 63 `workspace_agent_assignment` (active): the assignments a
  document's usernames are checked against, and the three moments
  (assign, unassign, the agent's deletion) at which changes are
  re-evaluated.
- ADR 08: collaborators are registered on the instance while the hub is
  composed.

## Glossary

- **agent**: a user of kind `agent` (package 62).
- **assignment**: a workspace owner's grant that lets one agent read the
  workspace (package 63).
- **required agent**: an agent named in `require.agents` of a policy
  requirement.
- **carried verdict**: the copy of a verdict on a later version that is
  patch-equivalent to the one it was given on.
- **target workspace**: the workspace a change lands in; for a change
  from a task fork, the fork's parent.
