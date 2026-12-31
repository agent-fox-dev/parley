---
spec_id: "72"
spec_name: "review_escalation"
title: "Let a review agent ask a person before a change lands"
status: "active"
created_at: "2026-12-31T19:50:43Z"
intent_hash: "bad13c2d037ae20ad83632ec69d910f4eed6bb6c296818bea8b6fcd2d50ad489"
contract_hash:
  requirements.json: "9de009576332e2585413b6fdac6583b2d2f7cc87391081543b18fb4211900ef8"
  tasks.json: "648edbe03ae8091a70a8ad610f2356737b493d257f99a6d0a06cd810f6834591"
schema_version: 3
source: "docs/prd/27_review_escalation.md"
---

# Let a review agent ask a person before a change lands

## Intent

A review agent that is not sure can say so. Next to approve and reject it
has a third verdict: this version needs a person, and here is the question.
The change then waits until a person whose approval counts there has
answered that question. The paths in the policy still set the least review a
change gets; a named agent can raise it for one version and can never lower
it.

## Goals

- An agent gives the verdict `needs_person` with one plain question that a
  person can answer with yes or no.
- While a required agent's question is unanswered, the change does not land
  without an override.
- A person answers by approving or rejecting the version and naming the
  question. An approval that names no question leaves every question open.
- The question and its answer survive a rebase as verdicts do, and neither
  survives a change of content.
- The question is part of the landing's requirements, of `next` and of the
  inbox, so a person sees it where they decide.

## Non-goals

- The hub judging whether a change is risky. The hub runs no model.
- A conversation. A question has one answer; discussion belongs in comments
  outside the hub.
- Questions by people. A person who wants another opinion rejects or asks
  outside the hub.
- Giving weight to an agent the policy does not name. Its question is stored
  and shown and holds nothing back, as its rejection does today.
- Naming the person who has to answer. The rule's `approvers` decide who may.
- Timing a question out or answering it automatically.

## Background

A user has one verdict per version, `approve` or `reject`
(`internal/policy/approval.go`), with a comment of up to 16,000 characters.
Package 64 gives each agent a rule names in `require.agents` a status in the
requirement: `approved`, `rejected` or `pending`. An agent that finds
something it cannot judge has two poor choices: reject, which tells the
author to change code that may be right, or approve with a comment nobody has
to read.

People and agents count apart: an agent's verdict never counts toward
`require.approvals`, and a person's never toward `require.agents`. So today
no person can settle what an agent left open, except the owner with an
override.

## Requirements

### Asking

- `POST /workspaces/:slug/changes/:number/approvals` takes the verdict
  `needs_person` with a member `question`, required: one line of 1 to 300
  characters that ends with `?`. `comment` stays optional and holds the
  detail; `version` works as for the other verdicts.
- Only an agent may give it. Any other user is refused with `403 forbidden`.
  A missing or malformed `question`, and a `question` with another verdict,
  is `400 invalid_request`. The refusals of the other verdicts apply
  unchanged (closed change, archived workspace, unknown version).
- It replaces the agent's earlier verdict on the version, and a later verdict
  of the agent replaces it. The question is then gone, with its answers.
- The approval object gains `question` (`null` for the other verdicts) and
  `answers` (below). A verdict stored before shows `null` and `[]`.
- The hub writes `parley.change.needs_person` with the metadata of the other
  verdict events and `agent` and `question`.

### What a question does to the landing

- In a requirement that names the agent, its entry has the status
  `needs_person` while the question is unanswered, with `approval_id` and
  `question`; the requirement is not satisfied and the landing is `pending`.
  Once it is answered with yes, the status is `approved`.
- An override passes it, as it passes any requirement that is `pending`.
- An agent the change's rules do not name changes no requirement by asking.
  `counts_for` of its verdict is empty.
- `needs_person` is a verdict given: the hub writes no further
  `parley.change.review_requested` for that version, and the change leaves
  the agent's review requests.

### Answering

- An approving or rejecting verdict takes `answers`: the ids of up to 20
  `needs_person` verdicts on the same version. An id that names none is
  `400 invalid_request`, and nothing is stored. An agent that sends `answers`
  is refused with `400 invalid_request`: agents do not answer.
- An `approve` that names a question answers it with yes, in each requirement
  toward which that approval counts. A person whose approval does not count
  there leaves the requirement waiting.
- A `reject` that names a question answers it with no. The rejection holds
  the landing as any counted rejection does, and the agent's entry stays
  `needs_person`.
- A requirement with `approvals` `0` can be answered: who counts is decided
  by its `approvers`, which is the owner when the rule names nobody.
- A second `approve` of the same person on the same version keeps the answers
  the first one gave and adds its own. A `reject` that replaces an `approve`,
  and the withdrawal of a verdict, remove its answers.
- The metadata of `parley.change.approve` and `parley.change.reject` gains
  `answers`.

### Rebases and new versions

- A question is carried to a patch-equivalent version as every verdict is,
  and its answer with it: an answered question stays answered.
- With `fresh_agents`, a carried question counts for nothing. The entry is
  `pending` and the agent is asked again.
- A version with other content starts with no question and no answer.

### The next move and the inbox

- A change with an unanswered question that counts has the reason
  `{"kind": "question", "who": "person", "agent", "approval_id", "question", "approvers", "rules"}`,
  after `approval` in the order of the reasons.
- It is addressed to a caller as `approver`, by the rule for `approval`,
  except that an approving verdict which does not answer the question does
  not remove it.

### CLI

- `parley change escalate <slug> <number> --question "…"` with `--comment`
  and `--version`. A question that is empty, has a line break or does not end
  with `?` is refused before any request, with exit code 2.
- `parley change approve` and `parley change reject` take `--answer <id>`,
  repeatable.
- `parley mcp` serves `change_escalate` as a writing tool.

### End-to-end flows

1. **The agent is not sure.** The rule for `billing/**` names `sec-review`
   and needs no approval. A change alters how retries are charged. The agent
   runs `parley change escalate demo 12 --question "Should a failed charge be retried for free?"`.
   The landing stays `pending`; the owner's inbox shows the question. The
   owner approves with `--answer`, and the change is `ready`.
2. **A rebase in between.** The target moves and the hub restacks the change
   to a patch-equivalent version. The question is still answered and the
   change lands.

## Design Decisions

1. **A verdict, not a new object.** One verdict per agent and version, its
   event, its carrying and its withdrawal exist and fit.
2. **The answer names the question.** An approval given a second before the
   question arrived, or by someone who did not see it, must not answer it.
   The time of the approval could not tell the two apart.
3. **A yes/no question of one line is required, detail is optional.** The
   person who answers may not know the code, and a web UI can show the
   question with two buttons. *Provisional*: the limit of 300 characters.
4. **Yes means go ahead.** The answer is the approval itself, so the agent has
   to phrase its question that way. The CLI help and the API reference say
   so.
5. **Only agents ask.** *Provisional*: a person's need for a second opinion is
   not covered.
6. **Policy names who may hold a change back.** An agent the rules do not
   name could otherwise stop every landing.
7. **An answer with no does not clear the question.** The person who said no
   can still say yes later on the same version, and the change shows why it
   waits.

## Dependencies

- Package 71 `next_move` (active, not implemented): the reasons and the inbox this adds to.
- Package 64 `required_agents_in_policy` (active, implemented): the entry of
  an agent in a requirement.
- Package 28 `approvals_and_checks` (active, implemented): the verdicts, who
  counts and how they are carried.
- Package 65 `agent_review_requests` (active, implemented): the request an
  escalation settles.
- Package 29 `auto_land_revert_and_path_limits` (active, implemented): the
  override.
- Package 62 `agent_users_and_tokens` (active, implemented): agents.
- Packages 09 `cli_foundation` and 57 `cli_mcp_server` (active,
  implemented): the commands and the tool.

## Glossary

- **Escalation** — the verdict `needs_person` of an agent on a version.
- **Question** — the one-line yes/no question of an escalation; yes means the
  version may land.
- **Answer** — a person's approving or rejecting verdict that names the
  question.
