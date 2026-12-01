# Errata: 67_forge_resolution_by_registry

Where the implementation of package 67
(`.specs/67_forge_resolution_by_registry`) differs from what the package says,
or settles what it leaves open. The package was implemented against aflib's
`issuex` v0.11.0 as tagged.

## The registry API

- The package's `external_apis` for the registry (`Lookup`, `DetectAPIURL`,
  `DetectHost`, `Forge.DefaultAPIURL` as a method) were guesses and do not
  exist. The tagged API is `issuex.Forges()`, the registered forges in
  registration order, and `issuex.Register(issuex.Forge)`, where `Forge`
  carries the rules as function fields: `RecognisesHost`,
  `RecognisesAPIURL` and `DefaultAPIURL`. Its own detection (`tellForge`)
  and host normalisation are unexported. The hub therefore applies the rule
  "exactly one registered forge recognises it" itself over `Forges()`
  (`recognisedBy` in `internal/forge/resolve.go`), and normalises a host
  itself (lower case, no port, no leading `www.`) before asking a forge's
  host rule, as `issuex` does.
- `forge.Kind` and `forge.APIURL` were not replaced by a new resolution, as
  step 2.8 and the check of REQ-2.4 say. They keep their names and
  signatures and are backed by the registry, so the rows of the existing
  kind and API URL tables run unchanged against the new code. The step of
  the kind setting is `forgeOf`, shared by `Resolve` and the diagnostic
  route's `describe`.
- A registered forge whose registration gives no `DefaultAPIURL`, on a
  workspace whose API URL setting is `""`, has no API URL. `Resolve`
  refuses it with `422` `forge_api_url_invalid` naming the setting to set
  (`forge_api_url`, or `upstream_forge_api_url` for the upstream), before
  the credential is read; the diagnostic route names the forge with
  `api_url: null`, as it reports a target it cannot resolve rather than
  refusing it. The error type is the one an invalid setting gets, since
  setting the API URL is what clears it.
- `issuex` would accept a forge registered under the name `unknown`, which
  the hub reports for a forge it cannot decide. The hub ignores such a
  registration: `forge.Kind` and the kind setting never decide it
  (`registered` in `internal/forge/resolve.go`), so it does not make a URL
  or host that one other forge recognises ambiguous, and the settings
  `forge_kind` and `upstream_forge_kind` refuse the value `unknown`.
- An IPv6 literal host is kept whole, in brackets, when a forge's host rule
  or default API URL is asked: cut at its first colon, `[::1]` named with
  `forge_kind` set would have sent the credential to `api.github.com`.

## testforge

- `testforge` is registered on import of `internal/forge/forgetest` by
  `forgetest.Register`, which registers a forge that speaks GitHub's API
  (GitHub's registration's `New`, operations and limits), recognises every
  host and API URL that holds its name, and whose default API URL on a
  host `h` is `https://h/<name>/api`. The fake serves it below
  `forgetest.TestForgePrefix` (`/testforge/api`), its repositories in
  `forgetest/store.go`, which task 1 changed although its `touches` do not
  list it.
- The check of REQ-1.4 registers a forge named `latecomer`. `issuex.Register`
  panics on a name registered twice and a registration cannot be undone, so
  the test names its forge `latecomer-<n>`, `n` from a counter of the test
  process; `go test -count=2` would otherwise panic.

## Tests

- `forgetest.Request` has no URL. The smoke test of the self-hosted GitLab
  path asserts the request's `Host` (`code.example.com`) and a `Path` below
  `/api/v4/` in place of a URL prefix.
- The check of REQ-3.2 is the same as the self-hosted GitLab path's, so that
  test was written with the resolution (task 2), not by the integration task.
- The rows of REQ-5.1 to REQ-5.3 passed before any change of task 3: the
  settings and the resolution already served a registered forge by name,
  and no code between the resolution and the `issuex` client falls back to
  GitHub for a name it does not know. Run against the tree before the
  resolution, all three failed with `422` `forge_unknown`.
- The testforge row of `TestIssueList` runs the test's own three queries
  rather than the check's `?limit=2`; every request of the row is asserted
  to reach `/testforge/api/repos/acme/widgets/issues`.
- Two rows the check of REQ-2.4 lists were not in the existing kind table;
  they were added beside its unchanged rows.
