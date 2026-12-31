---
spec_id: "76"
spec_name: "reviewer_provenance"
title: "Record which reviewer gave a verdict, and what became of it"
status: "active"
created_at: "2026-12-31T19:50:44Z"
intent_hash: "cd1c959777cc38290bdf6ff21f9c0d2d5e21b6267079ec8b4e0226b73fb8aca7"
contract_hash:
  requirements.json: "3057041c404385323501c26d742844b995c8fb3bbc778be2bd54a89eef6fd72d"
  tasks.json: "6bcb62fd82a51aabd2a9ed0caa25aec5371b7a9060c589799542d3e398c3f2b2"
schema_version: 3
source: "docs/prd/31_reviewer_provenance.md"
---

# Record which reviewer gave a verdict, and what became of it

## Intent

A verdict of a review agent says who gave it, but not which configuration and
which model of that agent. An agent changes its instructions and its model
without changing its name, so nobody can tell whether the reviewer that let a
fault through last week is the one that reviews today. The hub stores what
the agent says about itself with each verdict, and works out from what
happened to the change whether the verdict held. Reviewers can then be
compared, and an agent outside the hub can learn from the verdicts that were
overruled.

## Goals

- A verdict of an agent can carry its configuration, its model and a link to
  its run.
- For every verdict of an agent the hub answers an outcome, derived from what
  it stores about the change.
- A reader of a workspace lists the agents' verdicts with their outcomes, and
  the counts per agent, configuration and model.
- Nothing about what lands changes.

## Non-goals

- Checking what the agent says about itself. The hub cannot see the agent's
  model.
- Counting or refusing a verdict by its configuration or its model.
- A score. The hub answers counts, not a judgement of quality.
- Learning in the hub. An agent reads its overruled verdicts and changes its
  own configuration, in a repository of its own.
- Outcomes of people's verdicts.
- Keeping verdicts that were replaced or withdrawn.

## Background

A verdict stores the user, the credential, the comment and the version
(`internal/policy/review_schema.go`). `GET …/changes/:number/approvals` lists
the verdicts of one version. To compare two configurations of a reviewer one
has to read every change of the workspace, and what the agent's configuration
was at that time is known only outside the hub.

What happened afterwards is stored: which version landed, with which
override and reason, whether a landed change was reverted, and what people
decided on the same version.

## Requirements

### What a verdict says about its reviewer

- `POST …/changes/:number/approvals` takes `reviewer`, optional, an object
  with at least one of `config` (1 to 200 characters, for example a commit of
  the agent's configuration), `model` (1 to 100 characters) and `url` (an
  absolute http or https URL of up to 2,048 characters). `config` and `model`
  are one line. Any other member, a wrong type or an empty object is
  `400 invalid_request`, and no verdict is stored.
- Only an agent may send it; from any other user it is `400 invalid_request`.
- The approval object gains `reviewer`, with the three members, `null` where
  one was not given, and `null` as a whole where none was or the verdict is a
  person's. A verdict carried to a patch-equivalent version keeps it.
- The metadata of the verdict events gains `reviewer`.

### What became of a verdict

- Every verdict an agent gave has an `outcome`. A verdict *covers* the version
  it was given on and every version that is patch-equivalent to it. The first
  line that applies decides:

  | Verdict | Outcome | When |
  |---|---|---|
  | `approve` | `reverted` | a covered version landed, and a change that reverts it landed |
  | `approve` | `overruled` | a person's `reject` stands on a covered version |
  | `approve` | `upheld` | a covered version landed |
  | `reject` | `overruled` | a covered version landed |
  | `reject` | `upheld` | a later version with other content exists, or the change was abandoned |
  | `needs_person` | `answered` | a person's approval answers its question |
  | `needs_person` | `upheld` | a person's `reject` stands on a covered version |
  | `needs_person` | `overruled` | a covered version landed |
  | any | `superseded` | a later version with other content exists, or the change was abandoned |
  | any | `open` | otherwise |

- An `overruled` verdict has `overruled_by`, else `null`:
  `{"kind": "override", "by", "reason"}` when the version landed with an
  override; `{"kind": "policy", "by": null, "reason": null}` when it landed
  without one, since no rule asked for that agent; and
  `{"kind": "rejection", "by", "reason"}` with the comment of the person's
  verdict.
- The outcome is derived when it is read and is not stored.

### Reading the verdicts

- `GET /workspaces/:slug/verdicts` (scope `changes:read`, read access) lists the
  verdicts the agents gave in the workspace, newest first, in the list
  envelope. A carried copy is not an entry of its own. An entry is
  `{"id", "change", "ref", "version", "agent", "verdict", "question", "comment", "reviewer", "outcome", "overruled_by", "created_at"}`.
- Filters: `agent` (a username), `verdict`, `outcome`, `config`, `model`, all
  exact, and `since` (an RFC 3339 time). `verdict` and `outcome` are
  repeatable. An unknown value or a malformed time is `400 invalid_request`.
- `GET /workspaces/:slug/review-stats` (the same scope and access) answers, in the
  list envelope, one entry per agent, `config` and `model` that has a verdict:
  `{"agent", "config", "model", "verdicts": {"approve", "reject", "needs_person"}, "outcomes": {"upheld", "overruled", "reverted", "answered", "superseded", "open"}, "first_at", "last_at"}`,
  ordered by agent, then `last_at` descending. It takes `agent` and `since`.
  The sum of `verdicts` equals the sum of `outcomes`.
- A verdict of an agent that was deleted or is no longer assigned stays in
  both, under the username stored with it.
- A task fork has no changes and answers empty lists. A token bound to a task
  fork does not reach the routes on the parent.

### CLI

- `parley change approve`, `reject` and `escalate` take `--reviewer-config`,
  `--reviewer-model` and `--reviewer-url`.
- `parley change verdicts <slug>` with `--agent`, `--verdict`, `--outcome`,
  `--config`, `--model`, `--since`, `--limit` and `--cursor`.
- `parley change review-stats <slug>` with `--agent`, `--since`, `--limit` and
  `--cursor`.
- `parley mcp` serves the two as reading tools of the group `change`.

### End-to-end flows

1. **A new configuration is compared.** `sec-review` approves with
   `--reviewer-config 4f1c`. Later it runs with `9ab2`. A change approved under
   `4f1c` is reverted. `parley change review-stats demo --agent sec-review`
   shows one `reverted` under `4f1c` and none under `9ab2`.
2. **An agent learns.** `sec-review` rejects a version; the owner lands it with
   an override and the reason "the key is a test key". A job of the agent
   reads `parley change verdicts demo --agent sec-review --outcome overruled`
   and gets its own comment with the owner's reason.

## Design Decisions

1. **The agent says it, the hub stores it.** The hub cannot check it. The
   agent's manager is the one who would be misled by a wrong entry.
2. **On the verdict, not on the token.** A configuration changes more often
   than a token.
3. **Derived outcomes.** A revert, an override and a later version can come
   weeks after the verdict. A stored outcome would need a writer at each of
   them.
4. **A rejection followed by new content is `upheld`.** The author changed the
   code. The hub cannot tell whether because of the rejection.
   *Provisional.*
5. **A revert counts against the approval.** Some reverts have other reasons;
   the counts are for comparison, not for blame. *Provisional.*
6. **Counts, no score.** What a good reviewer is differs per team.
7. **Everyone who reads the workspace reads the verdicts.** They read each of
   them on its change today.

## Dependencies

- Package 72 `review_escalation` (active, not implemented): the verdict `needs_person`, its
  answers and `parley change escalate`.
- Package 28 `approvals_and_checks` (active, implemented): the verdicts.
- Package 62 `agent_users_and_tokens` (active, implemented): agents.
- Package 25 `optimistic_landing` (active, implemented): the attempt that
  landed a version.
- Package 29 `auto_land_revert_and_path_limits` (active, implemented): the
  override with its reason, and the revert.
- Packages 09 `cli_foundation` and 57 `cli_mcp_server` (active,
  implemented): the commands and the tools.

## Glossary

- **Provenance** — what a review agent says about its configuration, its model
  and its run with a verdict.
- **Outcome** — what became of a verdict: `upheld`, `overruled`, `reverted`,
  `answered`, `superseded` or `open`.
- **Covers** — said of a verdict and the version it was given on, and every
  version patch-equivalent to it.
