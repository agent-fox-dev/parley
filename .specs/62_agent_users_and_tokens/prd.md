---
spec_id: "62"
spec_name: "agent_users_and_tokens"
title: "Let a user create the agent users they manage and mint their tokens"
status: "active"
created_at: "2026-11-28T18:08:17Z"
intent_hash: "13d43c07a262f2b7625189acaf07bd8c8ad8cfc6020fa947e7c65e4a16eb6f46"
contract_hash:
  requirements.json: "d186d9783f2358fcb47e72f4e948d7cab4abd35ee912f42161bb6b4a01309ed0"
  tasks.json: "914524fd004ab14a462d0b17f57c4fdad32f93d9b351e440095f2b560a52a83b"
schema_version: 3
source: "docs/prd/23_review_agents.md"
---

# Let a user create the agent users they manage and mint their tokens

## Intent

The hub knows an agent from a person. A user creates the agent users they
manage and mints their tokens without the hub's operator, and an agent's
token can hold nothing but read scopes and `changes:approve`, so an agent
can never author what it approves. An agent lives and dies with the person
who manages it.

## Goals

- A user creates up to 5 agent users they manage, without the hub's
  operator.
- The user object says of every user whether it is a `person` or an
  `agent`, and who manages an agent.
- The manager mints, lists and revokes an agent's tokens; such a token
  holds only read scopes and `changes:approve`.
- Blocking or deleting a manager blocks or deletes the manager's agents.
- `parley agent …` drives the routes, and `parley mcp` never serves them.

## Non-goals

- Assigning an agent to a workspace, the read access the assignment gives
  and its events. It is the next scope of PRD 23, package 63
  `workspace_agent_assignment`. Until it lands an agent's token
  authenticates and reads no workspace.
- `require.agents`, `require.fresh_agents`, counting an agent's verdict
  and re-evaluating changes when an agent goes away. It is the third
  scope, package 64 `required_agents_in_policy`.
- The event `parley.change.review_requested`, `GET /user/review-requests`
  and `parley change review-requests`. It is the fourth scope, package 65
  `agent_review_requests`.
- Moving an agent to another manager, renaming an agent, and agents that
  own workspaces, push, open changes, report checks or land.
- A model loop, prompts or review logic. The agent is a program of the
  person who manages it.
- The hub calling an agent, or running one in a sandbox.

## Background

Nothing tells an agent from a person. The credential types are `api_key`,
`pat` and `admin` (`internal/identity/authenticate.go`), and the user
object (`identity.User`, `internal/identity/store.go`) has a `role` and a
`status` but no kind. A second token of a workspace's owner therefore
approves as `owner`; PRD §8.10 names this "self-approval through a second
token".

A separate user for a reviewer exists today only with the operator's
help: `POST /users` is an admin route (`internal/identity/handlers_users.go`)
and expects an e-mail and a provider identity, both unique among users,
and creates a personal org with the user.

A PAT is minted in one place, `identity.MintPAT`
(`internal/identity/token.go`), for the user of the calling credential;
`POST /user/tokens` is its route. The scopes are the fixed list of
`internal/identity/scope.go`. Authentication reads the credential and its
user on every request and answers a blocked user `403`
(`(*Service).VerifyCredential`). Deleting a user is one transaction that
calls the user removers other packages registered (ADR 03) and then
deletes the user with its keys, PATs and memberships.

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
  (PLAT-FR-048), with its tokens and everything the user removers remove,
  in one transaction, and answers `204`.
- The admin user routes work on agents as on any user (list, read,
  update, block, unblock, delete). Promoting an agent to `admin`, and
  adding an agent to an org as a member, are refused with `409 conflict`.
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

### CLI

- `parley agent create <username> [--full-name]`, `parley agent list`,
  `parley agent show <username>`, `parley agent delete <username>`.
- `parley agent token create <username>` with the flags of
  `parley tokens create` except `--workspace`, `parley agent token list
  <username>` and `parley agent token revoke <username> <token_id>`.
- `parley mcp` never serves the group `agent`, as it never serves `keys`
  and `tokens`.

### End-to-end flows

1. **Setting up a reviewer's identity.** A developer runs `parley agent
   create sec-review` and `parley agent token create sec-review --name ci
   --permissions changes:read,changes:approve,git:read,audit:read`. The
   token authenticates as the agent, lists no workspace, and cannot mint
   a token. `parley agent delete sec-review` ends it.
2. **The operator acts on a manager.** The operator blocks the developer;
   the agent's token is answered `403`. The operator deletes the
   developer; the agent is gone with them.

## Design Decisions

1. **An agent is a hub user of kind `agent`** (owner's decision, PRD 23),
   not an object of one workspace: one reviewer serves many workspaces.
2. **Any user creates the agents they manage** (owner's decision), so a
   developer who is not the hub's operator sets a reviewer up alone. Five
   per manager keeps the user list from filling with reviewers.
3. **An agent reviews and does nothing else** (owner's decision). The
   credential rule compares credentials, so an agent with a writing token
   and an approving token could certify its own push; an agent that can
   write nothing cannot.
4. **Only API keys and the admin token create agents and mint their
   tokens** (PRD 23, decision 12). A PAT, an agent's own included, can
   then never produce a reviewer or widen one.
5. **Limits:** 5 agents per manager, blocked ones included; 10 live
   tokens per agent, a live token being one that is neither revoked nor
   expired.
6. **Every route under `/user/agents` refuses a PAT with `403 forbidden`**,
   the reads and the delete included (decided in this run). The PRD says
   so for creating an agent and for the token routes; one rule for the
   whole family means no scope has to be invented for it and a leaked
   token learns nothing of its user's agents.
7. **The admin token reads and deletes any agent through
   `/user/agents/:username` and its token routes, and is refused on
   `GET /user/agents` with `403 forbidden`** (decided in this run). The
   PRD gives the admin token the token routes of any agent; the list has
   no manager to list for, and the operator lists users with `GET /users`.
8. **A missing agent, a person and an agent of another manager are one
   answer, `404 not_found` with the message `agent not found`** (decided
   in this run), so a caller cannot learn which usernames are agents of
   others.
9. **`managed_by` in the body is the admin token's alone**; an API key
   that sends it is `400 invalid_request` (decided in this run), so no
   caller believes it created an agent for somebody else.
10. **An agent's user object has `email`, `provider` and `provider_id`
    as empty strings, the role `user` and the status `active`** (decided
    in this run): the object keeps its members for every user, and a
    client tells an agent by `kind`.
11. **`GET /user/agents` lists newest first**, `created_at` descending
    then `id` descending, as `GET /users` does (decided in this run).
12. **A sign-in whose provider username equals an agent's takes the next
    free username**, as it does for a person's (decided from
    `freeUsername` in `internal/identity/login.go`); no identity resolves
    to an agent because an agent has none.
13. **Re-evaluating the changes of the workspaces a deleted agent was
    assigned to is not part of this package.** It needs assignments
    (package 63) and required agents (package 64), and is specified with
    them. This package guarantees what they build on: every way an agent
    is deleted calls the user removers with the agent's id in the
    transaction of the delete.

## Dependencies

- Package 05 `users_and_organizations` (active): the user object, the
  admin user routes, user deletion and blocking, and the org member
  route, which this extends with `kind` and `managed_by`.
- Package 06 `api_keys_and_access_tokens` (active): the scope registry,
  the minting of a PAT and the token object, used for an agent's tokens.
- Package 04 `authentication_and_login` (active): authentication, which
  gains the refusal of an agent whose manager is blocked, and the
  sign-in, which never resolves to an agent.
- Package 09 `cli_foundation` (active): the command declarations.
- Package 57 `cli_mcp_server` (active): the groups `parley mcp` never
  serves.
- ADR 03: removers of a user's owned data, called for every agent that is
  deleted.

## Glossary

- **agent**: a user of kind `agent`, which a person manages and whose
  tokens can only read and give verdicts.
- **person**: a user of kind `person`, who signs in through an identity
  provider.
- **manager**: the person who created an agent and mints its tokens.
- **live token**: a token that is neither revoked nor expired.
