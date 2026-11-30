---
spec_id: "66"
spec_name: "forge_client_through_issuex"
title: "Send every forge request through aflib's forge client"
status: "active"
created_at: "2026-11-30T17:42:25Z"
intent_hash: "c1f954d235b791ebb0bf08d8e51d92700db0f4282b6712ff2aee664e41e68471"
contract_hash:
  requirements.json: "6b1e74ad23fd2b0b391a86b1d4120ab1f796cc2cb50b5b78750847c6350fcea3"
  tasks.json: "e181e02df6a1167a0347ceedebffa5fb7ac496146218d835cd77d67ce2f64e29"
schema_version: 3
source: "docs/prd/24_forge_client_from_aflib.md"
---

# Send every forge request through aflib's forge client

## Intent

The hub is the forge client of each workspace (PRD §12), and has its own HTTP
client and its own GitHub and GitLab code for requests and answers, so a forge
added to aflib's `issuex` never reaches Parley. This package makes every
request the hub sends to a forge go through an `issuex` client built from the
workspace's resolved configuration alone, under the hub's outbound rules, and
removes the hub's own request and answer code, while every forge read and
write route answers as it does today for the forges it already serves.

## Goals

1. For a GitHub or a GitLab workspace every forge read and write route answers
   as today, in status, body, `error_type`, message and events: the existing
   forge tests of the reads and the writes pass unchanged in what they assert.
2. The hub sends no forge credential it did not read from the workspace's
   secrets: with `GITHUB_TOKEN`, `GH_TOKEN` and `GITLAB_TOKEN` in the hub's
   process environment, a workspace whose credential kind is `none` sends no
   `Authorization` header.
3. The outbound rules of FRG-FR-008 and FRG-FR-009 and the error mapping of
   FRG-FR-029 to FRG-FR-031 hold for every request `issuex` sends for the hub.
4. No file of `internal/forge` outside its tests builds a GitHub or GitLab
   request path or decodes a GitHub or GitLab answer.

## Non-goals

- **Forge resolution by the registry, and the settings `forge_kind` and
  `upstream_forge_kind`.** That is package 67 `forge_resolution_by_registry`;
  here the forge of a target is still `github`, `gitlab` or unknown, decided
  as today.
- **Forge capabilities from the registration** (text limit, assignees by
  name, `422 forge_unsupported`). That is package 68 `forge_capabilities`;
  here the text limits and the GitLab assignees rule stay as they are.
- **The webhook ingress.** That is package 69
  `forge_ingress_for_registered_forges`; `ingress.go`, `github_hook.go`,
  `gitlab_hook.go`, `reduce.go` and `hook_event.go` do not change here.
- **A third forge in production.** Which forges exist is aflib's.
- **Changing the REST routes, their parameters, or the `parley.forge.*` event
  names and metadata.**
- **Merging or closing pull requests through the hub.** `issuex` can; no route
  exposes it.

## Background

PRD §12 (`docs/prd/12_forge.md`) is implemented by specs 41 `forge_reads`, 42
`forge_writes` and 43 `forge_webhook_ingress` in `internal/forge`; their
errata are `docs/errata/41_forge_reads.md`, `42_forge_writes.md` and
`43_forge_webhook_ingress.md`.

What this package replaces:

- `client.go`: `forge.Client`, built once from `forge.ClientOptions` when the
  component is bound (`Component.Bind`), with the outbound rules of FRG-FR-008
  and FRG-FR-009 and the six failure kinds (`forge.Failure`) that
  `forge.MapError` (`errors.go`) maps by FRG-FR-029.
- `github.go`, `gitlab.go`: the request paths and the mapping of answers,
  behind the interfaces `api` (`types.go`, chosen by `apiOf`) and `writer`
  (`write.go`, chosen by `writerOf`); `issues.go`, `pulls.go`,
  `issue_write.go`, `label_write.go` and `pull_write.go` are the handlers that
  call them.
- `page.go`: `forge.Position` (page, size, anchor, phase) inside the cursor,
  and `Paging.Next`, which reads the forge's `Link` header.
- `route.go` and `write.go`: `Call.Get`, `Call.send` and `Call.sendJSON`,
  which count the requests of a call in `Call.sent`; a write records its event
  only when that count is not zero (FRG-FR-028).

What stays: the routes and their check order (`route.go`, FRG-FR-002), access
and task forks, `forge.Resolve` and `forge.Kind` (`resolve.go`), the cursor's
binding to route and parameters (`internal/server/list.go`), the events, the
error mapping and scrubbing, idempotency keys, the hub's response types
(`types.go`), and the fake forge the tests run against
(`internal/forge/forgetest`).

Parley does not depend on aflib today. ADR 06 rules that the hub reads no
process environment (`Options.Env` is its only source). aflib's module
versions (`modernc.org/sqlite` v1.63.0, `modernc.org/libc` v1.80.1,
`github.com/google/uuid` v1.6.0) match Parley's `go.mod`. The checks are
`go test ./... -count=1` and `golangci-lint run ./...`; the shared test
helpers are `internal/hubtest`.

## Requirements

### One forge client

Every request the forge component sends for a read or a write route goes
through `issuex`, built for the call from the workspace's resolved
configuration: the forge, the API URL, the credential the workspace's secrets
hold for the target, and the hub's outbound rules. FRG-FR-008 and FRG-FR-009
hold unchanged: `User-Agent: parleyd/<version>`, the proxy variables of the
hub's environment (`Options.Env`, never the process's), same-origin redirects
at most 10, a 30-second deadline, an 8 MiB body, one rate-limit retry within
the deadline. The six failure kinds of `issuex` map to FRG-FR-029's table
unchanged, the message is FRG-FR-030's, and it is scrubbed as FRG-FR-031 says.

With credential kind `none` a read is anonymous, whatever the hub's process
environment holds. Building the client never reads the process environment or
runs `git`.

### Reads and writes

Every read route (repository, issue list, issue thread, comments, pull
request, changed files, check runs, reviews) and every write route (create,
update and close an issue, comment, add and remove a label, ensure a label,
open a pull request) answers what it answers today, from `issuex`'s values.
A list is read one `issuex` page at a time; Parley's cursor stays Parley's and
carries the `issuex` position inside it, so FRG-FR-011's rules do not change.
A write records its one event when at least one request was sent for it
(FRG-FR-028), is not abandoned when its caller leaves (FRG-FR-026), and is
replayed by its idempotency key without a request (FRG-FR-027).

### Flows

- **Read.** An agent with `forge:read` calls `GET /workspaces/w/issues?limit=2`
  on a GitHub workspace; the hub resolves the workspace, builds the `issuex`
  client with the stored credential, reads one page, and answers `items` and
  `next_cursor`; a call with the cursor reads the next page; the fake forge saw
  `parleyd/<version>` and the stored token.
- **Write.** An agent with `forge:write` posts `POST /workspaces/w/issues` to a
  GitLab workspace; `issuex` creates the issue; the answer is `201` with the
  issue, and one `parley.forge.issue.create` event is recorded.

## Design Decisions

1. Parley keeps its routes, cursors, events, error mapping, scrubbing and
   response types, which are its contract, and `issuex` takes everything that
   differs between forges.
2. The hub's own GitHub and GitLab request and answer code is removed: kept
   beside `issuex`, a forge added to aflib would still need Parley changes.
3. Parley's cursor stays Parley's, carrying the `issuex` position inside it, so
   FRG-FR-011's rules (opaque, bound to route and parameters, `limit` equal to
   the cursor's size) do not change.
4. PRD 24 is four packages, in this order: 66 `forge_client_through_issuex`,
   67 `forge_resolution_by_registry`, 68 `forge_capabilities`, 69
   `forge_ingress_for_registered_forges` (the user's decision, all written in
   one run). The client comes first because it needs no behaviour the PRD does
   not define: resolution still knows two forges, and both are registered.
5. The `issuex` client is built for each call, from the call's resolution; the
   HTTP transport, with the proxy of the hub's environment, is built once when
   the component is bound and shared by every client. A workspace's credential
   is read on every call, so a client kept between calls would hold a stale
   one.
6. The response bodies are the contract. The hub maps `issuex`'s values to its
   own response types: a time `issuex` does not have is `null`, as today. A
   value a route answers today that `issuex` v0.10.0 does not expose (a merge
   method the forge does not report, a check run without a conclusion) blocks
   the task that needs it and is reported to aflib; the body is not changed to
   fit.
7. A page of a forge list holds at most 100 items. `limit` stays 1 to 200 with
   default 50; a limit over 100 reads an `issuex` page of 100 and the cursor
   continues after it. That is what GitHub and GitLab already answer for a
   page size over 100, so no answer changes.
8. A cursor issued before this package (page and size in Parley's own form) is
   refused like every cursor the route cannot read: `400 invalid_request`,
   `cursor is malformed or belongs to another query`. Cursors are not kept by
   callers across a hub upgrade.
9. The credential kind `basic` gives `issuex` its password as the token, as
   today. Which header carries the token to the forge is the forge adapter's.
10. Whether a write sent a request (FRG-FR-028) is counted at the hub's
    transport, for the call: `issuex` does not say how many requests an
    operation sent.
11. Close an issue stays the hub's sequence of FRG-FR-018 (comment, then set
    the state through an issue update), so its failure and event rules do not
    depend on a forge's own close operation. Ensure label is `issuex`'s ensure,
    whose "existed" answer is the route's `200` and whose creation is `201`.
12. The text limits (65,536 and 1,000,000) and the GitLab assignees rule stay
    in the hub's code here, unchanged; package 68 moves them to the forge's
    registration.

## Dependencies

- aflib PRD 03 (`aflib/docs/prd/03-make-issuex-embeddable-in-a-server.md`),
  released as aflib v0.10.0: lands first; Parley requires it by version, with
  no `replace`. When this package was written aflib was at v0.9.0 and PRD 03
  had no specification, so every `issuex` signature beyond the registry's
  entry point is unverified.
- Specs 41 `forge_reads` and 42 `forge_writes` (active): their code changes
  and their intent does not.
- ADR 06 (`docs/adr/06-load-the-secret-keys-before-the-stores-open.md`): the
  hub reads no process environment, which is why the client is built from
  explicit configuration.
- PRD §12 (`docs/prd/12_forge.md`): unchanged by this package.

## Verified External API

- `github.com/agent-fox-dev/aflib/issuex` v0.9.0, read in `aflib/issuex/*.go`
  at `9156b8c`: `RegisterAdapter(forge ForgeType, factory func(Options)
  (Client, error))`, `type ForgeType string`, `ErrUnsupportedForge`,
  `ErrAmbiguousForge`, and the operations of `Client` (`GetRepository`,
  `CreateIssue`, `ReadIssue`, `UpdateIssue`, `ListIssues`, `AddComment`,
  `ListComments`, `AddLabels`, `RemoveLabel`, `CreateLabel`,
  `CreatePullRequest`, `ReadPullRequest`, `ReadChangedFiles`, `GetPRState`,
  `GetCIChecks`, `GetPRReviews`).
- **Unverified**: the explicit configuration a client is built from, the paged
  reads with positions, the typed failure with its six kinds, the clearing
  issue update and the ensure-label answer. They are aflib PRD 03's and do not
  exist at v0.9.0; their signatures are taken from v0.10.0 when it is tagged.

## Glossary

- **registered forge**: a forge whose adapter is registered in `issuex`, known
  by its lower-case registration name.
- **position**: `issuex`'s opaque continuation of a paged read, carried inside
  Parley's cursor.
- **explicit configuration**: what an `issuex` client is built from; every
  value named by the hub, none read from the environment.
