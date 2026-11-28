# 13. Do inside the sandbox what the OpenShell SDK has no call for

## Status

Accepted. It amends the rule the runtime boundary was built on, that an
operation the runtime's SDK lacks is answered `unsupported` and never
imitated with other calls.

## Context

The hub reaches the sandbox runtime through one interface
(`internal/sandbox/runtime`, `runtime.Client`), and the OpenShell
implementation (`runtime/openshell`) is the only package that uses the
OpenShell Go SDK. The interface was designed before the SDK was read, and
its rule for a gap was strict: the implementation answers `unsupported`,
so that no sandbox runs with less than it was asked for and no operation
is faked.

Run against a real gateway of release 0.1.9 (issue #278), that rule left
the product without most of what a sandbox is for. SDK v0.1.9, and v0.1.10
after it, has no call that starts a main process after creation, none
that reads the main process's output or the policy log, none that gives a
command input on its standard input, and its file transfer is declared
and ships no transport. So no sandbox had a main process or logs, a denied
request was never reported, and no checkpoint could be written or
restored. The gateway can do all of it: it runs a command given at
creation as the sandbox's main process, it runs any command in a sandbox
and carries its output byte for byte, and it keeps the supervisor's log
lines, the policy decisions among them.

The options were to wait for the SDK; to open a second connection to the
gateway beside the SDK's and call the gateway's protocol directly, which
its generated package allows for input on stdin but which duplicates the
SDK's authentication, TLS and replica routing and reaches none of the
other gaps; or to carry the operations out with what the SDK does offer.

## Decision

Where the gateway can carry an operation out and the result is the
operation's own, the OpenShell implementation does it with the SDK calls
it has, commands run inside the sandbox included
(`runtime/openshell/inside.go`, `logs.go`):

- The main process is the gateway's: the sandbox is created with a gate,
  a shell script, as its command, which waits until `RunMain` and then
  replaces itself with the main command. `runtime.SandboxSpec` carries
  that command (`Main`), since the gateway takes it at creation only.
- The main process's output is appended to files in the sandbox, which a
  command the client runs prints as it grows, with an index of when it
  was read that gives a line the same time whenever it is read again.
- The policy log is the decisions among the log lines the gateway keeps
  of the sandbox.
- A file is written by commands whose arguments hold its bytes, and read
  by printing it. A command's input is a file written that way.

What does not change: a request with a part the implementation cannot
carry is `unsupported`, and nothing is dropped silently. An operation is
never answered with a result that is not its own.

## Consequences

- A sandbox's image must hold a POSIX shell with its usual utilities
  (`sh`, `printf`, `cat`, `tail`, `head`, `wc`, `date`, `sleep`, `mkdir`,
  `chmod`, `rm`), beyond the `git` the product's image contract asks for.
  The reference image has them.
- The client keeps files in the sandbox, under `/tmp/.parley`, which the
  workload can read and change. They hold only what the workload could
  print or read itself.
- A file travels at one command per 48 KiB. That carries a checkpoint's
  bundle and a command's input; it is slow for hundreds of megabytes.
- The implementation depends on how the gateway's supervisor words a
  policy decision in its log. A release that words it differently
  delivers no policy entries, so no denial is reported, until the
  patterns in `logs.go` follow it. The acceptance suite's sandbox
  scenarios, run against a real gateway, are what shows that.
- Once the SDK offers a call for one of these, the implementation should
  use it and drop the command: the interface does not change.
- What neither the SDK nor a command gives stays `unsupported`: a base
  policy document, a start with a policy and an environment, and
  `MakeDir`, `Stat` and `Walk`, which the file routes other than the
  upload of one file need. The errata of package 44 keep the list.
