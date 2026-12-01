---
spec_id: "68"
spec_name: "forge_capabilities"
title: "Take what depends on the forge from its registration"
status: "active"
created_at: "2026-11-30T17:42:25Z"
intent_hash: "7b45fd27dda2729bfc30473cc630f1648b5490cb4a7daa33a88003aba10a6676"
contract_hash:
  requirements.json: "7f4d35212efcabf1f07b17fb8dd7b7a793e5a4ccb5ea61a9c6349da9a23751e2"
  tasks.json: "cb6044a9e35eb1683a81194ca650ff91b35ac2b2d472e7e6913e83e797e981d7"
schema_version: 3
source: "docs/prd/24_forge_client_from_aflib.md"
---

# Take what depends on the forge from its registration

## Intent

Some rules of the forge write routes depend on the forge: how long a text may
be, whether assignees are given by name, and which operations exist at all.
The hub knows these for GitHub and GitLab in its own code, so a forge
registered in aflib's `issuex` is held to GitHub's rules. This package makes
the hub take each of them from the forge's registration, and refuse a route
whose operation the forge does not support before anything is sent, so that a
registered forge is served by its own rules without a change to Parley.

## Goals

1. The text limit of a write is the forge's: GitHub stays 65,536 and GitLab
   1,000,000, and `testforge` is held to the limit it registers.
2. On every forge that does not take assignees by name, `assignees` is not
   sent, and an update that sets only `assignees` is `400 invalid_request`.
3. A route whose operation the workspace's forge does not support answers
   `422 forge_unsupported`, sends nothing and records no event.
4. For a GitHub or a GitLab workspace every write route answers as today.

## Non-goals

- **Resolving assignees to user ids.** FRG-FR-017 stands, for every forge that
  does not take assignees by name.
- **The webhook ingress for every forge.** That is package 69
  `forge_ingress_for_registered_forges`.
- **New operations or routes.** No route is added; merging or closing a pull
  request through the hub is a later PRD.
- **Changing a route's parameters, its other refusals or its event.**

## Background

Package 66 `forge_client_through_issuex` sends every forge request through
`issuex`; package 67 `forge_resolution_by_registry` resolves the forge of a
target to a registered forge's name (`forge.Resolution`).

What depends on the forge in the hub's code today:

- `textLimit` and `limitTexts` in `internal/forge/write.go`: 1,000,000 for
  GitLab, 65,536 for every other forge; the `413 payload_too_large` message is
  `<field> is <n> characters long; the forge takes at most <limit>`.
- The assignees rule in `internal/forge/issue_write.go`: on GitLab,
  `assignees` is dropped on create and update, and an update whose only field
  is `assignees` is `400 invalid_request`.
- Nothing asks whether a forge supports an operation: GitHub and GitLab
  support every one the routes use.

A forge route runs its steps in the order of FRG-FR-002 (`Route` in
`internal/forge/route.go`): `Params` before the forge is resolved, `Check`
after it, then `Serve`. A write route (`writeRoute` in `write.go`) puts the
text limits, the forge-kind rules and the credential check in `Check`
(`docs/errata/42_forge_writes.md`). The refusals of the forge configuration
are `422` with `error_type` `forge_api_url_invalid`, `forge_unknown` and
`forge_credential_missing` (`types.go`, `errors.go`).

The checks are `go test ./... -count=1` and `golangci-lint run ./...`; the
shared test helpers are `internal/hubtest`, the fake forge and `testforge` are
`internal/forge/forgetest`.

## Requirements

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

### Flows

- **A forge without an operation.** A workspace whose `forge_kind` is
  `testforge` reads its issues; `GET /workspaces/w/pulls/1/reviews`, an
  operation `testforge` does not support, answers `422 forge_unsupported`
  naming `testforge`, and the fake forge saw no request for it.

## Design Decisions

1. An unsupported operation is `422 forge_unsupported` (the user's decision),
   beside the other forge-configuration refusals.
2. The check is the first rule of step 5 of FRG-FR-002, before the text limit
   and the assignees rule, and before the credential check of a write (step
   6): a write to a forge that cannot do it is `forge_unsupported` also when
   its text is too long or the workspace has no credential, since neither a
   shorter text nor a credential would help.
3. A route that needs several operations (close an issue: comment and update;
   the issue thread: issue and comments) is refused when any of them is not
   supported, before the first is sent, so no write is left half done.
4. The message is `the forge <name> does not support <operation>`, the
   operation named in the hub's words for the route (`listing reviews`,
   `opening a pull request`), not by an `issuex` identifier.
5. The diagnostic route `GET /workspaces/:slug/forge` does not list the
   supported operations: the routes and their parameters do not change, and a
   caller learns it from the refusal.
6. `testforge` registers a text limit of 1,000 characters, assignees not by
   name, and every operation except the reviews of a pull request and opening
   a pull request, so that each rule has a forge that is neither GitHub nor
   GitLab to be shown on.
7. `issuex` refuses a text over the forge's limit too; the hub's check runs
   first, at step 5, and gives the `413`, so the caller sees the hub's message
   and nothing is counted as sent.

## Dependencies

- Package 67 `forge_resolution_by_registry`: the resolution that names a
  registered forge, and `testforge`.
- Package 42 `forge_writes` (active): its text limits and its assignees rule
  change; FRG-FR-017 and FRG-FR-024 are generalised from two forges to the
  registered ones.
- aflib v0.11.0 (aflib PRD 03, first released as v0.10.0), the version
  package 66 requires, for the registry's metadata.
- PRD §12 (`docs/prd/12_forge.md`): updated with this package.

## Verified External API

- `github.com/agent-fox-dev/aflib/issuex` v0.9.0, read in `aflib/issuex/*.go`
  at `9156b8c`: `ErrUnsupportedForge`, `type ForgeType string`.
- **Unverified**: the registry's metadata of a forge (the body limit, whether
  assignees are given by name, the operations it supports). They are aflib PRD
  03's and do not exist at v0.9.0; their signatures are taken from v0.11.0, the version
  package 66 requires.

## Glossary

- **registered forge**: a forge whose adapter is registered in `issuex`, known
  by its lower-case registration name.
- **operation**: one thing `issuex` can do on a forge, such as listing the
  reviews of a pull request; a forge's registration says which it supports.
