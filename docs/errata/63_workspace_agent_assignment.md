# Errata: 63_workspace_agent_assignment

Where the implementation of package 63
(`.specs/63_workspace_agent_assignment`) differs from what the package
says, or decides what it leaves open.

## The events are read from the event log

The package's checks read an assignment's events with `GET /events?types=…`
and `parley events list`. `GET /api/v1/events` is the live stream; the
paged list that takes `types` is `GET /api/v1/events/log`, which needs
`audit:read`, and `parley events list` reads it. The events are as the
package says; the tests read the log, and an agent's token in them holds
`audit:read`. Tests:
`TestAssignmentEvents_NameTheCallerTheWorkspaceAndTheAgent`,
`TestWorkspaceAgents_ADeveloperLetsAReviewerReadAWorkspaceAndShutsItOut`.

## The workspace list shows an agent its forks only when asked

The package has `GET /workspaces` with an agent's token list the assigned
workspace and its task forks. The list leaves task forks out for every
caller unless `include_forks=true` is given (`parley workspace list
--include-forks`), and an agent is no exception: its readable set holds the
forks, and the list shows them on request. Test:
`TestHub_ShowsAnAgentExactlyTheWorkspacesItIsAssignedToAndTheirForks`.

## A workspace is archived before it is deleted

The package's check of the removal with the workspace deletes an active
workspace. A repository workspace is deleted only when archived
(`409 workspace_not_archived` otherwise), so the assignments of a workspace
go with the delete of the archived workspace; archiving alone keeps them,
and the agent keeps reading the archived workspace. Test:
`TestAccess_RemovesTheAssignmentsOfADeletedWorkspaceAndWritesNoEventForThem`.

## The refusals are compared as they are

The package compares two refusals "once the request id is removed". The
error envelope carries no request id, so equal refusals are equal byte for
byte, and the tests compare them so.

## `parley workspace agent remove` prints a status document

The package has the command print "the confirmation document of a declared
command" for the `204`. A declared command prints `{}` for an answer with
no body unless it declares a confirmation; `remove` declares one and prints
`{"status":"removed","slug":…,"username":…}`, as `parley workspace delete`
and `parley fork delete` print a status document. Test:
`TestWorkspaceRetire_SendsTheRouteOnceAndPrintsTheAnswer`.

## The level rule does not ask for the user's kind

The package speaks of an assigned agent. The level and the readable set
grant `member` to whoever an assignment row names; that the row names an
agent is checked where rows are written, in `PUT
/workspaces/:slug/agents/:username`, and a user's kind never changes. The
resolution then costs one read of the assignments and none of the users.
Code: `userLevels.onRepository` in `internal/access/level.go`.

## Every nameable group of `parley mcp` is one tool under the limit

The three commands are commands of the group `workspace`, so `parley mcp`
serves them, and a selection of every nameable group is now 149 tools of
the 150 a session may serve. The limit is unchanged.
`TestMCPList_LeavesOutTheFlagsNoToolCanUse`, which adds probe commands to
the tree, lists the groups one at a time for that reason.
