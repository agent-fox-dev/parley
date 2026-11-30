# Reach every forge through aflib's forge client

## Intent

The hub is the forge client of each workspace (PRD §12), and has its own HTTP
client and its own GitHub and GitLab code for requests, answers and webhook
deliveries, so a forge added to aflib's `issuex` never reaches Parley. This
package makes the hub reach the forge only through `issuex`, so that every
forge registered there is available for reads, writes and webhook ingress
without a change to Parley, while the REST contract of §12 stays as it is for
the forges it already serves.

## Goals

1. For a GitHub or a GitLab workspace every forge route and the ingress answer
   as today, in status, body, `error_type`, message, events and recorded
   deliveries: the existing forge tests pass unchanged in what they assert.
2. A forge registered in `issuex` by a test package (`testforge`) is reported
   by `GET /workspaces/:slug/forge`, serves every read and write route it
   supports, and has its deliveries verified, reduced, recorded and relayed,
   with no file of Parley naming it.
3. The hub sends no forge credential it did not read from the workspace's
   secrets: with `GITHUB_TOKEN` and `GITLAB_TOKEN` in the hub's process
   environment, a workspace whose credential kind is `none` sends no
   `Authorization` header.
4. A self-hosted forge whose host and API URL name no forge is served once
   `forge_kind` names it.
5. A route whose operation the workspace's forge does not support answers
   `422 forge_unsupported` and sends nothing.

## Non-goals

- **A third forge in production.** Which forges exist is aflib's; this
  package adds none.
- **Changing the REST routes, their parameters, or the `parley.forge.*` event
  names and metadata.** Only the set of forge names they can carry grows.
- **Registering webhooks on the forge**: FRG-FR-034 stands.
- **Resolving GitLab assignees**: FRG-FR-017 stands, for every forge that does
  not take assignees by name.
- **Merging or closing pull requests through the hub.** `issuex` can; no route
  exposes it; that is a later PRD.

## Background

PRD §12 (`docs/prd/12_forge.md`) is implemented by specs 41 `forge_reads`, 42
`forge_writes` and 43 `forge_webhook_ingress` in `internal/forge` (about 5,600
lines plus tests); their errata are `docs/errata/41_forge_reads.md`,
`42_forge_writes.md` and `43_forge_webhook_ingress.md`.

The parts specific to a forge:

- `client.go`: the outbound rules of FRG-FR-008 and FRG-FR-009 (`parleyd/`
  user agent, proxy from the hub's environment, same-origin redirects,
  30-second deadline, 8 MiB body, one rate-limit retry) and the failure kinds
  FRG-FR-029 maps.
- `github.go`, `gitlab.go`, `issues.go`, `pulls.go`, `issue_write.go`,
  `label_write.go`, `pull_write.go`: the requests and the mapping of answers;
  `apiOf` and `writerOf` choose between the two.
- `resolve.go`: the forge kind from `forge_api_url` and the remote host, the
  default API URLs, the credential kind.
- `write.go`: `textLimit` (65,536 on GitHub, 1,000,000 on GitLab); the GitLab
  assignees refusal is in `issue_write.go`.
- `ingress.go`, `github_hook.go`, `gitlab_hook.go`, `reduce.go`,
  `hook_event.go`: the scheme by header, verification, identity, and the
  FRG-FR-040 mapping.
- `types.go`: `ForgeKind` is `github`, `gitlab` or `unknown`.

The parts that are not, and stay: the routes and their check order
(FRG-FR-002), access and task forks (FRG-FR-001, FRG-FR-007), cursors
(`page.go`, FRG-FR-011), events (FRG-FR-028), the error mapping and scrubbing
(FRG-FR-029 to FRG-FR-031), idempotency keys, the webhook secret routes, and
the delivery log and its retention.

The workspace settings `forge_api_url` and `upstream_forge_api_url` are §4's
(`docs/prd/04_workspaces_and_forks.md`, §4.3.3). Parley does not depend on
aflib today. ADR 06 rules that the hub reads no process environment
(`Options.Env` is its only source, so tests run hubs with environments of their
own in parallel). aflib's module versions (`modernc.org/sqlite` v1.63.0,
`modernc.org/libc` v1.80.1, `github.com/google/uuid` v1.6.0) match Parley's
`go.mod`. The checks are `go test ./... -count=1` and `golangci-lint run ./...`;
the shared test helpers are `internal/hubtest`.

## Requirements

### One forge client

Every request the forge component sends goes through `issuex`, built from the
workspace's resolved configuration: the forge, the API URL, the credential the
workspace's secrets hold for the target, and the hub's outbound rules.
FRG-FR-008 and FRG-FR-009 hold unchanged: `User-Agent: parleyd/<version>`, the
proxy variables of the hub's environment (`Options.Env`, never the process's),
same-origin redirects at most 10, a 30-second deadline, an 8 MiB body, one
rate-limit retry within the deadline. The six failure kinds of `issuex` map to
FRG-FR-029's table unchanged, and messages are scrubbed as FRG-FR-031 says.

With credential kind `none` a read is anonymous, whatever the hub's process
environment holds. Building the client never reads the process environment or
runs `git`.

### Forge resolution

The forge of a target is resolved in this order, the first failure winning as
FRG-FR-005 says:

1. The setting `forge_kind` (origin) or `upstream_forge_kind` (upstream), when
   not empty, names the forge.
2. Else an API URL setting that names exactly one registered forge decides.
3. Else a remote host that names exactly one registered forge decides.
4. Else the forge is unknown: `422 forge_unknown`, the message naming
   `forge_kind` and the API URL setting as the settings to set.

The default API URL of a host is the resolved forge's own; an API URL setting,
when set, wins. `GET /workspaces/:slug/forge` reports the forge's registered
name in `forge` (and in `upstream.forge`), or `unknown`.

`forge_kind` and `upstream_forge_kind` are new §4 settings: enum keys whose
values are `""` and the names of the registered forges, default `""`. Storing
any other value is `400` as for every enum key, naming the key; the error lists
the registered names. A stored value whose forge is no longer registered (after
an aflib downgrade) resolves to `422 forge_unknown` naming it.

### Forge capabilities

What depends on the forge comes from its registration:

- **Text limit** (FRG-FR-024): the limit is the forge's; the
  `413 payload_too_large` message names the field, its length and that limit.
  GitHub stays 65,536 and GitLab 1,000,000.
- **Assignees** (FRG-FR-017): on a forge that does not take assignees by name,
  `assignees` is not sent on create or update, and an update that sets only
  `assignees` is `400 invalid_request`.
- **Unsupported operation**: a route whose operation the forge does not
  support answers `422`, `error_type: forge_unsupported`, with a message
  naming the forge and the operation; nothing is sent and no event is
  recorded. The check is step 5 of FRG-FR-002.

### Ingress for every forge

`POST /hooks/forge/:slug` keeps FRG-FR-035 to FRG-FR-039, with step 2 of
FRG-FR-036 becoming: the forges resolved for the workspace's origin and, for a
carry-patch workspace, upstream are asked in that order whether the delivery's
headers are theirs; when neither resolves, every registered forge is asked in
registration order (GitHub, GitLab, then the rest); the first that recognises
it takes the delivery; none → `401` with the one message of FRG-FR-037.
Resolving these forges reads settings only and never contacts the forge.

The steps after it are unchanged, with the forge's own rules: a scheme that
authenticates by headers (GitLab's token) is checked before the body is read;
the body is at most 1 MiB; signatures compare in constant time; every `401` has
the same message; the id and event name rules of step 6 hold; reduction gives
the outcomes of FRG-FR-038. Each forge-neutral event becomes the
`parley.forge.*` event of the same kind and action with today's metadata and
cuts (title 256 bytes, label 1,024 bytes, at most 100 labels, at most 100 label
events a delivery). The delivery is recorded under the forge's registered name.

### Flows

- **Read.** An agent with `forge:read` calls `GET /workspaces/w/issues?limit=2`
  on a GitHub workspace; the hub resolves the workspace, builds the `issuex`
  client with the stored credential, reads one page, and answers `items` and
  `next_cursor`; a call with the cursor reads the next page; the fake forge saw
  `parleyd/<version>` and the stored token.
- **Write.** An agent with `forge:write` posts `POST /workspaces/w/issues` to a
  GitLab workspace; `issuex` creates the issue; the answer is `201` with the
  issue, and one `parley.forge.issue.create` event is recorded.
- **Ingress.** A GitHub delivery signed with the workspace secret is posted to
  `/hooks/forge/w`; `issuex` recognises, verifies and reduces it; it is
  recorded and relayed as `parley.forge.issue.labeled`; the same id again is
  answered `duplicate`.
- **A new forge.** A test registers `testforge` in `issuex`; a workspace whose
  `forge_kind` is `testforge` reports `"forge": "testforge"`, reads and writes
  through it, gets `422 forge_unsupported` for an operation `testforge` does
  not support, and has its deliveries relayed.

## Design Decisions

1. Parley keeps its routes, cursors, events, error mapping, scrubbing and
   delivery log, which are its contract, and `issuex` takes everything that
   differs between forges.
2. The hub's own GitHub and GitLab request, answer and payload code is
   removed: kept beside `issuex`, a forge added to aflib would still need
   Parley changes.
3. `forge_kind` and `upstream_forge_kind` are added (the user's decision): a
   self-hosted forge need not have its product's name in its host.
4. An unsupported operation is `422 forge_unsupported` (the user's decision),
   beside the other forge-configuration refusals.
5. The ingress asks the workspace's own forges first (the user's decision),
   since Gitea and Forgejo also send GitHub's signature header; GitHub and
   GitLab workspaces answer as today.
6. Parley's cursor stays Parley's, carrying the `issuex` position inside it, so
   FRG-FR-011's rules (opaque, bound to route and parameters, `limit` equal to
   the cursor's size) do not change.
7. The PRD is saved as `docs/prd/24_forge_client_from_aflib.md` (the user's
   decision), and §12 and §4 are updated to name registered forges where they
   name GitHub and GitLab.
8. The work is five areas, more than one package; `spec` splits it, the forge
   client and resolution first.

## Dependencies

- aflib PRD 03 (`aflib/docs/prd/03-make-issuex-embeddable-in-a-server.md`),
  released as aflib v0.10.0: lands first; Parley requires it by version, with
  no `replace`.
- Specs 41 `forge_reads`, 42 `forge_writes`, 43 `forge_webhook_ingress`
  (active): their code changes and their intent does not; FRG-FR-005,
  FRG-FR-017, FRG-FR-024, FRG-FR-036 step 2 and FRG-FR-040 are generalised
  from two forges to the registered ones.
- ADR 06 (`docs/adr/06-load-the-secret-keys-before-the-stores-open.md`): the
  hub reads no process environment, which is why the client is built from
  explicit configuration.
- PRD §12 (`docs/prd/12_forge.md`) and §4 (`docs/prd/04_workspaces_and_forks.md`):
  updated with this package.

## Verified External API

- `github.com/agent-fox-dev/aflib/issuex` v0.9.0, read in `aflib/issuex/*.go`
  at `9156b8c`: `RegisterAdapter(forge ForgeType, factory func(Options)
  (Client, error))`, `type ForgeType string`, `ErrUnsupportedForge`,
  `ErrAmbiguousForge`.
- **Unverified**: the explicit configuration, paged reads with positions, the
  six failure kinds, the registry's metadata (name, detection, default API URL,
  body limit, assignees by name, supported operations, registration order) and
  the webhook scheme (recognise, verify, identity, reduce). They are aflib PRD
  03's and do not exist at v0.9.0; their signatures are taken from v0.10.0
  when it is tagged.

## Glossary

- **registered forge**: a forge whose adapter is registered in `issuex`, known
  by its lower-case registration name.
- **forge-neutral event**: what `issuex` reduces a delivery to, before the hub
  names it `parley.forge.*`.
- **position**: `issuex`'s opaque continuation of a paged read, carried inside
  Parley's cursor.
