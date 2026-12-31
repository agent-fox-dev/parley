---
spec_id: "74"
spec_name: "red_branch_pause"
title: "Hold back landings into a broken branch until it is good again"
status: "active"
created_at: "2026-12-31T19:50:44Z"
intent_hash: "32ad3df1632daccca0b18bfd73a95cd8d92393891c4bafe09e7153c0abef3591"
contract_hash:
  requirements.json: "f528f914dd28c1a4ef981c57e2fc1e953c65743c122e9b9bcaa1e10b25f5f93f"
  tasks.json: "7e92ca1583235d11226bada7293bbbdaf77eed7b54e907a8d12bdf0a708fdaf5"
schema_version: 3
source: "docs/prd/29_red_branch_pause.md"
---

# Hold back landings into a broken branch until it is good again

## Intent

When the checks after landing say that a branch is broken, the workspace can
stop more changes from landing on the broken part until it is good again.
The change that undoes the damage still lands, an owner can still land what
they decide to, everybody who waits sees why, and the authors of the changes
that may have broken the branch find it in their inbox.

## Goals

- A rule of `after_landing` can say that a red branch holds back changes, and
  for which paths.
- A held change shows the rule, the branch and the failed checks in its
  landing, and becomes landable by itself when the branch is good again.
- A revert of a suspect is never held back by the rule that suspects it.
- The author of a suspect finds it in the inbox, although the change has
  landed.

## Non-goals

- Pausing by hand. A person who wants no landings writes a rule with
  `block`.
- The hub opening a revert by itself. It names the suspects, and
  `parley change revert` opens the revert in one call.
- Stopping a land that has passed its policy decision already.
- Holding back direct pushes to the branch.
- Letting a change declare that it is the fix.

## Background

Package 73 lets runners report checks on landed commits, and answers for each
rule of `after_landing` whether a branch is `green`, `red` or `unknown`, and
which landed changes are the suspects. It changes no landing. While `main` is
red, every change that is `ready` still lands on it. Each one adds to the
range in which the fault is searched, and an agent that branches from the
broken head builds on it.

The landing of a change is evaluated again whenever its inputs change, a
change that becomes landable is announced with `parley.change.ready`, and
automatic landing follows that event. Holding back is therefore one more
input, not a second gate.

## Requirements

### The rule

- A rule of `after_landing` gains `pause` (`false` when absent), `paths`
  (globs, `["**"]` when absent) and `exclude` (globs, `[]` when absent), with
  the form and limits they have in a rule of `rules`. `paths` or `exclude`
  with `pause` `false` is `400 invalid_policy`: they would have no effect.

### Holding back

- While the state of a rule with `pause` is `red` on a branch, a draft or open
  change into that branch is **held** when it touches a file that the rule's
  `paths` select and `exclude` does not. A change is not held by a rule that
  counts the change it `reverts` among its suspects.
- The landing gains `paused`, a list with one entry per rule that holds the
  change, `{"rule", "branch", "checks", "since"}`, in the policy's order, and
  `[]` when none does. `checks` are the failed ones.
- A landing with an entry in `paused` is `pending` where it would be `ready`,
  and stays `blocked` where it is `blocked`. Its requirements are shown as
  without the pause. A landing stored before shows no `paused`, which reads
  as `[]`.
- A land of a held change ends `blocked` and is answered
  `409 policy_blocked`, and the attempt's `blocked` has the same `paused`.
- An override passes it, with a reason, as it passes every `pending` landing.
- A branch in the state `unknown` or `green` holds nothing.
- `POST …/policy/evaluate` ignores the state of branches, as it ignores
  approvals and checks, and answers `paused` `[]`.

### Following the branch

- A report that turns a rule with `pause` red or green evaluates again, in its
  transaction, every draft and open change into that branch. The report and
  the landings are stored together or not at all.
- A change that becomes landable then is announced with
  `parley.change.ready`, and lands by itself when `auto_land` is on.
- A replacement of the policy evaluates every change, as today, with the
  state each rule has then.
- After a forced move of the branch the landings follow with the next
  evaluation; a land is always judged with the state at that moment.
- When the change's `reverts` or its files change, the new version is judged
  like any other.

### The next move and the inbox

- A held draft or open change has the reason
  `{"kind": "paused", "who": "hub", "rule", "branch", "checks"}`: nobody has
  to act on this change.
- A landed change that is a suspect of a red rule on its target branch, and
  that no landed change reverts, is in the inbox of its author, as `author`,
  and of the workspace's owner, as `owner`, with the reason
  `{"kind": "broke_branch", "who": "author", "rule", "branch", "checks", "sha"}`,
  `sha` the first bad commit. Its entry has `who` `author`; `now` is `true`.
  Its member `next` stays `null`, since the change is closed.
- This holds for every rule of `after_landing`, with `pause` or without.
- It leaves the inbox when the branch is green, when a later report shows it
  is no suspect, or when its revert lands.

### CLI

- `parley inbox` and `parley change show` print the new members as the hub
  answers them. No command is added.

### End-to-end flows

1. **Broken and repaired.** `main` has a rule with `pause` on `api/**`.
   Change 13 lands and the runner reports a failure. Change 14, which touches
   `api/x.go` and has `auto_land` on, turns `pending` with `paused`; change 15,
   which touches only `docs/`, lands. The author of 13 finds it in the inbox
   and reverts it. The revert lands. The runner reports the new head as
   passed, and change 14 lands by itself.
2. **The owner decides otherwise.** The fix is a change of its own, not a
   revert. The owner lands it with an override and a reason, which is in the
   event log.

## Design Decisions

1. **`pause` is off unless the rule says so.** A flaky check would otherwise
   stop a team that only wanted to be told. *Provisional.*
2. **The held part is a list of paths the owner writes.** The hub cannot know
   which files a failed build concerns.
3. **`pending`, not `blocked`.** The override rule then applies unchanged:
   the owner can land a fix, with a reason on record.
4. **Only a revert passes by itself.** The hub can check that a change is the
   revert of a suspect. A change that says it is the fix would be believed
   without a check.
5. **The hub opens no revert.** With several suspects it would revert good
   work, and a change needs an author. *Provisional.*
6. **A suspect is shown to the owner too.** The author may be an agent whose
   session has ended.

## Dependencies

- Package 73 `branch_checks` (active, not implemented): the rules, the states and the suspects.
- Package 71 `next_move` (active, not implemented): the reasons and the inbox.
- Package 27 `landing_policy` (active, implemented): the evaluation and the
  document.
- Package 25 `optimistic_landing` (active, implemented): the attempt that is
  blocked.
- Package 29 `auto_land_revert_and_path_limits` (active, implemented): the
  override, the revert and automatic landing.

## Glossary

- **Held** — said of a change that a red rule keeps from landing.
- **Suspect**, **branch state** — as in package 73.
