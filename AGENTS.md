# Agent Instructions

@.specs/steering.md

## Orientation

Before changing code, read the ADRs in `docs/adr/` (decisions the code alone
does not show) and the errata in `docs/errata/NN_*.md` of the specs whose code
you change. Then work from the code: `go doc ./internal/<package>` gives a
package's API. Open the rest of `docs/` only to update it.

Read only files tracked by git. What `.gitignore` excludes is private.

## Specs

A spec package in `.specs/NN_name/` holds `prd.md`, `requirements.json` (EARS
criteria and their checks), `tasks.json` (the plan and its `test_commands`)
and `progress.json`, which only `speca` writes. Its `external_apis` may be
unverified: check them against the module version in `go.mod`.

## Checks

Between the tasks of a spec, run the package's gate:
`speca <package> --gate task`, or `--gate full` at the baseline, after the
integration task and on the merged tree. Do not swap in another target.

`make check` (gofmt, go vet, golangci-lint, go test) runs once on the merged
tree before the merge commit. Outside a spec it is the only gate.

## Git

Branch from `main` as `feature/<name>`; never commit to `main`. Use
conventional commits (`feat:`, `fix:`, `docs:`, `test:`, `chore:`), commit
only the files of the change, and add no `Co-Authored-By` or other AI
attribution. Push the branch, merge it into `main`, push `main`, and finish
on `main` with a clean tree and a short note of what was done and what
remains.

## Where documents go

- PRD: `docs/prd/NN_topic.md`, the Parley PRD split per section. Ask before
  adding a separate PRD.
- ADR: `docs/adr/NN-imperative-verb-phrase.md`, NN the next free number.
- Erratum: `docs/errata/NN_topic.md` for a divergence from spec NN; without
  a prefix for a project-wide one.
- Reference: `docs/api.md`, `docs/cli.md`, `docs/configuration.md`,
  `docs/architecture.md`. The steering directives say when each changes.
