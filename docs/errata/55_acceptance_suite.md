# Errata: 55_acceptance_suite

Where the acceptance suite (`test/acceptance`) differs from what package 55
(`.specs/55_acceptance_suite`) says. The suite adds no product code: where
the package and the hub disagree, the scenario follows the hub, and a
difference that leaves a criterion unmet is a tracked issue.

## No test reads the PRD

The package's convention scenario compares its route table with the routes
parsed from `docs/prd/appendix_a_routes.md`. The project's steering forbids
tests that check what a PRD says, so no test reads `docs/prd/`. The table in
`test/acceptance/routes_test.go` was generated once from that index (220
routes under `/api/v1`, every one registered on the hub with the same method
and path), says so in its file comment, and is generated again when the
index changes. Each row is proved against the running hub instead: a request
without a credential is answered 401 (the callback's malformed body 400) and
a method the path lacks is answered 405.

## The configuration directory holds `config.toml` only

A hub that has its admin token refuses to start while `admin_token` is still
in the configuration directory (`internal/identity/bootstrap.go`). The
harness reads the token that `parleyd --admin-email` wrote and deletes the
file before it starts the hub, so the one-binary scenario asserts the
configuration directory holds `config.toml` alone.

## What every hub of the suite is configured with

Besides the server address, `external_url` and the fake identity provider,
every hub gets `[limits] requests_per_minute = 0` (the default 600 a minute
throttles the suite, and git's unauthenticated first requests count against
the loopback address) and `[changes] mergeable_debounce = "0s"` (otherwise
mergeability is reported up to 5 s late). A scenario adds only what it
needs: `[land] max_attempts = 20` for twenty concurrent lands,
`[changes] mergeable_debounce = "5s"`, the default, for the two scenarios
that land many changes at once and read no mergeability (with `"0s"`
every land checks every other open change again at once, CPU the suite
pays for and neither scenario looks at),
`[awareness] max_claims_per_workspace = 1000000` for the writers killed
under load and those writing while a backup runs (they pass the default
1,000 within seconds), `[webhooks] allow_insecure = true` for the loopback
receiver, `[events] retention = "1h"` for the expired cursor (the shortest
retention the hub takes), the variable `SSL_CERT_FILE` naming the fake
forge's certificate for the hubs that reach it, and, against a gateway, a
`[sandbox]` section with the gateway's URL, a token file or the mutual TLS
files, an `openshell_workspace` of its own and the profiles a scenario
names (see "The sandbox scenarios and their gateway"). A hub owns its OpenShell workspace and installs its `parley-hub`
provider profile there, naming its own port, so hubs that run at once
would replace each other's: each gets `pat-` and 12 hex digits of the
SHA-256 of its test's name, short enough for the gateway's 19 characters
and the same from one run to the next, so that runs reuse the workspaces.

## Rows left out of the paging and idempotency sweeps

The paging and idempotency scenarios sweep every list and create route of
the table but eight, each marked in it with its reason; all eight stay in
the envelope scenario's 401 and 405 sweep:

- `GET /api/v1/auth/providers`: the configuration names at most two
  providers, so a list of three cannot exist.
- `GET /api/v1/sandbox-profiles`: the list is one page by design and reads
  no `limit` and no `cursor`
  ([erratum 44](44_sandbox_runtime_and_profiles.md)), so it cannot page as
  the package's criterion asks of every list.
- Five sandbox lists (`/api/v1/sandboxes`,
  `/api/v1/workspaces/:slug/sandboxes`, a sandbox's `logs` and
  `proposals`, and `/api/v1/workspaces/:slug/sandbox-rules`) and the
  sandbox create (`POST /api/v1/workspaces/:slug/sandboxes`): the hubs of
  those two scenarios have no OpenShell gateway. A sandbox scenario,
  `TestSandbox_ListsPageAndTheCreateHonoursIdempotencyKey`, sweeps these
  six against a gateway with the same assertions. It reads a sandbox's
  log with `source=process`, since the policy log of a sandbox is never
  empty: the checkout's own requests are in it.

The five forge lists and five forge creates are swept against the
harness's fake GitHub API, which pages by `per_page` and `page` with a
`Link` header as GitHub does; the workspace writes to it with a `GIT_PAT`
secret.

## Names the package has wrong

The scenarios use the hub's names where the package's differ and the intent
does not: `workspace create --slug`, the version member `number`, the land
attempt trigger `auto_land`, `…/scm/refs/<branch>`, an API commit's
`message` and `op: "put"`, the scope `git:write` (there is no `scm:*`),
`PATCH` of a ref with `sha` and `expected_sha` (there is no `force`), a
policy rule's requirements under `require`, the rebuild status `completed`,
an interdiff of a pure rebase listing every file with `changed: false`, and
`oldest_seq` inside `error`. Every change push carries `-o parley.intent`,
since `changes.require_intent` is on by default.

## Refusals that come from another rule

- An organization member with read-only access is refused before the
  protected-branch rule: over git with `org members have read-only access to
  this workspace; create a task fork to contribute`, over the API with
  403 `forbidden`. The member's rows assert that refusal and an unmoved
  branch; the bound and path-scoped tokens get `protected_branch` as the
  package says.
- A fork's default branch is protected as well as tracking, and the
  protected-branch rule comes first, so a push to the fork's `main` with its
  token is refused with `main is protected; push another branch and open a
  change`. The tracking-branch text is asserted on a tracking branch that is
  not protected, and on `main` pushed with the owner's API key.

## Who may report a check

Only the workspace owner or the admin token may report checks, so the
package's separate "ci" user with write access cannot exist: "ci" is a
second PAT of the owner holding `checks:write` (and `audit:read`,
`changes:read` where it reads the stream). A read-only member may not start
a session on the workspace either; the awareness scenario starts the
member's session on the member's own fork, which the parent then accepts.

## Where the events are, and in what order

A fork's own events (its creation, pushes to it, its expiry) are filed under
the fork's slug, so the agent journey reads the event log without a
workspace filter and the expiry scenario by type. A push maps itself to
changes before its `parley.git.push` is written, so `parley.change.open`
comes before the push event that opened it. Land attempts are listed newest
first, and those within one second in no fixed order, so the race journey
compares each change's attempts as a set.

## The event log's last page

The event log gives every full page a `next_cursor`, as package 52 says, so
a walk with `limit=1` ends on an empty page with `next_cursor: null` rather
than on a last full page with a null cursor. The route table marks that one
row, and the paging scenario allows that end page there only.

## The sandbox scenarios and their gateway

The sandbox scenarios run against an OpenShell gateway or are skipped. Run
against a local gateway of release 0.1.9 (podman, mutual TLS), all nine
pass (issue #278): a fork with a sandbox, placeholders only, an exposed
secret, the refusals, a denied host, a workspace rule, the capacity
limits, checkpoints with a restore and the hub's restart, and the sweep of
the sandbox lists and the create. What the OpenShell client does for them
that the SDK has no call for is in
[erratum 44](44_sandbox_runtime_and_profiles.md).

The variables: the gateway URL alone gates, so a gateway set up halfway
fails the scenarios instead of skipping them;
`PARLEY_ACCEPTANCE_SANDBOX_IMAGE` names an image with `git`, `curl`, a
POSIX shell with its usual utilities and a `/workspace` its user may write
(without it the scenarios fail at once);
`PARLEY_ACCEPTANCE_OPENSHELL_TLS_DIR` names a directory with `ca.crt`,
`tls.crt` and `tls.key`, as the openshell CLI keeps them, for a gateway
that authenticates by mutual TLS, and `PARLEY_ACCEPTANCE_OPENSHELL_TOKEN_FILE`
a bearer token otherwise; `PARLEY_ACCEPTANCE_OPENSHELL_PROVIDER_PROFILE`
names a provider profile with one credential that the gateway holds in
its platform scope (a fresh gateway holds no `anthropic`); and
`PARLEY_ACCEPTANCE_SANDBOX_HUB_HOST` the host the sandboxes reach this
machine at. On a podman machine that host is the address of
`host.containers.internal` (192.168.127.254), not the name: podman
writes the name into the sandbox's `/etc/hosts`, so a connection to it
reaches the gateway's policy as an address no rule names. The harness's
own git calls the hub on the loopback address, since this machine may not
reach that host. The page the scenarios ask for from inside a sandbox is
served on that host too, a private address: an approved rule opens it
because the client lists the address a rule names as allowed (erratum 44).

A tenth scenario runs the tool routes of a sandbox with the real tool
server (issue #300): the listing and a call over REST, the tools of a
caller who may only read, and an MCP client that searches twice, edits and
runs a command, with the request file owned by the workload user, the
index built once and outside the working directory, and a checkpoint that
holds the edit alone. It runs when `PARLEY_ACCEPTANCE_SANDBOX_TOOL_SERVER`
gives the absolute path of `agentkit-tools` in the image, beside the
gateway's variables, and is skipped without it. It passed against the
local gateway with `agentkit-tools` built for Linux from agentkit-go at
`e075393` (`cmd/agentkit-tools`, `CGO_ENABLED=0`) and copied into the
image; the command lines the hub runs needed no change.

An eleventh scenario, behind the same variable, runs `parley mcp
--workspace <fork> --sandbox <id>` as a harness starts it (issue #306): the
session lists the tool server's tools beside the commands, one `code_mode`
script searches, edits, commits and pushes in the sandbox and reads the
change the push opened on the hub, and a command of 100 seconds ends as the
failed result `timeout` at the hub's bound of a minute, which is why the
scenario takes a little over a minute. The harness gives a scenario the
built `parley` as a command it starts itself (`Hub.CLICommand`).

A sandbox applies an approved rule when it next polls the gateway for its
policy, about ten seconds later, and the gateway reports the proposals of
a denial about ten seconds after it; the scenarios wait for both.

## Gaps tracked as issues

- The 1 GiB repository and reference-host scenarios were not run here.
