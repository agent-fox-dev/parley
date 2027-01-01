# Erratum 75: what a change must account for before it lands

Divergences of the code from `.specs/75_change_obligations`.

## The fork's inbox lists `land` at the end

PATH-1 ends with the fork's inbox empty. The change is landable then, and
since package 71 the inbox lists a landable change to an author who may land
it: one who owns the workspace, or any author while the setting
`land.by_author` is on. The author of the path is the workspace's owner, so
the fork's inbox has the change with the one reason `land`. No reason
`obligation` is left in it.
