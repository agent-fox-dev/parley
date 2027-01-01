# Erratum 71: the next move and the inbox

Divergences of the code from `.specs/71_next_move`, and decisions it left
open.

## A token without the scope is refused `insufficient_scope`

REQ-4.1 gives `403` with `error_type` `forbidden` for the admin token and
for a token without `changes:read`. The second is refused by the hub's
shared scope check, before the handler, with `insufficient_scope`, as on
every other route. The code keeps that: a client tells a missing scope from
other refusals by this type, and one route should not differ. The admin
token gets `forbidden`.

## A landable change can list `restack` beside `land`

REQ-1.6 calls `land` or `auto_land` the only reason of a landable change.
REQ-1.3 lists `restack` whenever `needs_restack` is true and a reason is
set. Both hold at once for `auto_restack_off` and `stack_too_deep`, which
leave `mergeable` and the landing as they are. The code lists both: leaving
out `restack` would hide that the change is not built on what it sits on,
and leaving out `land` that it can land. `who` is then `author`, by the
order of the parties.

## Requirements stored before `approvals.rejected`

A landing stored by an older hub does not say that a rejection is
outstanding. Such a requirement, when it is not satisfied although nothing
it shows is missing, can only be held by a rejection, so `next` lists
`rejected`. Otherwise an open change would have no reason, which REQ-1.1
rules out. The member itself reads as `false` until the next evaluation.

## Every change object has `next`

REQ-2.1 names four routes. The lookup by commit, the restack, the abandon,
the restore and the revert answer a change object too and have the member.

## The tools of `parley mcp`

With `inbox`, a selection of every group that can be named is 151 tools,
one more than a session serves, so `--groups` with all of them is refused
and says to narrow it. The limit is unchanged; the default selection is 76.
