# Errata: 68_forge_capabilities

Where the implementation of package 68 (`.specs/68_forge_capabilities`)
differs from what the package says, or settles what it leaves open. The
package was implemented against aflib's `issuex` v0.11.0 as tagged.

## The registry API

- The package's `external_apis` for a forge's capabilities (`Forge.BodyLimit`,
  `Forge.Supports`, `Lookup`) were guesses and do not exist. The tagged
  `issuex.Forge` carries them as fields: `MaxBodyLength` (code points),
  `AssigneesByName` and `Operations []issuex.Operation`. The hub finds the
  resolved forge's registration by name among `issuex.Forges()` with its
  existing `registration` (`internal/forge/resolve.go`), and a forge
  supports an operation when its `Operations` lists it (`supports` in
  `internal/forge/route.go`).
- A registration whose `MaxBodyLength` is zero or less has GitHub's limit,
  65,536, as `issuex` reads it (`bodyLimit` in `internal/forge/write.go`).
- `issuex`'s client refuses all three cases itself: a text over the limit
  (`*issuex.BodyLimitError`), an unlisted operation and an assignees-only
  update on a forge without assignees by name (`issuex.ErrUnsupportedForge`).
  None of these is an `*issuex.Error`, so before this package they were
  answered `500` had they been reached. The hub's own checks run first, at
  step 5, and give the `413`, `400` or `422`. The hub also leaves
  `assignees` out of the call itself, rather than leaving that to `issuex`.

## Operations and their names

- The operation of `GET /workspaces/:slug/forge/repository`,
  `GetRepository`, is missing from the package's list of the hub's words;
  it is "reading the repository".
- Closing an issue sends `AddComment` (only with a comment) and then
  `UpdateIssue`; it never sends `CloseIssue`, so a forge that lists
  `CloseIssue` but not `UpdateIssue` cannot close an issue through the
  hub. Reading a pull request and its state both send `ReadPullRequest`,
  not `GetPRState`.
- The issue thread declares reading an issue and listing comments, the two
  calls it makes, although `issuex`'s `ReadIssue` checks only `ReadIssue`.
- `GET /workspaces/:slug/forge` (the diagnostic route) has no target and
  declares no operation.

## A refusal at the call

- When `issuex` refuses an operation at the call as unsupported although
  the registration lists it, the hub answers `422` `forge_unsupported` with
  the message `the forge <name> does not support this operation`: where
  the refusal is answered, the route's operation in the hub's words is not
  at hand. A write that had already sent something records its event with
  `error_type` `forge_unsupported`.
- A forge client that cannot be built stays `500` `internal`, although
  `issuex.New` reports an unregistered forge as `ErrUnsupportedForge`: the
  build failure is marked (`errClientBuild` in `internal/forge/issuex.go`)
  and the mapping passes over it.

## Messages and tests

- The `400` of an assignees-only update now reads `the forge <name> does
  not take assignees by name: an update that sets only assignees has
  nothing to send`, on GitLab too, where it named GitLab before.
- `forgetest.Registration` and `forgetest.Register` take the operations the
  forge lacks (`lacks ...issuex.Operation`); every forge they register has
  testforge's rules: a limit of 1,000 characters and assignees not by
  name. `testforge` lacks the reviews of a pull request and opening a pull
  request.
- Because `testforge` cannot open a pull request, the `testforge` rows of
  the text-limit test run on every measured route except `POST /pulls`;
  that route is answered `forge_unsupported` there, which the check-order
  test asserts.
- The two tests the check of "GitHub and GitLab support every operation"
  names run on GitHub workspaces; GitLab registers every operation too, and
  its routes are covered by the GitLab rows of the read and write tests.
