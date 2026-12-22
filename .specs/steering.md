# Steering Directives

Rules for every agent and skill that works on Parley.

## Code

- Go module `github.com/agent-fox-dev/parley` (`go 1.27`); lint configuration
  is `.golangci.yml`. The product PRD is in `docs/prd/`.
- Parley runs on Linux and macOS. Windows is best effort.
- Before writing a function, look for it in the codebase, then in the modules
  `go.mod` already requires, then in the standard library. Add a dependency
  last.
- A comment gives the reason. Where a decision is the reason, cite its ADR;
  never cite a spec or requirement id.

## Tests

- Organise tests by behaviour. A file is named for the area of code it tests
  (`create`, `sync`, `access`), a test for the behaviour it checks
  (`TestCreate_RejectsADuplicateSlug`). The variants of one behaviour are one
  table-driven test. No per-spec, smoke, property or phase files, and no spec
  or test-case ids (`TS_01_17`, `01-REQ-4.1`) in names or comments.
- Test each behaviour once, where it lives: a handler through the router, a
  store or pure function directly. Keep `test/e2e` (a real hub, a built
  binary) for what only that layer proves. Test code stays near the size of
  the code it tests.
- Do not test artefacts: an import graph, a build tag, a struct's fields, that
  a helper exists, or what a document says.
- Use the shared helpers, plus one helpers file per package for what is its
  own. Create another package's tables with its schema function, not a copy of
  its DDL. `go doc -all` on each lists its API:
  - `internal/hubtest`: a running hub (`Start`, `StartWith`, `Serve`), its
    users, keys, orgs, workspaces and agents, restarts, manual maintenance
    passes, `Eventually`, and readers of answers (`ErrorOf`, `ErrorType`,
    `Decode`). A test that depends on a maintenance pass uses
    `ManualMaintenance`.
  - `internal/clock/clocktest`: a clock the test controls
    (`hubtest.JobClock`).
  - `internal/gitrepo/gitrepotest`: commits and bare repositories.
- The map from a spec's test ids to the tests that cover them goes in the
  commit message of the task, not in the code.

## Documentation

Update the docs in the change that makes them wrong.

| What changed | Update |
|---|---|
| REST API | `docs/api.md` |
| CLI commands or flags | `docs/cli.md` |
| Config keys or env vars | `docs/configuration.md` |
| Architecture, package layout, data flow | `docs/architecture.md` or an ADR |
| Setup or quick start | `README.md` |

`make doc` writes `go doc -all` of the public packages, `cmd/parley` and
`cmd/parleyd`, to `docs/generated/`. Run it when their doc comments change,
commit the result, and never edit those files by hand.
