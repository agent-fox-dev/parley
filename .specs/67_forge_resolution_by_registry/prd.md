---
spec_id: "67"
spec_name: "forge_resolution_by_registry"
title: "Resolve a workspace's forge from the registered forges"
status: "active"
created_at: "2026-11-30T17:42:25Z"
intent_hash: "d6cbea80d6e97ad00bbaa98d267f754c8ab4e7a698d8f40ef833bdfc3e907dc4"
contract_hash:
  requirements.json: "c7cdc27b5b8d51b71d2a27ccc2792e0d9b5403edc87d8917f5e8017b70b86fee"
  tasks.json: "da48c286bd7fb81b47a4c522dbe997adbcdcb669abac2efa480fd04ed8c94936"
schema_version: 3
source: "docs/prd/24_forge_client_from_aflib.md"
---

# Resolve a workspace's forge from the registered forges

## Intent

The hub decides which forge a workspace's remote lives on by looking for the
words `github` and `gitlab` in an API URL or a host, so a forge registered in
aflib's `issuex` is never chosen, and a self-hosted forge whose host does not
carry its product's name cannot be served. This package makes the hub resolve
the forge of a target from the forges registered in `issuex`, lets a workspace
name its forge with a setting, and reports the forge by its registered name,
so that every registered forge is reachable through the forge routes without a
change to Parley.

## Goals

1. A forge registered in `issuex` by a test package (`testforge`) is reported
   by `GET /workspaces/:slug/forge` and serves the read and write routes, with
   no production file of Parley naming it.
2. A self-hosted forge whose host and API URL name no forge is served once
   `forge_kind` names it.
3. A GitHub or a GitLab workspace resolves as today: the same forge, the same
   API URL, the same refusals, in every case the existing tests cover.
4. A workspace whose forge cannot be told answers `422 forge_unknown` with a
   message that names both settings that can decide it.

## Non-goals

- **Forge capabilities from the registration** (text limit, assignees by
  name, `422 forge_unsupported`). That is package 68 `forge_capabilities`;
  until it lands, a forge other than GitLab is held to the hub's GitHub rules
  (65,536 characters, assignees sent).
- **The webhook ingress for every forge.** That is package 69
  `forge_ingress_for_registered_forges`.
- **A third forge in production.** Which forges exist is aflib's; this package
  adds none.
- **Changing the forge routes, their parameters, or the `parley.forge.*` event
  names and metadata.** Only the set of forge names they can carry grows.

## Background

Package 66 `forge_client_through_issuex` makes every read and write go through
an `issuex` client built from the call's resolution; the forge it is built for
is the resolution's.

The resolution is `internal/forge/resolve.go`: `forge.Kind(setting, host)`
finds the words `github` and `gitlab`, `forge.APIURL(kind, setting, host)`
gives the default API URL (`https://api.github.com`, `https://<host>/api/v3`,
`https://<host>/api/v4`, and `/api/v4` appended to a GitLab setting that lacks
it), and `forge.Resolve` applies FRG-FR-005's order. `forge.ForgeKind`
(`types.go`) is `github`, `gitlab` or `unknown`. The diagnostic route is
`serveStatus` and `describe` in `status.go`. `Component.settings`
(`service.go`) reads the two forge settings of a workspace into
`forge.Settings`.

The workspace settings `forge_api_url` and `upstream_forge_api_url` are §4's
(`docs/prd/04_workspaces_and_forks.md`, §4.3.3), rows of `settingsTable` in
`internal/workspace/settings.go`; an enum key (`kindEnum`) refuses a value
outside its list with `must be one of [...]`, which the settings route answers
as `400 invalid_request` naming the key.

The checks are `go test ./... -count=1` and `golangci-lint run ./...`; the
shared test helpers are `internal/hubtest`, and the fake forge is
`internal/forge/forgetest`.

## Requirements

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

### The settings

`forge_kind` and `upstream_forge_kind` are new §4 settings: enum keys whose
values are `""` and the names of the registered forges, default `""`. Storing
any other value is `400` as for every enum key, naming the key; the error lists
the registered names. A stored value whose forge is no longer registered (after
an aflib downgrade) resolves to `422 forge_unknown` naming it.

### Flows

- **A new forge.** A test registers `testforge` in `issuex`; a workspace whose
  `forge_kind` is `testforge` reports `"forge": "testforge"`, and reads and
  writes through it.
- **A self-hosted forge.** A workspace whose remote is on `code.example.com`
  answers `422 forge_unknown`; once its `forge_kind` is `gitlab`, the
  diagnostic route reports `gitlab` with the API URL
  `https://code.example.com/api/v4`, and the issue list is read from there.

## Design Decisions

1. `forge_kind` and `upstream_forge_kind` are added (the user's decision): a
   self-hosted forge need not have its product's name in its host.
2. The values an enum of forges accepts are read from the registry when a
   value is checked, not when the hub is composed, so a forge registered later
   in the process counts.
3. The error of a refused value keeps the enum form, `must be one of [...]`,
   listing `""` first and then the registered names in registration order.
4. The forge is reported and recorded under its registered name; `unknown`
   stays the word for a target whose forge cannot be told, and is no forge's
   name.
5. A value naming two registered forges decides nothing, as today for a host
   that holds both words: the next step is asked.
6. For GitHub and GitLab the API URL is today's in every case: a GitLab API
   URL setting without `/api/v4` still gets it. For another forge the API URL
   is the setting without one trailing `/`, else the forge's default for the
   host.
7. The order of FRG-FR-005 is kept: the API URL setting is checked first, the
   remote must name a repository, and only then is the forge decided, so
   `forge_kind` does not rescue an invalid API URL or a remote that names no
   repository.
8. `testforge` is registered by a file of `internal/forge/forgetest`, which
   only tests import, and is served by the fake forge under its own path
   prefix.
9. §12 and §4 of the product PRD are updated to name registered forges where
   they name GitHub and GitLab (the user's decision in PRD 24).

## Dependencies

- Package 66 `forge_client_through_issuex`: the `issuex` client that is built
  from a resolution, and the aflib requirement in `go.mod`.
- Package 41 `forge_reads` (active): its resolution and its diagnostic route
  change; FRG-FR-005 is generalised from two forges to the registered ones.
- Package 11 `workspace_read_update_settings` (active): the settings table and
  the rule of an enum key.
- aflib v0.11.0 (aflib PRD 03, first released as v0.10.0), the version
  package 66 requires, for the registry's metadata.
- PRD §12 (`docs/prd/12_forge.md`) and §4
  (`docs/prd/04_workspaces_and_forks.md`): updated with this package.

## Verified External API

- `github.com/agent-fox-dev/aflib/issuex` v0.9.0, read in `aflib/issuex/*.go`
  at `9156b8c`: `RegisterAdapter(forge ForgeType, factory func(Options)
  (Client, error))`, `type ForgeType string`, `ErrUnsupportedForge`,
  `ErrAmbiguousForge`.
- **Unverified**: the registry's metadata (the list of registered forges in
  registration order, detection from an API URL and from a host, the default
  API URL of a host) and the registration that carries it. They are aflib PRD
  03's and do not exist at v0.9.0; their signatures are taken from v0.11.0, the version
  package 66 requires.

## Glossary

- **registered forge**: a forge whose adapter is registered in `issuex`, known
  by its lower-case registration name.
- **target**: the remote a forge route acts on, `origin` or `upstream`.
