---
spec_id: "69"
spec_name: "forge_ingress_for_registered_forges"
title: "Receive the webhook deliveries of every registered forge"
status: "active"
created_at: "2026-11-30T17:42:25Z"
intent_hash: "f1e36dc75697ab2fa6a1cb8f3aad67a6bc75a3c71eba20bde501e177c1308472"
contract_hash:
  requirements.json: "e27882c91c4865222225eef22c4a115c284d0179ed78e82cf3e161308a39c9e8"
  tasks.json: "c5d18c803a999713b37ecb0683e3dcf4825be329ffa56cc6225511e73a2f3811"
schema_version: 3
source: "docs/prd/24_forge_client_from_aflib.md"
---

# Receive the webhook deliveries of every registered forge

## Intent

The hub's webhook ingress tells a GitHub delivery from a GitLab one by a
header, verifies each with its own code and maps each forge's payloads to hub
events itself, so the deliveries of a forge registered in aflib's `issuex` are
refused. This package makes the ingress ask the registered forges whose
delivery it holds, and verify and reduce it by that forge's own rules, so that
every registered forge's deliveries are recorded and relayed as
`parley.forge.*` events without a change to Parley, while GitHub and GitLab
deliveries are answered, recorded and relayed as they are today.

## Goals

1. For a GitHub or a GitLab delivery the ingress answers as today, in status,
   body, `error_type`, message, events and recorded delivery: the existing
   ingress, reduction and delivery tests pass unchanged in what they assert.
2. A delivery of `testforge`, a forge registered in `issuex` by a test
   package, is verified, reduced, recorded under the name `testforge` and
   relayed, with no production file of Parley naming it.
3. A workspace's own forges are asked first, so a forge that sends another
   forge's signature header has its deliveries taken by the right forge.
4. No file of `internal/forge` outside its tests reads a GitHub or GitLab
   webhook header or payload.

## Non-goals

- **Registering webhooks on the forge**: FRG-FR-034 stands.
- **Changing the `parley.forge.*` event names and metadata, the delivery log,
  its retention, or the webhook secret routes.** Only the set of forge names a
  delivery and an event can carry grows.
- **Changing the ingress's refusals, their order or their messages**
  (FRG-FR-035 to FRG-FR-039), beyond step 2 of FRG-FR-036.
- **A third forge in production.** Which forges exist is aflib's.

## Background

Package 43 `forge_webhook_ingress` implements §12's ingress in
`internal/forge`:

- `ingress.go`: `Component.Ingress` and `ingest` decide in FRG-FR-036's order.
  The scheme is GitHub when `X-Hub-Signature-256` is present, else GitLab when
  `X-Gitlab-Token` is; a GitLab token is compared before the body is read; the
  body is at most 1 MiB (`readDelivery`); `deliveryHeaders` and
  `validDeliveryID` give the id and the event name.
- `reduce.go`: `forge.Reduce(kind, event, body, repos)` gives the outcome
  (`relayed`, `ignored`, `repository_mismatch`, `malformed`) and the events;
  `github_hook.go` and `gitlab_hook.go` are FRG-FR-040's mappings.
- `hook_event.go`: `HookEvent` and its `input`, which names the event
  `parley.forge.*` with its metadata and cuts (title 256 bytes, label 1,024
  bytes, at most 100 labels, at most 100 label events a delivery).
- `delivery.go`: `Component.RecordDelivery(ctx, slug, kind, deliveryID,
  eventName, body)` reduces and records the delivery with its events in one
  transaction, the forge stored as `forge.ForgeKind`.

Package 67 `forge_resolution_by_registry` resolves the forge of a target from
the settings `forge_kind` and `upstream_forge_kind`, the API URL settings and
the remote's host, to a registered forge's name; package 66
`forge_client_through_issuex` requires aflib in `go.mod`.

The checks are `go test ./... -count=1` and `golangci-lint run ./...`; the
shared test helpers are `internal/hubtest`, and `testforge` is registered by
`internal/forge/forgetest`.

## Requirements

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

- **Ingress.** A GitHub delivery signed with the workspace secret is posted to
  `/hooks/forge/w`; `issuex` recognises, verifies and reduces it; it is
  recorded and relayed as `parley.forge.issue.labeled`; the same id again is
  answered `duplicate`.
- **A new forge.** A workspace whose `forge_kind` is `testforge` has a
  `testforge` delivery recorded under `testforge` and relayed.

## Design Decisions

1. The ingress asks the workspace's own forges first (the user's decision),
   since Gitea and Forgejo also send GitHub's signature header; GitHub and
   GitLab workspaces answer as today.
2. The forges resolved for the workspace are asked first; the registered
   forges not asked yet follow in registration order, also when a target
   resolved. Today a workspace on GitHub takes a delivery that carries
   GitLab's token, and the existing ingress tests assert it
   (`TestIngress_RecordsAnAuthenticatedDeliveryOfEitherForgeAndAnswersItsOutcome`),
   so asking only the resolved forges would break goal 1. What changes is the
   order alone: a delivery that carries the headers of two forges is taken by
   the workspace's own forge, where today GitHub's header always wins.
3. A target resolved for the ingress needs no credential and no valid remote
   beyond what names the forge: the resolution reads the workspace record and
   its settings, never its secrets other than the webhook secret, and sends
   nothing.
4. Webhook verification and reduction are the forge adapter's (aflib PRD 03);
   the hub keeps the order of the steps, the body limit, the one `401`
   message, the comparison of the repository with origin and upstream, the
   outcome, the event names and their cuts, and the delivery log.
5. A failure of `issuex` to give the id or the event name (a missing id, an id
   that is not 1 to 255 printable ASCII characters, a missing event name) is
   the `400 invalid_request` of FRG-FR-036 step 6, with today's messages.
6. A forge-neutral event of a kind or an action the hub has no
   `parley.forge.*` name for is dropped; a delivery left with no events is
   `ignored`.
7. The size cuts on event fields stay the hub's (aflib PRD 03, decision 6):
   they are its event-size policy.
8. `testforge` recognises a delivery by the header `X-Testforge-Token`, which
   must equal the secret and authenticates by headers alone, takes its id from
   `X-Testforge-Delivery` and its event name from `X-Testforge-Event`, and
   reduces a small JSON form of its own to the forge-neutral events.

## Dependencies

- Package 67 `forge_resolution_by_registry`: the resolution of a workspace's
  forges from its settings, and `testforge`.
- Package 43 `forge_webhook_ingress` (active): its ingress, reduction and
  mappings change; FRG-FR-036 step 2 and FRG-FR-040 are generalised from two
  forges to the registered ones.
- aflib v0.11.0 (aflib PRD 03, first released as v0.10.0), the version
  package 66 requires, for the webhook scheme of a forge.
- PRD §12 (`docs/prd/12_forge.md`): updated with this package.

## Verified External API

- `github.com/agent-fox-dev/aflib/issuex` v0.9.0, read in `aflib/issuex/*.go`
  at `9156b8c`: `RegisterAdapter(forge ForgeType, factory func(Options)
  (Client, error))`, `type ForgeType string`. It has no webhook code.
- **Unverified**: the webhook scheme of a registered forge (recognise a
  delivery by its headers, whether it authenticates by headers alone, verify,
  the id and the event name, reduce to the repository path, the sender and the
  forge-neutral events). It is aflib PRD 03's and does not exist at v0.9.0;
  its signatures are taken from v0.11.0, the version
  package 66 requires.

## Glossary

- **registered forge**: a forge whose adapter is registered in `issuex`, known
  by its lower-case registration name.
- **delivery**: one webhook request a forge sends.
- **forge-neutral event**: what `issuex` reduces a delivery to, before the hub
  names it `parley.forge.*`.
