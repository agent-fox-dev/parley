# Require the verdict of named review agents and tell them when a change waits

## Intent

A workspace owner can say in the landing policy that a part of the
repository needs the verdict of a named review agent, as distinct from a
person's approval. The hub knows an agent from a person, lets an agent do
nothing but read and give verdicts, counts an agent's verdict only where
the policy names that agent, and tells the agent each time a version of a
change waits for it. Agent review is then a rule the hub enforces, not a
convention between two tokens of one person.

## Goals

- A user creates up to 5 agent users they manage and mints their tokens,
  without the hub's operator.
- An agent's token holds only read scopes and `changes:approve`, so an
  agent can never author what it approves.
- A workspace owner assigns an agent to a workspace; the assignment gives
  it the read access of an org member, on that workspace and its task
  forks.
- A policy requirement lists the agents that must approve in
  `require.agents`; a document naming an agent that is not assigned to the
  workspace is refused with `400 invalid_policy`.
- A requirement is satisfied only when every agent it names has an
  approving verdict on the current version; an agent's verdict never
  counts toward `require.approvals`, and a person's never toward
  `require.agents`.
- With `require.fresh_agents`, only a verdict given on the current version
  counts; without it, a verdict carried to a patch-equivalent version
  counts as an approval does.
- Each time a version of an open change waits for an agent's verdict, the
  hub writes exactly one `parley.change.review_requested` event naming
  the agent, and `GET /user/review-requests` answers an agent everything
  that waits for it.
- `parley agent …`, `parley workspace agent …` and
  `parley change review-requests` drive the routes.

## Non-goals

- The hub calling an agent. The hub has no MCP client and makes no
  outbound call for a review other than the event webhooks of package 53.
  An agent whose harness speaks MCP gives its verdict through
  `parley mcp`, which serves `change approve` and `change reject` as
  tools today. A callout from the hub to an agent's MCP endpoint may be a
  later PRD on top of the review request.
- The hub running a review agent in a sandbox: a later PRD.
- A model loop, prompts or review logic. The agent is a program of the
  person who manages it.
- Changing how `owner`, `member` and `user:<username>` count for people,
  and the rule that a credential which created a version cannot certify
  it.
- Timing a review out. As with checks, a requirement whose agent never
  answers stays `pending`.
- Moving an agent to another manager, renaming an agent, and agents that
  own workspaces, push, open changes, report checks or land.
- The change to Nightshift that makes its reviewer give its verdict as an
  agent: a PRD of the `agent-fox-dev/nightshift` repository. This PRD
  fixes what the hub offers it.

## Background

A policy requirement (`internal/policy/document.go`, `Require`) has
`approvals`, `approvers`, `checks`, `fresh_checks` and `block`. The
approver forms are `owner`, `member` and `user:<username>`.
`internal/policy/counting.go` counts a verdict when its user matches a
form and its credential created no version numbered at or below the
verdict's own.

Nothing tells an agent from a person. The credential types are `api_key`,
`pat` and `admin` (`internal/identity/authenticate.go`), and the user
object has a `role` and a `status` but no kind. A second token of the
owner therefore approves as `owner`; PRD §8.10 names this "self-approval
through a second token". A user has one verdict per version, so a
reviewer that runs with its owner's token replaces the owner's own
verdict.

A separate user for the reviewer works today only with the operator's
help: `POST /users` is an admin route and expects a provider identity,
and read access for a user who does not own the workspace comes only from
membership of the workspace's org, which an admin manages.

A review agent learns of work from `parley.change.open` and
`parley.change.version` and decides for itself whether the policy needs
it. No event says that a change waits for a particular reviewer.

Nightshift (`agent-fox-dev/nightshift`) holds two tokens of the owner: a
worker token that opens changes and reports the checks `nightshift-gate`,
`nightshift-review` and `nightshift-release`, and an approver token that
only relays the person's own approval. Its reviewer's verdict is a check
today because the hub has no reviewer that is not a person.

## Requirements

### Agent users

- An agent is a user whose `kind` is `agent`. The user object gains
  `kind` (`person` or `agent`) and `managed_by` (the id of the managing
  user, null for a person). Every existing user is a `person`.
- `POST /user/agents` with `{"username", "full_name"?}` creates an agent
  managed by the caller and answers `201` with the user object. The
  username follows the rules of `POST /users`. The agent has no e-mail,
  no provider identity, no API key and no personal org, and a sign-in
  never resolves to it. It is a create route and accepts an
  `Idempotency-Key`.
- The caller is an API key. The admin token may call it with
  `managed_by` set to a user selector of a person. Refusals: a PAT
  `403 forbidden`; the admin token without `managed_by`, or with one that
  names no person, `400 invalid_request`; a username that a user or an
  org name already has `409 conflict`; a caller who already manages 5
  agents `409 conflict` with a message that states the limit. The admin
  token is held to the same limit for the manager it names.
- `GET /user/agents` lists the agents the caller manages in the list
  envelope; `GET /user/agents/:username` answers one. An agent the caller
  does not manage is answered like a missing one, `404 not_found`.
- `DELETE /user/agents/:username` deletes the agent as a user is deleted
  (PLAT-FR-048), with its tokens and its assignments, in one transaction,
  and answers `204`. Every `draft` and `open` change of each workspace it
  was assigned to is re-evaluated in that transaction.
- The admin user routes work on agents as on any user (list, read, block,
  unblock, delete). Promoting an agent to `admin`, and adding an agent to
  an org as a member, are refused with `409 conflict`.
- Blocking an agent makes its tokens fail authentication with `403`, as
  for any blocked user. While its manager is blocked, the agent's tokens
  fail the same way. Deleting the manager deletes the manager's agents in
  the same transaction.

### Agent tokens

- `POST /user/agents/:username/tokens` mints a PAT whose user is the
  agent. The body and the answer are those of `POST /user/tokens`
  (`name`, `permissions`, `expires`, `paths`); the token value appears
  only in this answer.
- `permissions` may hold only `workspaces:read`, `git:read`,
  `changes:read`, `audit:read`, `sessions:read` and `changes:approve`.
  Any other scope is `400 invalid_request` and the message names it.
- The caller is the manager with an API key, or the admin token. A PAT is
  `403 forbidden`, so no token mints an agent's token.
- `GET /user/agents/:username/tokens` lists the agent's tokens, revoked
  and expired ones included; `DELETE /user/agents/:username/tokens/:token_id`
  revokes one and answers the token object, `200` also when it was
  revoked already.
- An agent has at most 10 live tokens; one more is `409 conflict`.
- The token routes of `/user/tokens` answer an agent's token as they
  answer any PAT without `tokens:manage`: `403 insufficient_scope`.

### Assigning an agent to a workspace

- `PUT /workspaces/:slug/agents/:username` assigns the agent. It needs
  level `owner` or `admin` and, for a PAT, `workspaces:write`. It answers
  `201` with `{"username", "user_id", "assigned_by", "created_at"}` the
  first time and `200` with the unchanged object after.
- Any agent of the hub can be assigned, whoever manages it.
- Refusals: a username that names no user, or names a person,
  `404 not_found` with the message `agent not found`, the same for both;
  a task fork `400 invalid_request` (a fork follows its parent); a
  workspace-bound token `403 token_bound`; a workspace that already has
  20 assigned agents `409 conflict`; an archived workspace the answer
  every write of an archived workspace gets.
- `GET /workspaces/:slug/agents` lists the assignments in the list
  envelope. It needs read access and `workspaces:read`.
- `DELETE /workspaces/:slug/agents/:username` removes the assignment and
  answers `204`; an agent that is not assigned is `404 not_found`. The
  policy document is not changed. Every `draft` and `open` change of the
  workspace is re-evaluated in the same transaction.
- An assigned agent has level `member` on the workspace and on its task
  forks: every `read` route answers it, every `write` and `owner` route
  answers `403 forbidden`. It sees the events of the workspace as a
  member does. Without an assignment the agent has no level, and the
  workspace answers it `404 not_found` like a slug that does not exist.
- An assignment writes `parley.workspace.agent_assign`, a removal
  `parley.workspace.agent_unassign`, each with `agent` (username) and
  `agent_id` in its metadata, visible to callers who read the workspace.
- Deleting the workspace removes its assignments.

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

### Review requests

- When a `landing` is stored for a change that is `open`, whose
  `landing.status` is `pending`, the hub writes one
  `parley.change.review_requested` event for each agent whose status is
  `pending` in at least one requirement and for which no such event was
  written for this change and version. It is written in the transaction
  that stores the landing.
- So a request follows a new version, a draft that is opened, a retarget,
  a policy update that newly names the agent, and an assignment; and a
  carried verdict that already counts yields none. A withdrawn verdict
  yields no second request for the same version.
- A `draft` change, a `blocked` landing and a task fork's own changes
  yield none.
- The event's workspace is the change's target workspace, its actor is
  `system`, its resource the change, and its metadata is
  `{"number", "ref", "version", "head_sha", "agent", "agent_id", "rules"}`,
  `rules` being the names of the requirements that wait for the agent.
  It is visible to callers who read the workspace, and is selected by the
  `types` filter of `GET /events`, of `GET /events/log` and of an event
  webhook like every other type.
- `GET /user/review-requests` answers, in the list envelope, the open
  changes that wait for the caller: one entry
  `{"workspace", "number", "ref", "version", "head_sha", "rules"}` per
  change in which the caller's status is `pending`, oldest version first.
  It needs `changes:read`. A person gets an empty list. A token bound to
  a workspace gets only that workspace's entries.
- A failure to write the event fails the transaction that stores the
  landing, as for every event written with a state change.

### CLI

- `parley agent create <username> [--full-name]`, `parley agent list`,
  `parley agent show <username>`, `parley agent delete <username>`.
- `parley agent token create <username>` with the flags of
  `parley tokens create`, `parley agent token list <username>` and
  `parley agent token revoke <username> <token_id>`.
- `parley workspace agent add <slug> <username>`,
  `parley workspace agent remove <slug> <username>` and
  `parley workspace agent list <slug>`.
- `parley change review-requests` calls `GET /user/review-requests`.
- `parley mcp` never serves the group `agent`, as it never serves `keys`
  and `tokens`. `change review-requests` is in the group `change` and is
  a tool by default.
- `parley policy get|set|evaluate` pass the document through and need no
  change.

### End-to-end flows

1. **Setting up a reviewer.** A developer runs `parley agent create
   sec-review` and `parley agent token create sec-review --name ci
   --permissions changes:read,changes:approve,git:read,audit:read`, then
   `parley workspace agent add demo sec-review`, then sets a policy whose
   rule `deploy` has `"agents": ["sec-review"]`. `GET
   /workspaces/demo/policy` shows the rule with the agent.
2. **A review.** A contributor opens a change on `demo` that touches
   `deploy/`. Its landing is `pending` with
   `agents: [{"username": "sec-review", "status": "pending"}]`, and the
   log holds one `parley.change.review_requested` for version 1. An event
   webhook the owner subscribed to that type delivers it. The agent reads
   the diff with its token and posts `approve`. The landing is `ready`
   and `parley.change.ready` is written.
3. **A rebase.** The hub restacks the change to a patch-equivalent
   version 2. With `fresh_agents` unset the carried verdict counts and no
   request is written. With `fresh_agents: true` the agent is `pending`
   again and one request for version 2 is written.
4. **A person cannot stand in.** The owner approves the same version
   with an API key. `approvals.counted` rises; the `agents` entry stays
   `pending` and the landing stays `pending`.
5. **Nightshift.** Nightshift's worker token pushes a version; its
   reviewer, holding the token of an agent the owner manages and
   assigned, posts the verdict. The hub counts it for the rule that names
   that agent.

## Design Decisions

1. **An agent is a hub user of kind `agent`** (owner's decision), not an
   object of one workspace: one reviewer serves many workspaces and
   Nightshift configures one identity.
2. **Required agents are a list of their own, `require.agents`**
   (owner's decision), not a form of `approvers`: a rule can then say
   "one person and the security agent", which one pooled count cannot.
   The entries are bare usernames because the list holds nothing else.
3. **The agent is told by an event, `parley.change.review_requested`**
   (owner's decision). The stream, the long-poll and the signed event
   webhooks deliver it with their own retries and address guard. A call
   from the hub to an MCP endpoint was considered and left out: the hub
   has no MCP client, a review takes minutes, and a verdict returned as a
   tool result would be recorded by the hub with nobody's credential.
4. **Any user creates the agents they manage** (owner's decision), so a
   developer who is not the hub's operator sets a reviewer up alone. Five
   per manager keeps the user list from filling with reviewers.
5. **An agent reviews and does nothing else** (owner's decision). The
   credential rule compares credentials, so an agent with a writing token
   and an approving token could certify its own push; an agent that can
   write nothing cannot.
6. **Read access comes from an assignment by the workspace's owner**
   (owner's decision), because org membership is the operator's to give.
   The assignment is also what makes the username valid in the policy, so
   a policy cannot wait for an agent that cannot read the change.
7. **A carried verdict counts unless the rule sets `fresh_agents`**
   (owner's decision), mirroring `fresh_checks`.
8. **An override skips unsatisfied agents** (owner's decision): one rule
   for approvals, checks and agents.
9. **An agent's verdict counts toward no approver form, and
   `user:<agent>` is refused.** It follows from decision 2: were it to
   count as `member`, assigning a reviewer would quietly satisfy rules
   written for people.
10. **A request is written once per agent and version.** A withdrawn
    verdict does not ask again; `GET /user/review-requests` is the state
    an agent reads after a restart or past the event log's retention.
11. **An unassigned or deleted agent stays in the policy text and its
    requirement stays `pending`**, as a deleted `user:` approver does
    today. The owner sees it in the requirement and removes the name.
12. **Only API keys and the admin token create agents and mint their
    tokens.** A PAT, an agent's own included, can then never produce a
    reviewer or widen one.
13. **Limits:** 5 agents per manager, 10 live tokens per agent, 20
    assigned agents per workspace, 10 agents per requirement.
14. **The work is split in four packages**, implemented in this order,
    each with its own CLI commands: 62 `agent_users_and_tokens`, 63
    `workspace_agent_assignment`, 64 `required_agents_in_policy` and 65
    `agent_review_requests`. Two scopes were expected at first; counted
    against the code they came to more than 40 criteria each.

## Dependencies

- Package 05 `users_and_organizations` (active): the user object, user
  deletion and blocking, which this extends with `kind` and `managed_by`.
- Package 06 `api_keys_and_access_tokens` (active): the scope registry
  and the minting of a PAT, used for an agent's tokens.
- Package 07 `workspace_access_rule` (active): the access decision, which
  gains the level of an assigned agent.
- Package 08 `workspace_bound_tokens` (active): the binding guard that
  answers `403 token_bound` on the assignment routes.
- Package 14 `workspace_archive_reclone_delete` (active): the removal of
  a workspace's data, which gains the assignments (ADR 07).
- Package 27 `landing_policy` (active): the document, its validation, the
  requirement object and the evaluation, all of which this changes.
- Package 28 `approvals_and_checks` (active): the verdicts and the
  evidence it gives the evaluation, which gains the status per agent.
- Package 29 `auto_land_revert_and_path_limits` (active): the override.
- Package 52 `durable_event_log_and_stream` (active): the three new event
  types and their visibility.
- Package 53 `event_webhooks` (active): delivers the review request;
  unchanged.
- Packages 09 `cli_foundation` and 57 `cli_mcp_server` (active): the
  command declarations and the groups `parley mcp` never serves.
- ADR 03: removers of a user's owned data, for the agents of a deleted
  manager.
- Nightshift (`agent-fox-dev/nightshift`): reads and writes the policy
  document and will hold an agent's token. Its own change is a PRD of
  that repository.

## Glossary

- **agent**: a user of kind `agent`, which a person manages and which can
  only read and give verdicts.
- **manager**: the person who created an agent and mints its tokens.
- **assignment**: a workspace owner's grant that lets one agent read the
  workspace and be named in its policy.
- **required agent**: an agent named in `require.agents` of a policy
  requirement.
- **review request**: the event `parley.change.review_requested`, which
  says that one version of a change waits for one agent.
