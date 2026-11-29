# Errata: 65_agent_review_requests

Where the implementation of package 65
(`.specs/65_agent_review_requests`) differs from what the package says, or
decides what it leaves open.

## The request follows the landing an operation ends with, not each store

The package writes the request "in the transaction that stores the
landing", at the store. Two things store a landing more than once in one
transaction:

- A new version. The change component stores the landing of the landing
  evaluator and then tells the version observers, one of which, the verdict
  carrier, copies the verdicts of a patch-equivalent version and stores the
  landing again. A request written at the first store would ask an agent
  whose carried verdict counts, against the package's own rule for a
  rebase.
- An open or a restore that finds the source branch moved, which records a
  further version in the same transaction.

So the change component tells its landing observer once the version
observers have run, and an operation that goes on to record another
version asks for the version it ends with. The request is still written in
the transaction that stores the landing. Tests:
`TestReviewRequests_ARebaseAsksAgainOnlyForFreshAgents` and the tests of
`internal/policy/review_requests_test.go` on an open and a restore.

The request is as a rule written before the operation's own event, so its
`seq` is lower than that of the `parley.change.open` or
`parley.change.version` of the same transaction; an open that follows its
source branch and finds it unmoved writes it after `parley.change.open`.
The order of the two is not part of the contract.

## Where the landing observer lives

The package expects the observer in `internal/change/store.go` and
`setters.go`. `SetLanding` has one caller, the policy, which asks the
agents itself after it; the observer is declared and registered in
`internal/change/collaborators.go` and told from `afterVersion` (`open.go`)
and `reevaluateLanding` (`mergeable.go`), which also covers a restore and
the mergeability checks. The policy's teardown remover is `WorkspaceDeleted`
in `internal/policy/store.go`.

## The policy does not write `parley.change.ready`

The package models the failing event writer on the ready event's. That
event is the change component's; the review request goes through the
policy's own event writer, and the test wraps that one.

## The list leaves out an archived workspace

The package lists the open changes with a pending landing in every
workspace the agent is assigned to. A verdict on a change of an archived
workspace is refused `409` `workspace_archived`, so such an entry could
never leave the list by the agent's doing. `GET /user/review-requests`
leaves out a workspace that is archived, and one that has no record any
more.

## The list is read through the ports the policy has

The package reads the open changes "through the change component". The
route uses the policy's existing ports (`DraftAndOpen`, `ReadChange`,
`ReadVersions`) in one read transaction, so that a change deleted
meanwhile does not fail the request, and sorts and pages in memory. The covered set of a bound token reaches the
policy as `policy.Deps.Covered`. One SQL query in the change component is
the option not taken; it is worth it only if the list is slow for an agent
with many open changes.

## `GET /events` is the stream

The package names `GET /events` and `GET /events/log` as two paged reads.
`GET /events/log` is the paged list and `GET /events` the stream; the
visibility of the event is tested on both.

## `parley change review-requests` pages as `parley change list`

The package gives the command "whatever paging flags `parley change
approvals` takes". That command takes none; the new one takes `--limit`
and `--cursor`.

## Every group of `parley mcp` is now exactly the tool limit

With `change_review_requests`, a selection of every group that can be
named is 150 tools, the most one session serves (erratum 63 left it at
149). The limit is unchanged. The next command added to a served group
makes `--groups` with every group refuse to start; the default selection
is 75 tools and is not affected. Whether the limit is raised or a group
leaves the nameable set is the owner's decision.

## The first path's test runs on the hub of the change tests

The workspace `demo` of the webhook tests' hub has no repository, so no
change can be opened on it. The end-to-end test of a review runs on the
hub of the change lifecycle tests with `[webhooks] allow_insecure`, and
reads the event log with the admin token, so the agent's token needs no
`audit:read`.
