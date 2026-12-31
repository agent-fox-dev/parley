---
spec_id: "71"
spec_name: "next_move"
title: "Say whose move it is on every change, and list what waits for the caller"
status: "active"
created_at: "2026-12-31T19:50:43Z"
intent_hash: "f70b8828e32cb7763bc647a53afad18442d07c34ada27b5f76dba57097f690f3"
contract_hash:
  requirements.json: "7a8711a3661bc6032b1533d2ed647c29c8d29f7b2727a29447f184910430bbeb"
  tasks.json: "f3f80a0ae0ec48b6f519cf79f322955627f67f770f916d13f09cdef36204979c"
schema_version: 3
source: "docs/prd/26_next_move.md"
---

# Say whose move it is on every change, and list what waits for the caller

## Intent

Every draft and open change says who has to act next, and why, in one
member of the change object. A caller asks the hub one question, "what
waits for me?", and gets every change in which they are the one who has to
act: as its author, as a named review agent, as an approver or as the
workspace's owner. An agent that returns after a day and a person who opens
Parley once in the morning then start from the same list, instead of
working it out from the state, the mergeability, the landing and the checks
of every change.

## Goals

- The change object has a member `next` that names one party to act and
  lists every reason, each with its kind and the party it is addressed to.
- `next` is derived from what the hub already stores. It is never stored
  and never disagrees with the other members of the same answer.
- `GET /workspaces/:slug/changes` filters by the party to act.
- `GET /user/inbox` answers a caller every change that has a reason
  addressed to them, in every workspace they can read, the
  longest-waiting version first.
- A token bound to a workspace or a task fork sees in the inbox only what
  its binding covers, and an agent that works in a task fork sees the
  changes that come from its fork.
- `parley inbox` and `parley change list --next` drive the two, and
  `parley mcp` serves the inbox as a tool.

## Non-goals

- A web UI. The inbox is the query a UI would start from.
- Changing what lands. `next` reports; the policy decides.
- An event when the party changes. The events that change it exist
  (`parley.change.review_requested`, `.conflict`, `.check`, `.approve`,
  `.reject`, `.version`, `.ready`), and a consumer reads `next` after one of
  them.
- Assigning a change to a person, reminders, deadlines and read marks.
- Guessing who among several approvers will act: the inbox shows the change
  to each of them.
- Changing `GET /user/review-requests`, which stays as it is for the review
  agents that use it.

## Background

A change object (`internal/change/change.go`) holds what is needed to know
who has to act: `state`, `mergeable`, `needs_restack` and `restack_reason`,
`landing` with its requirements, `auto_land` and `depends_on`. Every reader
combines them alone. `parley change wait` waits for one condition the
caller has to name.

A review agent has `GET /user/review-requests` (package 65), which answers
the changes that wait for its verdict from the stored landings. An author
has no such list: `GET …/changes?author=me` answers one workspace, and says
nothing about which of the changes need the author. A person has none
either: the route answers a person an empty list, and an approver reads the
requirements of every open change to find those that miss an approval.

A stored requirement (`internal/policy/evaluate.go`, `Requirement`) shows
the approvals counted and required, but not that a counted rejection is
outstanding. A requirement can therefore be unsatisfied with nothing in it
that says why.

## Requirements

### The next move of a change

- The change object gains `next`. For a `landed` or `abandoned` change it is
  `null`. For a `draft` or `open` change it is
  `{"who": "…", "reasons": [{"kind", "who", …}]}` with at least one reason.
- `who` is one of `author`, `runner`, `reviewer`, `person`, `hub` and
  `ready`. The change's `who` is the first of these, in this order, that a
  reason has. So an author is asked first, since a new version makes every
  other answer moot, and a person is asked after the checks and the agents.
- The reasons, with the members each has besides `kind` and `who`:

  | `kind` | `who` | When | Members |
  |---|---|---|---|
  | `draft` | `author` | the change is a draft | |
  | `cannot_land` | `author` | the landing is blocked for `nothing_to_land`, `target_not_found`, `merge_commits` or `unrelated_history` | `cause` |
  | `conflict` | `author` | `mergeable` is `conflict` | |
  | `restack` | `author` | `needs_restack` is true and `restack_reason` is set | `cause` |
  | `check_failed` | `author` | a required check failed | `name`, `rules` |
  | `agent_rejected` | `author` | a required agent rejected the version | `agent`, `rules` |
  | `rejected` | `author` | a counted rejection by a person is outstanding | `rules` |
  | `check_pending` | `runner` | a required check has no result or is pending | `name`, `rules` |
  | `verdict` | `reviewer` | a required agent has given no verdict | `agent`, `rules` |
  | `approval` | `person` | a requirement counts fewer approvals than it needs | `rule`, `missing`, `approvers` |
  | `blocked` | `person` | a rule with `block` governs the change | `rule` |
  | `mergeability` | `hub` | `mergeable` is `unknown` | |
  | `restacking` | `hub` | `needs_restack` is true and `restack_reason` is null | |
  | `below` | `hub` | a draft or open change below it in its stack is not landable | `number` |
  | `auto_land` | `hub` | the change is landable and `auto_land` is true | |
  | `land` | `ready` | the change is landable and `auto_land` is false | |

- `hub` means that nobody has to act on this change: the hub is working, or
  another change comes first. *Landable* is `open`, `mergeable` `clean` and
  landing `ready`, as for `parley.change.ready`.
- A check or an agent that several rules name is one reason with all their
  names in `rules`, in the landing's order. `approval` and `blocked` have one
  reason per rule. `below` names the lowest change of the stack that is not
  landable.
- A draft lists only its reasons with `who` `author`: nobody else is asked
  about a draft.
- Reasons are ordered by `who` in the order above, then by the order of the
  table, then by the landing's order.
- The approvals of a requirement gain `rejected`: `true` while a counted
  rejection by a person is outstanding. A landing stored before the hub knew
  the member shows it from its next evaluation on; an absent member reads as
  `false`.
- Every route that answers the change object answers `next`, computed in
  the read that produced the other members.

### Filtering a workspace's changes

- `GET /workspaces/:slug/changes` takes `next`, repeatable, with the values
  of `who`. It keeps the draft and open changes whose `who` is one of them.
  A value outside the list is `400 invalid_request`. It combines with every
  other filter and with paging.

### The inbox

- `GET /user/inbox` (scope `changes:read`) answers, in the list envelope,
  the changes that have at least one reason addressed to the caller. Each
  entry is
  `{"workspace", "number", "ref", "title", "version", "head_sha", "author", "session_id", "as": […], "who", "now", "reasons": […]}`.
  `reasons` holds only the reasons addressed to the caller, `who` is the
  change's own, and `now` is `true` when one of the entry's reasons has that
  `who`: it is the caller's move now, and not only later.
- A reason is addressed to the caller:
  - as `author`: every reason with `who` `author` of a change whose author is
    the caller, and `land` when the caller may land the change (they own the
    workspace, or `land.by_author` is on);
  - as `reviewer`: `verdict` naming the caller, an agent assigned to the
    workspace;
  - as `approver`: `approval` when the caller is a person who matches one of
    its `approvers` and has no approving verdict on the current version;
  - as `owner`: `blocked`, and `land` when `land.by_author` is off, in a
    workspace the caller owns.
- One change is one entry, with every role in `as`, in the order above.
- `as` (repeatable) keeps the entries and reasons of the roles named,
  `workspace` those of one workspace, `session_id` the changes of one
  session, and `now=true` the entries whose `now` is true. An unknown value
  of `as` or `now` is `400 invalid_request`. A `workspace` the caller cannot
  read is answered with an empty list, as one that does not exist.
- The order is the instant the current version was recorded, oldest first,
  then workspace, then number.
- Archived workspaces are left out: nothing can be done there.
- The admin token has no user and is refused with `403 forbidden`.
- A PAT bound to a repository gets the entries of the workspaces its binding
  covers. A PAT bound to a task fork gets, from the fork's parent, the
  changes whose source is the fork, with the role `author` only.

### CLI

- `parley inbox` with `--as`, `--workspace`, `--session`, `--now`,
  `--limit` and `--cursor`. A wrong value of `--as` is refused before any
  request, with exit code 2.
- `parley change list` takes `--next`, repeatable.
- `parley mcp` serves `inbox` as a reading tool in the default selection.

### End-to-end flows

1. **An agent returns.** An agent opened two changes from its task fork.
   One got a failed check, the other waits for the owner's approval.
   `parley inbox` with the fork's token prints the first alone, with
   `check_failed` and the check's name.
2. **A person starts the day.** The owner runs `parley inbox --now`. The
   change that waits for their approval is listed as `approver`; one whose
   required check has not reported yet is not listed, and appears once the
   check passes.

## Design Decisions

1. **Derived on read, never stored.** Everything it depends on is stored
   already and changes in five places. A stored copy could disagree with the
   landing it was made from.
2. **One party, all reasons.** A single `who` answers "whose move"; the
   reasons keep what a client needs to show or do.
3. **The order author, runner, reviewer, person, hub, ready.** A person is
   the scarcest reviewer and is asked last among those who can act.
   *Provisional*: a team that wants people first reads `reasons`, which has
   all of them.
4. **`runner` is a party of its own.** A check that never reports is stuck in
   CI, and `hub` would hide that.
5. **The inbox shows later moves too, marked `now: false`.** An approver may
   want to review before the checks end. `now=true` is the short list.
   *Provisional*: which of the two is the default.
6. **An entry whose agent is not assigned stays `reviewer`.** The stored
   landing shows it `pending` and does not say why. It is in nobody's inbox,
   as it is in nobody's review requests today.
7. **The owner's own changes appear as `author` and as `approver`.** In a
   workspace of one person their agents open changes under the person's user,
   and the approval is given with another credential.
8. **A new route beside `/user/review-requests`.** Review agents depend on
   the entry and the order of that one.

## Dependencies

- Package 23 `change_lifecycle_and_mergeability` (active, implemented): the
  change object, its list, `mergeable` and the announcement of a landable
  change.
- Package 24 `change_stacks_and_restack` (active, implemented): the stack and
  the restack state.
- Packages 27 `landing_policy`, 28 `approvals_and_checks` and 64
  `required_agents_in_policy` (active, implemented): the requirements the
  reasons are read from and the rule by which a verdict counts.
- Package 65 `agent_review_requests` (active, implemented): the list the
  inbox is modelled on.
- Package 29 `auto_land_revert_and_path_limits` (active, implemented):
  `auto_land` and `land.by_author`.
- Package 08 `workspace_bound_tokens` (active, implemented): the binding the
  inbox is confined by.
- Packages 09 `cli_foundation` and 57 `cli_mcp_server` (active,
  implemented): the commands and the tool.

## Glossary

- **Next move** — who has to act for a change to come closer to landing, and
  why: the member `next`.
- **Reason** — one thing a change waits for, addressed to one party.
- **Inbox** — the changes that have a reason addressed to the caller.
- **Landable** — open, `mergeable` `clean`, landing `ready`.
