---
spec_id: "65"
spec_name: "agent_review_requests"
title: "Tell a required agent each time a change waits for its verdict"
status: "active"
created_at: "2026-11-28T18:21:53Z"
intent_hash: "bfcf80cc212d57114569bba6cfbe731f94987d797ecce47f2c52b8d3c09a5f77"
contract_hash:
  requirements.json: "856ccea845685e48066b8c5d6ef5770c87ffeb3b792ac960bdbe27e0629cf3b5"
  tasks.json: "6146f69feb7b1038d7ccb8a37f6cb2eb405b83e1d38143b8989055db4f668973"
schema_version: 3
source: "docs/prd/23_review_agents.md"
---

# Tell a required agent each time a change waits for its verdict

## Intent

The hub tells a required agent each time a version of a change waits for
its verdict, and answers the agent everything that waits for it. A review
agent then needs no knowledge of the policy and no polling of every
change: it acts on a request addressed to it, and after a restart it asks
what is still open.

## Goals

- Each time a version of an open change waits for an agent's verdict, the
  hub writes exactly one `parley.change.review_requested` event naming
  the agent.
- The stream, the long-poll and the event webhooks deliver the event like
  every other type.
- `GET /user/review-requests` answers an agent everything that waits for
  it.
- `parley change review-requests` calls the route and is a tool of
  `parley mcp`.

## Non-goals

- Agent users and their tokens (package 62), the assignment of an agent
  to a workspace (package 63), and `require.agents` with the counting of
  an agent's verdict (package 64).
- The hub calling an agent. The hub has no MCP client and makes no
  outbound call for a review other than the event webhooks of package 53.
  An agent whose harness speaks MCP gives its verdict through
  `parley mcp`, which serves `change approve` and `change reject` as
  tools today. A callout from the hub to an agent's MCP endpoint may be a
  later PRD on top of the review request.
- The hub running a review agent in a sandbox: a later PRD.
- Timing a review out, reminding an agent, or asking a second time for
  the same version.
- A request addressed to a person.
- The change to Nightshift that makes its reviewer give its verdict as an
  agent: a PRD of the `agent-fox-dev/nightshift` repository. This package
  fixes what the hub offers it.

## Background

A review agent learns of work from `parley.change.open` and
`parley.change.version` and decides for itself whether the policy needs
it. No event says that a change waits for a particular reviewer.

Since package 64 each requirement of a change's landing carries
`agents: [{"username", "status"}]`, `pending` while the agent the rule
names has no verdict that counts on the current version. The landing of a
change is stored in one place, `storeLanding` in
`internal/change/store.go`, which the change component reaches for a new
version, an opened draft and a retarget, and the policy component through
`SetLanding` for a verdict, a check result, a policy replacement and, since
package 64, an assignment, its removal and the deletion of an agent. The
policy component computes every such landing
(`internal/policy/reevaluate.go`).

Every change event has the change as its resource (type `change`, the
number as id) and carries `number` and `ref` in its metadata
(`(*change.Component).emit`). The event component adds `seq`, `id`,
`time` and `action`, decides who sees an event by the readable set of
the access rule, and filters by `types` on the stream, the log and the
event webhooks. The event log has a retention, so an agent that was down
for longer cannot rebuild what waits for it from the log.

A workspace-bound token is let through on the cross-workspace routes of
the binding guard's allowlist (`internal/access/allowlist.go`), each of
which confines its answer to the binding's covered set.

## Requirements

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

- `parley change review-requests` calls `GET /user/review-requests`.
- `change review-requests` is in the group `change` and is a tool of
  `parley mcp` by default.

### End-to-end flows

1. **A review.** A contributor opens a change on `demo` that touches
   `deploy/`, whose rule names `sec-review`. The log holds one
   `parley.change.review_requested` for version 1. An event webhook the
   owner subscribed to that type delivers it. The agent runs
   `parley change review-requests`, reads the diff with its token and
   posts `approve`. The landing is `ready`, and the agent's list is
   empty.
2. **A rebase.** The hub restacks the change to a patch-equivalent
   version 2. With `fresh_agents` unset the carried verdict counts and no
   request is written. With `fresh_agents: true` the agent is `pending`
   again and one request for version 2 is written.
3. **Nightshift.** Nightshift's worker token pushes a version; its
   reviewer, holding the token of an agent the owner manages and
   assigned, reads the request and posts the verdict.

## Design Decisions

1. **The agent is told by an event, `parley.change.review_requested`**
   (owner's decision, PRD 23). The stream, the long-poll and the signed
   event webhooks deliver it with their own retries and address guard. A
   call from the hub to an MCP endpoint was considered and left out: the
   hub has no MCP client, a review takes minutes, and a verdict returned
   as a tool result would be recorded by the hub with nobody's
   credential.
2. **A request is written once per agent and version** (PRD 23, decision
   10). A withdrawn verdict does not ask again; `GET /user/review-requests`
   is the state an agent reads after a restart or past the event log's
   retention.
3. **That a request was written is kept in the store, not read from the
   event log** (decided in this run). The log has a retention, and "once
   per agent and version" must hold past it. The record names the change,
   the version and the agent's user id.
4. **A request is written only for an entry that names an agent assigned
   to the target workspace at that moment** (decided in this run). An
   entry that is `pending` because its agent was unassigned or deleted
   names nobody who could read the change, and the event would have no
   `agent_id`. When the agent is assigned again, the re-evaluation of
   package 64 stores a landing and the request is written then.
5. **The record is by the agent's user id** (decided in this run), so an
   agent created later under a deleted agent's username is asked for the
   version the first one was asked for.
6. **Only `pending` asks.** An agent whose entry is `rejected` has given
   its verdict; it is asked again by the next version.
7. **The event carries no session** (`session_id` null) and its action is
   derived from its type, as for every event (decided in this run): the
   request is the hub's act, not that of the session that pushed.
8. **`rules` are the requirements in which the agent's entry is
   `pending`, in the landing's order**, in the event and in the list
   (decided in this run).
9. **The list is read from the stored landings** (decided in this run):
   the changes that are `open`, whose landing is `pending`, whose target
   workspace the caller is assigned to, and in which an entry of the
   caller's username is `pending`. It therefore shows a change again
   after the agent withdraws its verdict, although no second event is
   written, and never a draft, a blocked landing or a closed change.
10. **"Oldest version first" is the instant the change's current version
    was recorded, ascending, then workspace and number** (decided in this
    run), so the list has one total order for paging.
11. **The admin token is refused on `GET /user/review-requests` with
    `403 forbidden`**, as on every route that needs a user (decided in
    this run); nothing waits for a credential without a user.
12. **The route is on the binding guard's allowlist** (decided in this
    run), which is what "a token bound to a workspace gets only that
    workspace's entries" needs: the route confines its answer to the
    covered set.
13. **A blocked agent is still asked.** A block acts at authentication
    (package 62); the request waits in the list until the agent is
    unblocked.
14. **The records of written requests go with their workspace** (decided
    in this run, ADR 07), because a workspace registered again under the
    slug numbers its changes from 1 again.

## Dependencies

- Package 64 `required_agents_in_policy` (active): the status of each
  required agent in a requirement, and the re-evaluations that store a
  landing when an agent is assigned, unassigned or deleted.
- Package 63 `workspace_agent_assignment` (active): the assignments that
  decide who is asked and what the list covers.
- Package 62 `agent_users_and_tokens` (active): the agent users.
- Package 23 `change_lifecycle_and_mergeability` (active): the change's
  landing and the one place it is stored.
- Package 52 `durable_event_log_and_stream` (active): the new event
  type, its visibility and the `types` filter.
- Package 53 `event_webhooks` (active): delivers the review request;
  unchanged.
- Package 08 `workspace_bound_tokens` (active): the allowlist of the
  binding guard and the covered set.
- Package 14 `workspace_archive_reclone_delete` (active): the removal of
  a workspace's data (ADR 07).
- Packages 09 `cli_foundation` and 57 `cli_mcp_server` (active): the
  command declaration and the tools of `parley mcp`.

## Glossary

- **agent**: a user of kind `agent` (package 62).
- **required agent**: an agent named in `require.agents` of a policy
  requirement (package 64).
- **review request**: the event `parley.change.review_requested`, which
  says that one version of a change waits for one agent.
- **target workspace**: the workspace a change lands in; for a change
  from a task fork, the fork's parent.
