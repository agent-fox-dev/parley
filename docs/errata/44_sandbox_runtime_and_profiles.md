# Errata: 44_sandbox_runtime_and_profiles

Where the implementation of package 44
(`.specs/44_sandbox_runtime_and_profiles`) differs from what the package says.

## The section is checked after the load, not by its section validator

The package has the `[sandbox]` section checked by the validator it registers
with `RegisterSection`, which then returns one error listing every failure.
That validator receives the section's table and nothing else, so it can see
neither `[server].external_url`, whose absence must be reported together
with the section's failures, nor the config dir, against which relative
paths are resolved.

`sandbox.Register(registry)` therefore registers the section with a validator
that accepts any content, and the whole check runs in
`sandbox.FromConfig(cfg *config.Config) (*sandbox.Settings, error)` in
`internal/sandbox/config.go`, over the loaded configuration. The hub calls it
right after the load and before any store is opened, so a bad section still
stops the start with exit status 1, one error line and nothing opened. The
error has the form of the loader's own, `configuration file <path>:
<failure>; <failure>; …`. Without the section, `FromConfig` returns settings
with `Enabled` false and checks nothing.

The failures come in a fixed order: the section's keys in the order of the
configuration reference (`runtime`, `gateway_url`, the TLS, token and OIDC
keys), then the count of the ways to authenticate, the remaining keys,
`[[sandbox.profiles]]`, `[[sandbox.credentials]]`, the profiles' references
to credentials that do not exist, the section's unknown keys in name order,
and last `server.external_url`. A failure quotes no value but the configured
names it is about (an env key, a name a profile's lists hold, a credential's
name), and never a secret, the content of a file, an env value or the user
information of a URL, durations and sizes included, so that no secret a
`${NAME}` reference brought in reaches the error line.

## Relative paths are taken from the config dir

The package types `tls_cert`, `tls_key`, `tls_ca`, `token_file`,
`oidc_client_secret_file` and a profile's `policy` as paths and does not say
what a relative path is relative to. They are resolved against the config
dir, the directory `config.toml` was looked for in, and `Settings` and
`Profile.PolicyPath` hold them as absolute paths. The configuration
reference says so.

## The metrics recorder is declared in the runtime package

The package declares the recorder the sandbox packages report to in
`internal/sandbox`. The runtime client reports `parley_sandbox_runtime_up`
to it, but `internal/sandbox/runtime` cannot import `internal/sandbox`,
which imports it. The recorder is therefore declared as
`runtime.Recorder` (`Add`, `Set` and `Observe`, each with a metric name, a
label map and a value, each returning an error), with `runtime.NopRecorder`
that records nothing, so that `internal/sandbox` can give out the same
interface under its own name.

## The runtime client's shape

The package lists the operations and the data they exchange, not their
signatures. Where it leaves a choice, the interface in
`internal/sandbox/runtime/runtime.go` makes these:

- A sandbox is named by its name within the workspace, which is how the
  OpenShell SDK addresses one; there is no separate sandbox id.
  `ApproveProposal` and `RejectProposal` take the sandbox's name with the
  proposal's id, because the runtime keeps proposals per sandbox.
- A rule is a name and a JSON object (`runtime.Rule`); the base document is
  bytes.
- The streams end with `io.EOF` when the caller's context ends, which is no
  failure, and with an error of kind unavailable when they break.
- An error keeps text only (`runtime.Error`, kind, operation and reason),
  not the error it was made from, so that what was scrubbed from the text
  cannot be reached through `errors.Unwrap`. An error of none of the four
  kinds counts as unavailable (`runtime.KindOf`).
- The reachability flag starts set, and the client's recorder hears of it
  at its first change. `RunStartCheck` also sets `parley_sandbox_runtime_up`
  to `1` on the recorder when it succeeds, so the gauge reads `1` from the
  moment the hub serves; the hub serves only after that check succeeded
  through the client, so a set flag is true at that point.

## The contract's error-kind rows that need a gateway

The package's check of the error kinds includes a sandbox image the backend
refuses, a gateway that answers unauthenticated and one that answers with a
server error. The in-memory fake has no images to refuse and no
authentication, so the contract (`runtimetest.RunContract`) leaves those
three rows out. Instead, it checks a policy value the backend rejects, in
`ValidatePolicy` and in `CreateSandbox`, with the rejection's reason kept
in the text, and that every operation of an unreachable backend fails as
unavailable. How the OpenShell implementation maps the gateway's answers
to the kinds is tested with that implementation.

## The OpenShell SDK as it is in go.mod

The package records the SDK's surface as unverified. Read in
`github.com/ai-openshell/sdk-go` v0.1.9, the release of the gateway it was
run against (OpenShell 0.1.9), it differs as follows, and the
implementation in `internal/sandbox/runtime/openshell` follows the SDK:

- The configuration is `v1.Config{Address, TLS, Auth, …}`, where `TLS` is a
  `*v1.TLSConfig` of file paths (`CertFile`, `KeyFile`, `CAFile`), not a
  `*tls.Config`, and `Auth` a `v1.AuthProvider`. `v1.RefreshableToken`
  takes an `oauth2.TokenSource`; the OIDC client credentials grant is
  `oidc.NewClientCredentialsAuth(oidc.WithIssuer, oidc.WithClientID,
  oidc.WithClientSecret)`, which obtains its token on the first call and
  renews it. An `http://` address is how the SDK is told to connect without
  TLS, and the SDK then refuses a token source; the section allows `http`
  only for a loopback gateway, so the client sends its token there without
  TLS.
- Every call takes the workspace as an argument; the client passes
  `openshell_workspace` to each.
- Sandbox stop and start exist (`Sandboxes().Stop`, `Start`), so
  `StopSandbox` and `StartSandbox` are implemented. A named network rule
  can be added to a sandbox's policy with a merge operation of
  `Config().Update`, so `AddPolicyRule` is implemented too.
- There is no call for `ValidatePolicy` (no validation without a sandbox),
  `GetPolicy` (the SDK holds a typed policy and cannot return the base
  document a sandbox was created with), `WatchSandboxes` (the SDK watches
  one named sandbox, not a workspace), `MakeDir`, `Stat` and `Walk`. They
  answer `unsupported` without calling the SDK. Closing the SDK client
  makes the operations that call it fail as `unavailable`; these keep
  answering `unsupported`.
- The SDK's file transfer (`Files().Upload`, `Download`) has no transport
  in the release: both answer `ErrTransportNotAvailable` before any call to
  the gateway, so the client does not call them.
- There is no call either for a main process started after creation
  (`RunMain`), for its output or the policy log (`Logs`), or for a
  command's input on stdin. The gateway can still do these and move a
  file, and the client does them with commands inside the sandbox: see
  "What the client does inside the sandbox" below.
- The SDK's in-memory client (`fake.NewClient`) answers provider profiles,
  exec, file transfer, logs, sandbox configuration and policy drafts as not
  implemented, so over it those operations of the client are `unsupported`
  too. Its default gateway release is `fake`, which is not a semantic
  version; `fake.WithGatewayInfo` sets another.

## What the gateway takes, and how the client meets it

Run against a gateway of release 0.1.9 (issue #278), the gateway refuses
several things the package's design took for granted. The client adapts
what it sends, so that the hub's own values stay as they are:

- **A provider profile's endpoint is an L7 endpoint.** The gateway refuses
  the scheme as an endpoint's protocol, refuses a credentialed endpoint
  without L7 inspection, and refuses the `rest` protocol without an access
  preset or rules. `InstallProviderProfile` therefore sends each endpoint
  as protocol `rest` with the access preset `full`, which inspects HTTP
  with or without TLS, so the scheme is not sent. Its path prefixes are
  sent: one endpoint per prefix, with the path glob `<prefix>/**`, which
  v0.1.9's profile endpoint (the full policy endpoint) carries.
  `GetProviderProfile` therefore reports each host and port once with its
  prefixes and an empty scheme; the contract's backend sets
  `EndpointsWithoutScheme` for it. For `parley-hub` this authorizes the
  credential on the hub's `/api/v1/` and `/git/` paths only.
- **A provider's credential is keyed by its variables, and a workspace
  profile is named.** The gateway refuses a provider whose credential is
  keyed by the profile credential's name: `EnsureProvider` stores the value
  under each variable the profile's one credential declares. It looks a
  provider's profile up in the global scope unless the provider names the
  workspace that holds it, so a provider of a profile the gateway reports
  in scope `workspace`, such as `parley-hub`, names the client's workspace.
- **Names are short.** The gateway takes sandbox and workspace names of at
  most 19 lowercase letters, digits and hyphens. A sandbox id (`sbx_` and
  32 hex digits) is neither, so a sandbox whose name the gateway does not
  take is created as `p-` and 17 hex digits of the SHA-256 of its name (68
  bits), with its own name in the annotation `parley.name`, which the
  client reports wherever it names a sandbox (`GetSandbox`,
  `ListSandboxes`, `ListProposals`). A workspace name is the operator's:
  an `openshell_workspace` the gateway refuses stops the start, naming the
  key.
- **A typed policy replaces the built-in one whole.** A policy that holds
  network rules only leaves the sandbox without a filesystem policy, and
  its first process exits at once. Every policy the client sends holds the
  filesystem part of the gateway's built-in policy (`include_workdir`,
  read-only `/bin`, `/usr`, `/lib`, `/proc`, `/dev/urandom`, `/etc`,
  `/var/log`, read-write `/tmp` and `/dev/null`, Landlock `best_effort`),
  with the sandbox's working directory added to the read-write paths.
- **A network rule needs binaries, and names no providers.** The gateway
  lets no program through a rule that names none: a rule with endpoints and
  without binaries, as the hub writes its own, gets the glob `/**`, every
  program. The hub's rule body (`ruleBody` in `internal/sandbox`) is
  OpenShell's rule with `providers` and an endpoint's `scheme` and `paths`
  added: an endpoint with a scheme becomes a `rest` endpoint with the
  access preset `full` per path glob, an endpoint with paths and no scheme,
  or with a scheme and a protocol, path, access or rules of its own, is
  `unsupported`, and the providers are not sent, since the gateway lets an
  attached provider's credential reach only the endpoints of its profile.
  A rule left with neither endpoints nor binaries, such as a credential's,
  which names its provider only, allows nothing and is not sent.

- **A rule reaches a private address only when it lists it.** The gateway
  refuses a connection to a private address unless the endpoint that
  allows it lists the address (`allowed_ips`), whatever the endpoint's
  host says, and the rule it proposes after a denial lists none. So an
  approved proposal for a service addressed by its IP address, and the
  workspace rule made of it, allowed nothing. An endpoint for connections
  (one without a protocol) whose host is an IP address is sent with that
  address listed, and `ApproveProposal` adds the approved rule again under
  its name, which replaces it, with its addresses listed. The hub's own
  rule and other `rest` endpoints are sent as before: the gateway refuses
  an endpoint that differs in its addresses from a provider profile's
  endpoint for the same host and port. A rule that names a host by a name
  that resolves to a private address still allows nothing. The sandbox
  loads a changed policy when it next polls for it, about ten seconds
  after an approval.

## What the client does inside the sandbox (design decision 19 amended again)

Design decision 19 had the client answer `unsupported` for every operation
the SDK has no call for and never imitate one with other calls. With SDK
v0.1.9 that left a sandbox without a main process, its output, the policy
log's denials and checkpoints (issue #278). The decision is amended: where
the gateway can carry an operation out and the result is the operation's
own, the client does it with commands it runs in the sandbox
(`internal/sandbox/runtime/openshell/inside.go`, `logs.go`). The rule that
stands is the other half of the decision: no sandbox runs with less than it
was asked for, and an operation the client cannot carry out is
`unsupported`. The interface's comment (`runtime.Client`) says so, and
[ADR 13](../adr/13-do-inside-the-sandbox-what-the-openshell-sdk-has-no-call-for.md)
records the decision.

- **The main process.** The gateway takes a sandbox's main process as the
  command it is created with, and starts it at once, before the hub has
  checked the workspace out. `runtime.SandboxSpec` therefore carries the
  main command (`Main`), which the provisioning sets, and the client
  creates the sandbox with a gate as its command: a shell script that waits
  in the sandbox until `RunMain` releases it and then becomes the command,
  in the working directory, with its output appended to two files.
  `RunMain` writes the release. It is `unsupported` for a sandbox created
  without a main command, or with another one. The gateway's own record of
  the main process (its exit code, its restart) is the workload's, since
  the gate replaces itself with it. A sandbox whose main process ends
  stops being ready at the gateway: no command runs in it afterwards.
- **The main process's output.** `Logs` of the process source runs a
  script in the sandbox that prints what was appended to the two output
  files since given byte offsets, once or every second. Every time it
  prints, it notes the time and the files' sizes in an index file; a line
  has the time of the first note that covers its last byte, so a line read
  again, as after a restart of the hub, has the time it had, and the hub's
  rule for taking a log up again (the lines of the last stored second are
  left out by count) holds. A line the hub was not running for gets the
  time it is first read at, not the time it was written. The gateway does
  not stop a command whose stream the client closed, so a following reader
  ends itself when a later one has taken its place. The output files are
  not rotated. The output of the last second before a main process ends
  may be lost, since the sandbox takes no command after it.
- **The policy log.** `Logs` of the policy source reads the log lines the
  gateway keeps of the sandbox (`Sandboxes().GetLogs`, and
  `SandboxLogsWatch().WatchLogs` to follow them) and delivers the
  supervisor's decisions among them: `NET:OPEN … ALLOWED|DENIED <program>
  -> <host>:<port>` for a connection and `HTTP:<method> … ALLOWED|DENIED
  <method> <url>` for a request on an inspected connection, which names no
  program. No line names the provider of a credentialed request, so
  `LogEntry.Provider` stays empty. The gateway keeps a bounded number of
  lines; a read asks for the last 10,000. A followed log cut to its last
  entries (`Follow` with `Tail`) is `unsupported`; the hub never asks for
  one.
- **Upload, and input on stdin.** `Upload` writes the file with commands:
  the bytes travel as arguments of `printf`, letters and digits as they
  are and every other byte as an octal escape, 48 KiB of the file a
  command, since the gateway refuses an argument over 32,768 bytes and a
  command over 262,144. It creates the parent directories and sets the
  mode with `chmod`. That is one command, some 30 ms, per 48 KiB: enough
  for a checkpoint's bundle, which a restore uploads, and slow for
  hundreds of megabytes. `Exec` and `ExecStream` with input write the input
  to a file of the client's directory the same way and run the command
  with the file as its standard input; the file is removed as soon as it
  is open.
- **Download.** `Download` checks that the path is a file (`test -f`) and
  streams what `cat` prints, which the gateway carries byte for byte. It
  ends with an error, not with the end of the file, when the command fails
  or the stream breaks.

The client's files are in `/tmp/.parley` in the sandbox
(`openshell.DefaultSandboxDir`; `Deps.SandboxDir` names another, which the
tests use). The workload can read and change them: they hold nothing it
could not print or read itself.

These need more of the image than the contract of PRD §13.9 asks: a POSIX
`sh` with `printf`, `cat`, `tail`, `head`, `wc`, `date`, `sleep`, `mkdir`,
`chmod` and `rm`, for a sandbox with a main command, for a checkpoint and
its restore, for an upload and for an exec with input. The reference
sandbox image has them.

## The working directory (design decision 19 amended)

Design decision 19 had the client refuse a request with a part the SDK
cannot carry, a working directory at creation included, so that no sandbox
ran outside the directory it was asked for. The SDK has no working
directory at creation, so with that refusal every provisioning ended
`failed` with `provision_failed`. The decision is amended for the working
directory: `CreateSandbox` creates the sandbox without one, with the
directory writable in its filesystem policy (see the previous entry), and
every command runs with the working directory its request names. The hub
names `/workspace` in every exec it runs, the checkout, checkpoints, the
terminal and an exec request without `workdir` included; an exec without
one would run in the image's working directory.

The gateway does not create the directory, and a sandbox's user cannot
create it in the read-only `/`. The image therefore holds `/workspace`,
writable by its default user: the reference sandbox image creates it, and
the image contract's check (`image.CheckContract`) runs its `git init` in
it. This goes beyond the image contract of PRD §13.9, which asks for `git`
only.

What stands of design decision 19: `CreateSandbox` with a base document
(the SDK takes typed policy rules, not a document) and `StartSandbox` with
a policy value or an environment are `unsupported` without an SDK call,
and a rule body with a member the SDK's network rule has no field for is
`unsupported`. With SDK v0.1.9 no sandbox can be created with a base
policy, and none started again with its policy and environment. A caller
(package 45 for creation, 47 for start) gets `unsupported` and gives its
own answer, `502 sandbox_runtime_error` or a failed sandbox. A profile that
names a `policy` file cannot start against this implementation anyway
(`ValidatePolicy` is unsupported). Of the file routes of package 46, the
upload of one file works against a real gateway; the upload of a tar
stream needs `MakeDir`, and every download asks `Stat` first, which are
`unsupported`.

The SDK reports nothing of a sandbox's working directory, which counts as
present while the sandbox exists.

## The OpenShell implementation's checks

The contract (`runtimetest.RunContract`) runs against the implementation
over the test gateway, with what the SDK's in-memory client does not
implement (exec, policy drafts) added in the package's tests: commands run
as processes of the host, with the contract's directory `/w` in a directory
of the test, and draft chunks are kept in memory. The contract's two tests
of the main process are skipped, since their sandboxes are created without
a main command. The gateway holds the provider profile `anthropic`, with one
credential, which the contract's providers name, as a gateway that ships it
does; a profile the client installs is reported in scope `workspace`, as
the gateway reports it. Only the policy value test creates its sandbox in
`/w` with a base document (`contractSpec`); this implementation refuses
that as `unsupported`, so the test is skipped, as is the start of the stop
and start test, which carries a policy value, and every assertion about an
operation the SDK lacks. Every other test creates its sandbox without
either (`plainSpec`) and runs here: exec, with input too, the exec stream,
the terminal, providers, provider profiles and proposals included. What the
client does inside a sandbox is tested with the implementation, with the
gate, the readers and the input file run by the host's shell: the main
process held until `RunMain`, its output followed and read again with the
same times, the policy log read from log lines, a command's input and a
file's upload and download.
The backend sets `EndpointsWithoutScheme` (see above). What the client
sends of a profile, a provider, a sandbox's policy and name, and its
refusals without an SDK call, are tested with the implementation.
The error-kind rows that need a gateway (an image the gateway
refuses, an unauthenticated answer, a server error, a refused connection)
are checked with SDK errors given to the client and, for the refused
connection, a real SDK client to a closed loopback port. The validation of
a rejected policy is checked through `CreateSandbox`, and the missing path
of `Stat` as an operation the SDK lacks. A stream's freedom from the
30-second bound is checked with `ExecStream`.
What the gateway itself takes is checked by the acceptance suite's sandbox
scenarios against a real gateway (errata 55).

## How the hub runs the section's check and the start-up check

The package has the section checked by its section validator and the hub
compose a runtime factory and a start hook. Because the check runs over the
loaded configuration (see the first entry), the hub gained an unexported
configuration-check stage, `(*Composition).addConfigCheck`, which `Run`
calls right after the load and before any store is opened; `composeSandbox`
(`internal/hub/sandbox.go`) adds `(*sandbox.Service).Configure` to it, so an
invalid section still ends the start with one line and nothing opened.

The parts composed after the sandbox part, and tests, reach the feature
through `(*hub.Composition).Sandbox() *sandbox.Service`: its `Settings`,
`ExternalURL`, `Client` (nil until the check succeeded) and `Version`.
`(*hub.Composition).SetSandboxRuntime(sandbox.RuntimeFactory)` replaces the
factory, a `func(*sandbox.Settings, sandbox.RuntimeDeps) (runtime.Client,
error)` given the hub's scrubber and recorder, whose default is
`openshell.New`; `SetSandboxRecorder(sandbox.Recorder)` gives the recorder
`parleyd` passes once the metrics registry exists. The start hook registers
the gateway token and the OIDC client secret with the hub's scrubber
whatever factory is used.

`GET /version` was extended without the file `internal/server/version.go`
the package names, which did not exist: the handler moved there, and the
server gained `Options.VersionMembers func() map[string]any`, whose members
are written after the build's and cannot replace them. The hub fills it from
the members its parts add with the unexported `addVersionMember`.

## Choices of the start-up check the package leaves open

- A gateway that reports itself not healthy is refused like one that cannot
  be reached, naming `sandbox.gateway_url`.
- A result of kind unavailable at any step names `sandbox.gateway_url`, not
  only at the first call. A refusal of another kind names the key the step
  depends on: `sandbox.openshell_workspace` for the workspace,
  `sandbox.gateway_url` with `server.external_url` for `parley-hub`.
- The endpoint of `parley-hub` takes the port 443 for `https` and 80 for
  `http` when `[server].external_url` gives none.
- `connected` in `GET /version` is the release as the gateway reported it,
  a leading `v` included; the range comparison drops that `v`. A
  pre-release is below its release and build metadata is ignored, as
  semantic versions are compared.
- The deadline of the check is that of a context, which follows the real
  clock, so the hub counts the 30 seconds on the real clock whatever clock
  `hub.Options.Now` gives. The hub's own tests do not wait those 30 seconds:
  the timeout is checked on `RunStartCheck` with a short budget, and the
  hub's exit on a failed check with a gateway that refuses the hub.
- The hub's test of `sandbox_runtime` uses the supported range of
  `compat.go` and a release inside it, not an injected range: the hub takes
  no range of its own. The range is injected (`CheckOptions.Releases`) in
  the tests of the check.

## How the sandbox routes are declared

The package places the feature check at the router's feature-check
position, and the needs-a-user rule and the runtime-error answer after
workspace access and before the handler validates the body; it does not say
how. The feature check is `server.Route.Feature`, which the pipeline runs
after the body checks and before the binding guard. The other two wrap the
route's handler, which runs after every access check, so no new pipeline
position was added. The declarations are methods of `*sandbox.Service`:
`Route` for the routes of the whole hub (the feature check and the
runtime-error answer), `WorkspaceRoute(kind, route, opts...)` for workspace
routes (also the scope `sandboxes:read` or `sandboxes:write` and the
workspace need `read` or `write`, replacing what the route gives) and the
option `NeedsUser`. Since routes are declared before the configuration is
loaded, the feature check reads whether sandboxes are on per request.

- The disabled answer's message is `sandboxes are not enabled on this hub`.
- The runtime-error wrapper answers only an error of kind `ErrUnavailable`
  or `ErrUnsupported`, tested with `errors.Is`, that is not already a
  `*server.Error`: an error of no runtime kind stays `500 internal`, though
  `runtime.KindOf` would take it for unavailable, so that a fault of the hub
  is not reported as the runtime's. Its message is the runtime error's text
  passed through the hub's scrubber, which the start hook gives the service
  with `SetScrubber` whether or not sandboxes are on.
- There is no binding guard yet; the declarations need none of their own,
  since it is a pipeline position.

## The no-widening decision's details

The package gives the decision for the admin token, API keys and PATs and
leaves the rest open. The code follows these rules:

- A caller of any other credential type, and a request without an
  authenticated caller, covers no hub credential (it still covers a sandbox
  without one), so the decision fails closed.
- A PAT's scopes are compared by `identity.Satisfies`, the scope check's
  rule, so `git:write` counts for a hub credential's `git:read`; the
  subset rule of token minting, which compares exactly, is not used.
- The refusal's message names the first scope of `hub_access.scopes`, in
  its order, that the PAT does not satisfy (`this token does not hold
  "<scope>", which the sandbox's hub credential holds`); when every scope is
  held, `this token is limited to paths and the sandbox's hub credential is
  not`, or the first glob of `hub_access.paths` no PAT glob covers
  (`paths: "<glob>" of the sandbox's hub credential is not covered by a glob
  of this token`).

## The profile list's details

The package fixes the members of an item of `GET /sandbox-profiles` and
writes `ttl` and `idle_timeout` "in the largest unit that divides them",
with the examples `4h`, `30m` and `0s`. The code follows these rules:

- The units are those of the duration grammar the configuration is read
  with (`s`, `m`, `h`, `d`), so a whole number of days is written in days: a
  `ttl` of `24h` is listed as `1d`. Every value listed reads back to the same
  duration. Zero is `0s`.
- The route is added in `composeSandbox` (`internal/hub/sandbox.go`, where
  the sandbox part of the composition lives since task 5), not in
  `internal/hub/hub.go`; it is declared by `(*sandbox.Service).ProfilesRoute`
  in `internal/sandbox/routes.go`.
- Query parameters are ignored entirely, a malformed `cursor` or an
  out-of-range `limit` included, rather than read and refused as other
  lists do, because the list is one page by design.
- `policy_summary` is the start-up check's hosts, sorted again on output;
  a profile on the built-in policy, and a validated policy that allows no
  host, both list `[]`. Every other list member is `[]` when empty, never
  `null`.

## The hub-wide sandbox list's details

The package asks for `GET /sandboxes` for the admin token alone, over a
sandbox source that package 45 registers, and leaves its shape open. The
code follows these rules:

- The caller is checked with `server.Caller.Admin`, the admin token, inside
  the handler, after the feature check and before the query or the source
  is read. `identity.MarkAdmin` is not used, since it also admits the API
  keys of users with role `admin`. The route has no scope, so a PAT, whatever
  its scopes, reaches the handler and gets `403 forbidden` with the message
  `only the admin token may list every sandbox of the hub`.
- The source is `sandbox.Source` in `internal/sandbox/source.go`, with the
  one operation `List(ctx, Filter{State, User}, after *Position, limit)`;
  `Position` is `{created_at, id}` and is what the cursor carries. An `Item`
  carries `CreatedAt`, `ID` and the `Object` the list writes as it is. It is
  registered with `(*sandbox.Service).RegisterSource`, while the hub
  composes or in a start hook; a second registration replaces the first.
- The checks run in this order: the admin token, then `limit` and `cursor`
  (`server.ReadPage`, which binds the cursor to the query, so a cursor of
  other filters is `400`), then `state`. A `state` that is present and empty
  is refused like any other unknown state; an empty `user` selects every
  user.
- An error of the source is passed on without its chain (`%v`), so that it
  is `500 internal` even when it carries a runtime error's kind: the list
  never comes from the runtime, and the runtime-error answer of
  `Service.Route` must not take it for one.
- The route is added in `composeSandbox` (`internal/hub/sandbox.go`), not in
  `internal/hub/hub.go`, beside the profile list.
