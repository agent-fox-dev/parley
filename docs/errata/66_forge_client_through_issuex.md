# Errata: 66_forge_client_through_issuex

Where the implementation of package 66
(`.specs/66_forge_client_through_issuex`) differs from what the package says,
or settles what it leaves open. The package was implemented against aflib's
`issuex` v0.11.0 as tagged. Where the tagged API behaves differently from
what a criterion's check expected, the code follows the tagged API. No test
row was dropped: a row whose outcome changed still runs and asserts what the
hub answers now.

## How the hub builds and calls issuex

- `forge.ClientOptions` and `forge.Deps.Client` were kept as the options of
  the issuex clients, not deleted as step 4.4 says. They moved from the
  deleted `client.go` to `internal/forge/issuex.go`, where `Sleep` is now
  `Wait`. The tests that set `d.Client.*` (`status_test.go`,
  `issues_test.go`, `write_test.go`, `test/e2e/forge_read_test.go`) did not
  change for it. Deleted: `forge.Client`, `NewClient`, `Request`,
  `Response`, `Decode`, `Failure` and `FailureKind` with its kinds,
  `Component.Client`, `Call.Client`, `Call.Get`, `Call.send`,
  `Call.sendJSON`, the `writer` interface with `writerOf`, `github.go`,
  `gitlab.go`, and `getJSON` and `getJSONResponse` in `issues.go`.
- `Bind` builds one transport: the test's round tripper, or a copy of
  `http.DefaultTransport`. An `*http.Transport` gets the proxy of the hub's
  environment (`proxyFunc`). The transport is wrapped by a counting round
  tripper that has no `CloseIdleConnections`. `Component.newClient` builds
  an issuex client for each call from the resolution alone: forge, API URL,
  the token (none for credential `none`, the password for `basic`),
  `parleyd/<version>`, the shared transport, and the hub's clock, wait,
  deadline and body limit. `Call.Forge` returns that client with a context
  that the caller's leaving does not end, which carries the call's request
  count. This applies to reads as well as writes, as the hub's own client
  did (`context.WithoutCancel`). A client that cannot be built is a 500
  `internal`, logged with the slug and with no token
  (`TestForgeRoute_AnswersAClientThatCannotBeBuiltAsInternal`).
- Whether a write sent a request is counted at that transport, through the
  request's context (`serveWrite` reads `call.sent`). A request whose
  connection fails is counted. A write that issuex refuses before sending
  counts 0 and records no event.
- `MapError` maps an `*issuex.Error`, or an error that wraps one, and
  nothing else. Its table, messages and scrubbing are the hub's as before.
  For an unreadable answer or a redirect that was not followed, the message
  ends with issuex's cause. `errors.go`'s `forgeMessage` still reads the
  `message` or `error` member of a forge's error body. That is the hub's
  error mapping, which the package keeps (Design Decision 1).
- An error that is no forge failure is returned as
  `forge call of <slug>: …`, so that the internal-error log names the
  workspace (`TestForgeRoute_AnswersAnErrorThatIsNoForgeFailureAsInternal`).
- The test probe routes (`helpers_test.go`) read the repository through
  `call.Forge` and have two test-only hooks: `?forge=<kind>` sets the
  resolution's forge, and `?fail` makes `Serve` fail with an error that is
  no forge failure. The rows of `route_test.go` are unchanged.
- `internal/forge/forgetest` is unchanged: it answers every request issuex
  sends for a hub route.
- Files changed outside the tasks' touches: `export_test.go`
  (`NewClientFor`), `test/e2e/forge_read_test.go` (GitLab's header, below),
  and `issues.go` (its `getJSON` helpers deleted). `TestCreateIssue_*`
  belongs to the open-pull-request and write criterion of task 4, but was
  adjusted in task 3, which moved the issue create.
- A search of `internal/forge` for forge request paths and answer fields
  (`"/repos/`, `/projects/`, `/merge_requests`, `html_url`, `web_url`,
  `per_page`, `api/v4`), outside the tests and the webhook files, finds only
  the hub's own route patterns, its response types and `resolve.go`, which
  appends `/api/v4` to a GitLab API URL as forge resolution has always done.

- `readCredential` (`resolve.go`) trims white space around each forge
  secret it reads (the PAT, the user name and the password). issuex trims
  the token it sends, and the hub scrubs error messages with the
  resolution's token, so the two must be the same value: a token stored
  with a newline was otherwise sent trimmed and echoed back unscrubbed
  (the `padded` workspace of `TestForgeRoute_LetsNoForgeCredentialOut`).

## Rate limits follow issuex

- issuex waits one second past the forge's stated wait. `Retry-After: 2`
  waits 3 s, a reset 3 s ahead 4 s, `Retry-After: 0` 1 s and a GitLab
  `RateLimit-Reset` 1 s ahead 2 s. The `2 s` that the check of the rate-limit
  retry names is asserted as 3 s
  (`TestForgeRoute_RetriesOnceAfterTheStatedWaitOfARateLimit`).
- `Retry-After` answers the forge's stated wait, not issuex's: `MapError`
  answers `RetryAfter − 1 s`, rounded up to whole seconds and never below
  0. The values the package names hold (31, 3600, 120, 5, a reset 44.5 s
  ahead 45, a past reset 0) (`TestForgeRoute_FailsARateLimitItCannotWaitFor`,
  `TestForgeRoute_AnswersAForgeFailureAsItsHubError`).
- Whether a wait fits in what is left of the deadline is judged on the wall
  clock, not the injected clock. The row "a wait past what the request left
  of its deadline" therefore uses a 3 s deadline and a forge answer delayed
  1.5 s, with `Retry-After: 1` (a 2 s wait). It is answered 429 after 1
  request, with `Retry-After: 1`.
- A 403 that states only `Retry-After` is a refusal: 502 `forge_forbidden`
  after 1 request, where the hub waited and retried.
- On GitHub, issuex reads the reset from `X-RateLimit-Reset` only. A GitHub
  429 with only `RateLimit-Reset` states no wait and is answered 429
  without a retry. A GitLab row shows `RateLimit-Reset` being waited out.
- `Retry-After: 30` waits 31 s, which is past the 30 s deadline, so it is
  answered 429 `forge_rate_limited` after 1 request, where the hub retried.
- Untested: one deadline now bounds the whole answer, both attempts and the
  wait between them, where the hub gave each attempt its own. A wait that
  fails (`ClientOptions.Wait` returns an error) gives the rate-limit error,
  429, where the hub answered 504 `forge_timeout`.

## Requests issuex sends differently

- GitLab gets its token as `PRIVATE-TOKEN`, not `Authorization: Bearer`.
  `TestForgeRoute_SendsItsVersionAndTheCredentialsToken`,
  `TestCreateIssue_CreatesTheIssueWithTheFieldsThatAreSet` and
  `test/e2e/forge_read_test.go`'s
  `TestForgeRead_AnAgentInATaskForkReadsTheParentsForge` expect
  `Private-Token` for GitLab.
- An issue create always sends `body` on GitHub and `description` on GitLab,
  as `""` when the request sets none
  (`TestCreateIssue_CreatesTheIssueWithTheFieldsThatAreSet`).
- A GitHub pull request create always sends `body`, as `""` when the
  request sets none (`TestOpenPull_OpensItWithTheHeadAsGivenAndTheDraftAsAsked`,
  rows "GitHub, no draft" and "GitHub, draft false"). Untested: a GitLab
  merge request create always sends `description`, `""` included.
- An issue list of every state sends `state=all` to GitLab (`TestIssueList`).
- The answers and the fake's state did not change in any of these.
- The old proxy row "HTTP_PROXY carries a plain request" cannot run through
  a route, because a forge API URL must be https. It became "HTTP_PROXY
  carries no TLS request": the forge is contacted directly and answers 200
  (`TestForgeRoute_SendsThroughTheProxyTheHubsEnvironmentNames`).
- `issuex.Error`'s cause is unexported. The `MapError` rows for a refused
  connection and a timeout are built without a cause and assert the exact
  messages "the forge could not be reached" and "the forge did not answer
  within the request's deadline"
  (`TestMapError_BuildsTheMessageFromTheForgesAnswer`).

## Cursors carry issuex's position

- `forge.Position` is `{at, size}`: issuex's position and the page size it
  was read with. A forge page holds at most 100 items, and a first page
  reads `min(limit, 100)`. With a cursor, a limit is compared by the page
  size it reads, `min(limit, 100)`: a limit over 100 repeated with the
  cursor of its first page continues the list, as before this package
  (Design Decision 7), and a limit whose page size differs from the
  cursor's is refused. Without `limit`, the cursor continues.
- A cursor in the hub's old form (`{"page":…,"size":…}`) has no position
  and is refused by `ReadPaging`. A position that issuex cannot continue,
  for example one byte changed, a check-run head or pipeline, or a review
  phase, is issuex's `ErrInvalidRequest`. It is answered 400
  `invalid_request` "cursor is malformed or belongs to another query", and
  nothing is sent. `pulls.go`'s `checkAnchor` and `readReviews` are gone.
  `TestForgeList`'s old anchor rows still answer 400 after no request, now
  because their position has no forge position.
- `/pulls/:number/state`, which is not in the package's route list, is
  served from `ReadPullRequest` like `/pulls/:number`.
- Untested: an answer with no entries has no next page, even when the
  forge names one.

## Values issuex gives (Design Decision 6 and beyond)

- GitLab `permissions.pull` comes from issuex. A guest reading a private
  project is answered `false`
  (`TestRepository_AnswersGitLabsProjectInTheHubsShape`, the guest row).
- A GitLab comment's URL, read or written, keeps the path the API URL has
  before `/api/v4`. The fake serves GitLab under `/gitlab/api/v4`, so
  `TestIssueThread_AnswersGitLabsIssueAndNotes` and `lastComment` in
  `issue_write_test.go` (used by the comment, close and pull request
  comment tests) expect the `/gitlab` prefix.
- Untested: GitHub reviews in a state other than approved,
  changes_requested, commented and dismissed are left out, where the hub
  kept them in lower case. A GitLab deleted file is named by its
  `old_path`. GitHub labels with an empty name are dropped. On GitLab,
  issuex answers a note's own `web_url` when the forge gives one, which the
  real notes API does not. GitLab assignees are dropped from an update
  before sending, as the hub did.

## Label writes

- Adding and removing labels reads no answer body. In
  `TestWriteRoute_AnswersAFailedForgeCallAsItsMappedError`, the row "a 2xx
  body that is no JSON" now expects 204 and the route's ok event for these
  two routes, where the hub answered 502 `forge_error`. The other routes
  still answer 502.
- Ensure label is issuex's `EnsureLabel`: a label that existed is 200
  `created: false`, a created one 201 `created: true`, and a create refused
  because the label exists reads it again. `TestEnsureLabel` is unchanged.
  Untested: a description is sent only when it is not empty. GitHub's
  "exists" refusal is recognised only as a 422 whose field error is
  `already_exists`, so another 422 is answered as the create's refusal
  without a second read. GitLab's is a 409 or a 400 saying it already
  exists, where the hub took a 409 only. On GitHub, a label removal that
  reads the issue after a 404 no longer decodes the issue.

## Tests removed with the code they tested

- `TestClient_SendsARequestItsCallerHasLeft` called `forge.NewClient` and
  `Client.Do` directly, and went with them. That a forge call outlives its
  caller is covered through the routes by
  `TestWriteRoute_RunsToItsEndWhenTheCallerLeaves`. Every issuex call of a
  route runs under `Call.Forge`'s uncancelled context.
