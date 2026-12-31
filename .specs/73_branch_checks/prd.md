---
spec_id: "73"
spec_name: "branch_checks"
title: "Report checks on landed commits and say what broke a branch"
status: "active"
created_at: "2026-12-31T19:50:44Z"
intent_hash: "baa134a090d6da9caf34d3a924a91910c30b81db4619398adbbe6e4186d6c1b8"
contract_hash:
  requirements.json: "8f95f343ed79c154a5003be84dca9ed4d1f1a964ba5b5680b82bdb81f26a8757"
  tasks.json: "38ee422c83f32432cd2cb8c1a55323cee2789943908e1ca482834a78794ae7ca"
schema_version: 3
source: "docs/prd/28_branch_checks.md"
---

# Report checks on landed commits and say what broke a branch

## Intent

Parley lands changes without a merge queue, so two changes that each pass
their checks can break the branch together. Runners report check results on
the commits of a branch after they land, and the hub says from them whether
the branch is good, since when it is not, and which landed changes came in
between. Finding the change to revert is then one question to the hub.

## Goals

- A runner reports a named check on a commit of a branch, with the token and
  the body it already uses for a change.
- The policy says which checks tell whether which branches are good.
- For every such rule and branch the hub answers `green`, `red` or
  `unknown`, the last good commit, the first bad one, and the landed changes
  and other commits in between.
- One event is written when a branch turns red and one when it is green
  again.
- Landing is not slowed or serialized.

## Non-goals

- Holding landings back while a branch is red: package 74 builds that on this
  one.
- Running checks, or bisecting by running them on older commits.
- A merge queue, and testing the rebased result before it lands. PRD §8.3.6
  rules both out.
- Reverting anything. `parley change revert` exists.
- Checks on commits no branch holds.
- Reports by forge webhooks.

## Background

Checks are reported on a version of a change
(`PUT …/changes/:number/checks/:name`, `internal/policy/check_routes.go`),
"not on the rebased result of a land" (PRD §8.3.6), by design. After a land
the hub writes `parley.change.land` with the target branch and the landed
commit, and a runner can build that commit today. It has nowhere to report
the result: no route takes a check for a commit, and nothing records whether
a branch is good.

The hub can already say which change landed a commit
(`GET …/changes/by-commit/:sha`), and reverts a landed change with one call.
What is missing is the step between a red build and that call.

## Requirements

### Reporting a check on a commit

- `PUT /workspaces/:slug/commits/:sha/checks/:name` (scope `checks:write`,
  write access) stores the result of the check on that commit of a branch and
  answers `200` with it. The body is that of a change's check without
  `version` and with `branch`, optional, the workspace's default branch when
  absent: `{"status", "summary"?, "url"?, "details"?, "branch"?}`, with the
  same limits.
- One result is kept per branch, commit and name. A later report replaces it.
- `:sha` is a full commit id. An id that is not one is `400 invalid_request`.
  A branch that does not exist, a commit the repository does not have, and a
  commit that is neither the branch's head nor one of its ancestors are
  `404 ref_not_found`, with a message that says which. An archived workspace is
  `409 workspace_archived`. The other refusals are those of a change's check.
- A task fork takes no report: its slug is refused with
  `400 not_supported_on_fork`.
- Each report writes `parley.branch.check` with the resource type `branch`,
  the branch as resource id and the metadata
  `{"branch", "sha", "name", "status"}`.
- `GET /workspaces/:slug/commits/:sha/checks` (scope `changes:read`) lists the
  results on a commit by branch, then name, with `branch` as a filter, in the
  list envelope. A commit without results answers an empty list.
- The hub keeps the results of the 200 most recently reported commits per
  branch and check name, and always those of the last good and the first bad
  commit of a rule. The delete of a workspace removes them.

### The rules for after landing

- The policy document gains `after_landing`, a list of up to 20 rules
  `{"name", "targets"?, "checks"}`. `name` has the form of a rule's name and
  is unique in the list. `targets` are branch globs as in a rule; absent means
  the workspace's default branch. `checks` holds 1 to 20 check names, each
  once.
- A document without it has no such rule and behaves as before. A document
  that breaks a limit is `400 invalid_policy` with `rule`, `index` and
  `field`, as for a rule.
- These rules select no change and add nothing to its requirements.

### Whether a branch is good

- For each rule and each existing branch its `targets` match, the hub answers
  a **branch state**. For each check of the rule it takes the *latest result*:
  among the commits on the branch that have a `passed` or `failed` result for
  it, the one no other of them descends from, and the one reported last when
  there are several.
- The state is `red` when the latest result of at least one check is
  `failed`; `green` when the latest result of every check is `passed`;
  `unknown` otherwise. A `pending` result changes nothing: a branch stays red
  until a check passes.
- A red state has, for each failed check, `last_green`, the nearest ancestor
  of the failing commit with a `passed` result, and `first_red`, the earliest
  commit after it with a `failed` result.
- The **suspects** of a failed check are the commits reachable from
  `first_red` and not from `last_green`: the landed changes they belong to,
  each once, newest first, and the commits of no landed change, such as a
  direct push. Without a `last_green` the suspects are those of `first_red`
  alone, and `complete` is `false`.
- At most 100 commits are read for one check. When there are more, the
  newest are answered and `truncated` is `true`.
- A result on a commit that is no longer on the branch, after a forced move,
  counts for nothing.
- `GET /workspaces/:slug/branch-health` (scope `changes:read`), with `branch`
  as a filter, answers the states by branch, then rule, in the list envelope:
  `{"branch", "head_sha", "rule", "state", "since", "checks": [{"name", "status", "sha", "url", "last_green", "first_red", "suspects": {"changes": [{"number", "ref", "title", "author", "session_id", "landed_sha", "reverted_by"}], "commits": [sha], "complete", "truncated"}}]}`.
  `since` is when the state began, `null` for `unknown`. `last_green`,
  `first_red` and `suspects` are `null` for a check that has not failed.
- A token bound to a task fork reaches none of the read routes on the parent.

### Telling that a branch broke

- A report that turns a state from `green` or `unknown` to `red` writes one
  `parley.branch.red`; one that turns it from `red` to `green` writes one
  `parley.branch.green`. Both name in their metadata `branch`, `rule`,
  `checks` (the failed ones, or all of the rule's) and `sha`; red also has
  `last_green`, `first_red` and `suspects`, the numbers of up to 100 suspect
  changes. The actor is the hub.
- The report, the state and the events are written in one transaction.
- A replacement of the policy and a forced move of the branch change what a
  read answers and write no event. The next report that finds a state
  different from the one last announced writes it.

### CLI

- `parley land check <slug> <sha> <name> --status …` with `--branch`,
  `--summary` and `--url`.
- `parley land checks <slug> <sha>` with `--branch`.
- `parley land health <slug>` with `--branch`, `--limit`, `--cursor` and
  `--fail-on-red`, which prints the list and exits 3 when a state in it is
  `red`.
- `parley mcp` serves the three with the rest of the group `land`.

### End-to-end flows

1. **Two good changes, one broken branch.** Changes 12 and 13 pass their
   checks and land. The runner builds each landed commit: the first passes,
   the second fails. `parley land health demo` shows `main` red with change
   13 as the only suspect. The owner reverts it, the runner reports the new
   head as passed, and the branch is green.
2. **The runner skips commits.** Three changes land while one build runs. The
   build of the last commit fails. All three are suspects. The runner builds
   the commit in the middle and reports it as passed; one suspect is left.

## Design Decisions

1. **Report after, do not test before.** Landing stays parallel. The price is
   a branch that can be red for a while, and the state makes that visible.
2. **The rules live in the policy document.** It is versioned, only the owner
   writes it, and it already names checks and branches.
3. **A red branch stays red until a pass.** A build that has just started says
   nothing yet, and flickering would make the events useless.
4. **The suspects are a range, not a verdict.** The hub does not say which
   change is guilty, only which ones it can be. A runner narrows the range by
   reporting older commits.
5. **`branch` is in the body.** Branch names hold slashes, and one commit can
   be on several branches with different runners.
6. **A task fork has none.** It has no policy of its own.
7. **200 commits and 100 suspects.** *Provisional*: at 50 lands a day that is
   four days of results.

## Dependencies

- Package 27 `landing_policy` (active, implemented): the policy document and
  its validation.
- Package 28 `approvals_and_checks` (active, implemented): the form and the
  limits of a check report.
- Package 25 `optimistic_landing` (active, implemented): the records of which
  change landed a commit.
- Package 29 `auto_land_revert_and_path_limits` (active, implemented): the
  revert a suspect leads to.
- Package 52 `durable_event_log_and_stream` (active, implemented): the
  events.
- Package 14 `workspace_archive_reclone_delete` (active, implemented): the
  removal with a workspace.
- Packages 09 `cli_foundation` and 57 `cli_mcp_server` (active,
  implemented): the commands and the tools.

## Glossary

- **Branch state** — `green`, `red` or `unknown`, for one rule of
  `after_landing` on one branch.
- **Suspect** — a landed change, or a commit of none, that came in between the
  last good and the first bad commit of a check.
- **Latest result** — the decisive result of a check on the commit nearest to
  the branch's head.
