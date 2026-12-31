---
spec_id: "75"
spec_name: "change_obligations"
title: "Record what a change must account for before it lands"
status: "active"
created_at: "2026-12-31T19:50:44Z"
intent_hash: "d2d9754f3e5692e3ef6de2eb56c368d82d78a77e7cec175fa2a93fa945f7cfef"
contract_hash:
  requirements.json: "9767fc50901611b5f0ce3143fe36fb63e3e531767ce7dc52ac72d62aae854d43"
  tasks.json: "052a911cb970d5e553587da068f6b5fbeb6667d64f5e12402dc45e29c7a2b0a1"
schema_version: 3
source: "docs/prd/30_obligations.md"
---

# Record what a change must account for before it lands

## Intent

Two changes can merge cleanly and still be wrong together: one renames a
setting, the other adds a use of the old name. Whoever notices, a review
agent, a runner or a person, can write that down on the change it concerns
as an **obligation**: what the other change did, and what this one has to do
about it. The author's agent reads an instruction it can act on instead of a
failed check, answers it, and the policy decides whether the answer is
enough or has to be confirmed.

## Goals

- An obligation on a change names the change it comes from, an instruction
  and the paths concerned.
- An obligation that comes from a change still in flight becomes due only
  when that change has landed, so whichever of two changes lands first is
  free and the other one has to follow.
- The author answers each obligation once, with what was done. The reporter
  or an owner confirms the answer or dismisses the obligation.
- A policy rule says whether due obligations hold a change back until they
  are answered, until they are confirmed, or not at all.
- An obligation that waits is in `next` and in the inbox of the one who has
  to act.

## Non-goals

- The hub finding obligations. It runs no model and no build. PRD 22 describes
  a detector in the hub, which can report its findings here.
- Changing or withdrawing PRD 22.
- Obligations between workspaces.
- Ordering changes. `depends_on` is that.
- A discussion on an obligation: it has one instruction, one answer and one
  decision.
- Obligations on landed changes. What landed first owes nothing.

## Background

Awareness (PRD §9) tells two agents that they touch the same files and never
holds a change back. Checks say `passed` or `failed` on a version, with a
summary of 2,000 characters. Neither fits "change 12 renamed
`retry_limit`; use `retries.max` in `cmd/run.go`": the overlap does not say
what to do, and a check has to be reported again by whoever failed it, on
every version, before the author can move on.

PRD 22 proposes that the hub finds such pairs by the names of declarations
and reports the check `parley.references`. It has no package yet. What it
leaves open is what happens after the finding: who says that a risk was
handled, and whether that is believed. This PRD defines that, for any
reporter.

The rule that a credential which created a version cannot certify it
(`internal/policy/counting.go`) keeps an agent from approving its own work.
The same must hold here: an author can say that an obligation is met, and
that is not a confirmation.

## Requirements

### Reporting

- `PUT /workspaces/:slug/changes/:number/obligations/:key` (scope
  `changes:approve`) records an obligation on a draft or open change and
  answers it, `201` when it is new and `200` otherwise. The body is
  `{"instruction", "from"?, "paths"?, "reopen"?}`: `instruction` of 1 to 2,000
  characters, `from` the number of another change of the workspace, `paths` up
  to 50 globs.
- `:key` has the form of a check name and is unique on the change. A key that
  starts with `parley.` is kept for the hub and refused with
  `400 invalid_request`.
- The caller owns the workspace or is an agent assigned to it; anyone else is
  `403 forbidden`.
- The object is
  `{"change", "key", "instruction", "from", "paths", "state", "due", "reported_by", "answer", "decision", "created_at", "updated_at"}`,
  with `state` one of `open`, `answered`, `confirmed` and `dismissed`.
- The same reporter may report a key again. With the same content nothing
  changes. With other content, or with `reopen` `true`, the obligation is
  `open` again without its answer and decision. A key of another reporter is
  `409 obligation_exists`.
- `from` that names the change itself, no change of the workspace, or an
  abandoned one is `400 invalid_request`. A closed change is
  `409 change_closed`, an archived workspace `409 workspace_archived`. A
  change with 50 obligations that are not dismissed takes no new one:
  `409 too_many_obligations`.

### When an obligation is due

- An obligation without `from` is due at once. One with `from` is due when
  that change has landed, and `due` is `false` before.
- When the source change lands, every obligation from it on a draft or open
  change becomes due, and the landings of those changes are evaluated again.
- When the source change is abandoned, its obligations that are not decided
  are `dismissed` by the hub with the reason `source_abandoned`. When it is
  restored, those are `open` again, or `answered` where they had an answer.
- An obligation that is not due may be answered, confirmed and dismissed
  already.

### Answering and deciding

- `POST …/obligations/:key/answer` with `{"comment"}` of 1 to 2,000 characters
  (scope `changes:write`) moves it to `answered`. The caller is one who may
  edit the change. It records the current version. An `open` or `answered`
  obligation takes an answer; a later one replaces the earlier.
- `POST …/obligations/:key/confirm` (scope `changes:approve`) moves an
  `answered` one to `confirmed`; any other state is
  `409 obligation_not_answered`.
- `POST …/obligations/:key/dismiss` with `{"reason"}` of 1 to 2,000 characters
  (scope `changes:approve`) moves an `open` or `answered` one to `dismissed`;
  a decided one is `409 obligation_decided`.
- Confirming and dismissing is for the reporter and for the workspace's
  owner. A credential that created the change's current version or an earlier
  one is `403 forbidden`: who wrote the code does not decide that it is
  enough.
- An unknown key is `404 obligation_not_found`.

### New versions

- A version with other content moves a `confirmed` obligation back to
  `answered`, since the confirmation was of other code. `open`, `answered`
  and `dismissed` stay.
- A patch-equivalent version changes nothing.

### Landing

- `require` gains `obligations`, one of `none` (when absent), `answered` and
  `confirmed`. Any other value is `400 invalid_policy`.
- A requirement with `answered` is satisfied only when no due obligation of
  the change is `open`; with `confirmed`, when none is `open` or `answered`.
  Every obligation of the change counts, whatever its paths and its reporter.
- The requirement gains
  `"obligations": {"level", "outstanding": [{"key", "state", "from"}]}`, the
  due obligations that hold it back, ordered by key.
- A change held back only by obligations is `pending`, and an override passes
  it.
- Every write that changes an obligation evaluates the landing again in its
  transaction.

### Reading and following

- `GET …/changes/:number/obligations` (scope `changes:read`) lists them by
  key in the list envelope, with the filters `state` and `due`.
- `parley.change.obligation` is written whenever an obligation is reported,
  changes its state or becomes due, with the metadata
  `{"number", "ref", "version", "key", "state", "due", "from"}`. The text of
  the instruction is not in it.
- A token bound to a task fork lists and answers the obligations of the
  changes from its fork, and reaches none of the other routes.

### The next move and the inbox

- An obligation in `outstanding` that is `open` is the reason
  `{"kind": "obligation", "who": "author", "key", "from", "rules"}`. One that is
  `answered` and has to be confirmed is
  `{"kind": "obligation_confirm", "who", "key", "reporter", "rules"}`, with
  `who` `reviewer` when the reporter is an agent and `person` otherwise.
- `obligation_confirm` is addressed to the reporter, with the role
  `reporter`, and to the workspace's owner, as `owner`, when `who` is
  `person`.

### CLI

- `parley obligation list | report | answer | confirm | dismiss`, each with
  `<slug> <number>` and, but for `list`, `<key>`. `report` takes
  `--instruction`, `--from`, `--path` (repeatable) and `--reopen`; `answer`
  takes `--comment`; `dismiss` takes `--reason`; `list` takes `--state` and
  `--due`. A missing required flag is exit code 2 with no request.
- `parley mcp` serves the group in the default selection.

### End-to-end flows

1. **The second one follows.** A review agent sees that change 12 renames a
   setting that change 13 starts to use. It reports an obligation on each,
   from the other. Change 12 lands first. The one on 13 is due, and
   `parley inbox` of 13's agent shows it. The agent changes the name, pushes
   and answers. The rule asks for `confirmed`; the review agent confirms, and
   change 13 is `ready`.
2. **It does not apply.** The owner dismisses an obligation with a reason,
   and the change is `ready`.

## Design Decisions

1. **An object with a life of its own, not a check.** A check is a result that
   its runner has to repeat on each version. An obligation outlives versions,
   and two parties move it.
2. **Due when the source lands.** The reporter need not guess which change
   lands first: it reports both directions.
3. **Two levels in the policy.** `answered` trusts the author and leaves a
   record; `confirmed` keeps to the rule that nobody certifies their own code.
4. **Every reporter counts.** The owner decides who may report, by assigning
   agents. A list of reporters in the policy can follow. *Provisional.*
5. **Reporting needs `changes:approve`.** It is a judgement about a change, and
   an agent's token can hold that scope. A runner that reports obligations
   needs a token with it.
6. **A confirmation ends with new content, an answer does not.** The first is
   about the code, the second tells what the author intends; its reporter can
   reopen it.
7. **PRD 22 is one reporter among others.** Its risks can be recorded here
   under the key prefix `parley.`, which would replace its check
   `parley.references`. *Provisional*: it is decided when PRD 22 gets its
   package.

## Dependencies

- Package 71 `next_move` (active, not implemented): the reasons and the inbox.
- Packages 27 `landing_policy`, 28 `approvals_and_checks` and 64
  `required_agents_in_policy` (active, implemented): the requirement and its
  evaluation.
- Package 63 `workspace_agent_assignment` (active, implemented): the agents
  who may report.
- Packages 22 `change_opening_and_versions` and 23
  `change_lifecycle_and_mergeability` (active, implemented): versions,
  abandon and restore.
- Package 25 `optimistic_landing` (active, implemented): the step after a
  land.
- Package 08 `workspace_bound_tokens` (active, implemented): the routes a
  fork's token reaches.
- Package 14 `workspace_archive_reclone_delete` (active, implemented): the
  removal with a workspace.
- Packages 09 `cli_foundation` and 57 `cli_mcp_server` (active,
  implemented): the commands and the tools.

## Glossary

- **Obligation** — something a change has to account for before it lands.
- **Source** — the change an obligation comes from, `from`.
- **Due** — said of an obligation without a source, or whose source landed.
- **Outstanding** — due, and not yet in the state the rule asks for.
