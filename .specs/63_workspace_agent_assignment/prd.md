---
spec_id: "63"
spec_name: "workspace_agent_assignment"
title: "Let a workspace owner assign agents that may read the workspace"
status: "active"
created_at: "2026-11-28T18:13:14Z"
intent_hash: "44070f60d56ff4ad3cfefdda604f22659e808d43a9b6b321408a0ccf3d35836b"
contract_hash:
  requirements.json: "fa4c2173305aa0789828ad4f3548ab5566feb278d075bb9f8fdda021cb9c74a7"
  tasks.json: "102fe18964951282eb86b1fc82beabd82b1b997a2cfaca6ad8626cbfafe3a1a0"
schema_version: 3
source: "docs/prd/23_review_agents.md"
---

# Let a workspace owner assign agents that may read the workspace

## Intent

A workspace owner decides which agents may read the workspace. An
assignment gives one agent the read access of an org member on the
workspace and on its task forks, without the hub's operator and without
org membership, and it is the fact a landing policy can later rely on: an
agent that is assigned can read the change it is asked to review.

## Goals

- A workspace owner assigns an agent to a workspace, lists the
  assignments and removes one.
- An assigned agent has the level `member` on the workspace and on its
  task forks; without an assignment the workspace does not exist for it.
- An assignment and its removal are events of the workspace.
- Deleting the workspace or the agent removes the assignment in the same
  transaction.
- `parley workspace agent …` drives the routes.

## Non-goals

- Agent users and their tokens. They are package 62
  `agent_users_and_tokens`.
- `require.agents`, `require.fresh_agents`, refusing a policy that names
  an agent which is not assigned, counting an agent's verdict, and
  re-evaluating the changes of a workspace when an assignment is removed
  or an agent is deleted. It is the next scope of PRD 23, package 64
  `required_agents_in_policy`.
- The event `parley.change.review_requested`, `GET /user/review-requests`
  and `parley change review-requests`. It is the fourth scope, package 65
  `agent_review_requests`.
- Assigning a person, assigning an agent to a task fork of its own, and
  any level other than `member` for an agent.
- Changing how a person gets a level on a workspace.

## Background

A caller's level on a workspace is resolved in one place,
`internal/access/level.go`: `admin` for the admin token, `owner` for the
workspace's owner, `member` for a user in the workspace's active org, and
none for everyone else, to whom the workspace answers `404` with the
bytes of a slug that does not exist. On a task fork a user with a level
on the parent is at least a member. The set of workspaces a caller can
read (`(*access.Service).Readable`) is derived from the same resolution
and filters the workspace list, the events and the audit.

Read access for a user who does not own a workspace therefore comes only
from membership of the workspace's org, which the operator manages
(`PUT /orgs/:id/members/:user_id` is an admin route), and package 62
refuses that route for an agent. An agent of package 62 can authenticate
and reads no workspace.

A member's token may call every route that needs `read`; the scopes of an
agent's token (package 62: read scopes and `changes:approve`) keep it from
the contributions a member may otherwise make on those routes.

The binding guard (`(*access.Service).Guard`) answers a workspace-bound
token `403 token_bound` on a route marked `access.MarkRefusesBound`. The
data other packages keep per workspace is removed in the transaction of
the workspace's delete by the removers registered on the workspace
service (ADR 07), and the data kept per user by the removers registered
on the identity service (ADR 03).

## Requirements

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
  answers `204`; an agent that is not assigned is `404 not_found`.
- An assigned agent has level `member` on the workspace and on its task
  forks: every `read` route answers it, every `write` and `owner` route
  answers `403 forbidden`. It sees the events of the workspace as a
  member does. Without an assignment the agent has no level, and the
  workspace answers it `404 not_found` like a slug that does not exist.
- An assignment writes `parley.workspace.agent_assign`, a removal
  `parley.workspace.agent_unassign`, each with `agent` (username) and
  `agent_id` in its metadata, visible to callers who read the workspace.
- Deleting the workspace removes its assignments. Deleting the agent
  removes its assignments.

### CLI

- `parley workspace agent add <slug> <username>`,
  `parley workspace agent remove <slug> <username>` and
  `parley workspace agent list <slug>`.

### End-to-end flows

1. **Letting a reviewer in.** A developer who owns `demo` runs
   `parley workspace agent add demo sec-review`. The agent's token now
   reads `demo`, its task forks and its events, and can write nothing.
   `parley workspace agent remove demo sec-review` makes `demo` answer
   the agent `404` again.
2. **The reviewer goes away.** The agent's manager deletes the agent;
   `parley workspace agent list demo` no longer names it, and the
   workspace's events hold the removal.

## Design Decisions

1. **Read access comes from an assignment by the workspace's owner**
   (owner's decision, PRD 23), because org membership is the operator's
   to give. The assignment is also what will make the username valid in
   the policy, so a policy cannot wait for an agent that cannot read the
   change.
2. **Limit:** 20 assigned agents per workspace. Assigning an agent that
   is assigned already answers `200` also at the limit.
3. **The three routes refuse a task fork with `400 invalid_request`**
   (decided in this run). The PRD says so for the assignment; a fork has
   no assignments of its own, so listing or removing them there has no
   meaning either, and the parent's routes are the one place to look.
4. **The checks of `PUT` run in a fixed order** (decided in this run):
   the pipeline's own (binding guard, scope, access), then the task fork
   (`400`), the archived workspace (`409 workspace_archived`), the agent
   (`404`), an existing assignment (`200`), and the limit (`409`). An
   answer then tells nothing of an agent to a caller who may not assign.
5. **`DELETE` works on an archived workspace** (decided in this run). It
   takes access away and writes nothing of the workspace, and an owner
   must be able to shut a reviewer out of a workspace they archived.
6. **`PUT` and `DELETE` refuse every workspace-bound token; `GET` does
   not** (decided in this run). A bound token must not change who reads
   the workspace it is confined to; reading the list is no more than the
   workspace's other reads, and a fork-bound token is refused on its
   parent by the existing rule for non-contributor routes.
7. **`assigned_by` is the id of the user whose credential assigned, and
   null for the admin token** (decided in this run). It is kept when that
   user is deleted, as a workspace keeps its owner's id.
8. **The list is ordered by username, ascending** (decided in this run),
   as the members of an org are.
9. **`DELETE` answers one `404 not_found` with the message `assignment
   not found`** for an agent that is not assigned, a person and a username
   nobody has (decided in this run): each is "no such assignment".
10. **Deleting an agent writes `parley.workspace.agent_unassign` for each
    workspace it was assigned to, with the actor `system`; deleting a
    workspace writes none** (decided in this run). The owner of a
    workspace learns from its events that a reviewer is gone; the events
    of a deleted workspace have no reader, and its own delete event says
    what happened.
11. **Only the first assignment writes an event.** A repeated `PUT`
    changes nothing and says nothing.
12. **A blocked agent can be assigned and stays assigned.** Its tokens
    are refused at authentication (package 62), which is the one place a
    block acts.

## Dependencies

- Package 62 `agent_users_and_tokens` (active): the agent users this
  assigns, and the guarantee that every delete of an agent calls the user
  removers with the agent's id.
- Package 07 `workspace_access_rule` (active): the access decision and
  the readable set, which gain the level of an assigned agent.
- Package 08 `workspace_bound_tokens` (active): the binding guard that
  answers `403 token_bound` on the assignment routes.
- Package 14 `workspace_archive_reclone_delete` (active): the removal of
  a workspace's data, which gains the assignments (ADR 07), and the
  answer of an archived workspace.
- Package 15 `task_fork_creation` (active): the task forks an assigned
  agent reads through their parent.
- Package 52 `durable_event_log_and_stream` (active): the two new event
  types and their visibility.
- Package 09 `cli_foundation` (active): the command declarations.
- ADR 03 and ADR 07: the removers of a user's and of a workspace's data.

## Glossary

- **agent**: a user of kind `agent` (package 62), which a person manages
  and whose tokens can only read and give verdicts.
- **assignment**: a workspace owner's grant that lets one agent read the
  workspace and its task forks.
- **level**: what a caller is on one workspace: `admin`, `owner`,
  `member` or none.
