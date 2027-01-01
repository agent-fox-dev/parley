# Erratum 74: a broken branch holds changes back

Divergences of the code from `.specs/74_red_branch_pause`.

## A draft does not list `paused` in its next move

REQ-4.1 lists the reason `paused` for a draft or open change that is held.
`docs/api.md` says since package 71 that a draft lists only reasons for its
author, because nobody else is asked about a draft, and `paused` is
addressed to the hub. The code keeps that rule. The draft's `landing.paused`
names the rule that holds it, and its next move lists `paused` once it is
open.
