# Errata: 69_forge_ingress_for_registered_forges

Where the implementation of package 69
(`.specs/69_forge_ingress_for_registered_forges`) differs from what the
package says, or settles what it leaves open. The package was implemented
against aflib's `issuex` v0.11.0 as tagged.

## The webhook API

- The package's `external_apis` for a forge's webhook scheme were guesses.
  The tagged `issuex.Forge` has a field `Webhook *issuex.WebhookScheme`
  (nil: the forge takes no deliveries), a struct, not an interface. Its
  `Recognises(h)` and `HeaderOnly()` are as guessed; there is no
  `Identity`: `Verify(h, body, secret) (Delivery, error)` proves the
  delivery and gives its id and event name in one call, failing with
  `issuex.ErrDeliveryUnverified` or a `*issuex.DeliveryError` naming the
  field (`id`, `event`). `Event.Number` is an `int`, and the branches are
  `HeadBranch` and `BaseBranch`.
- `issuex.DeliveryForge` asks the registered forges in registration order
  only, so the hub does not use it: `deliveryForge`
  (`internal/forge/ingress.go`) orders the registrations itself, the
  workspace's forges first, and asks each scheme's `Recognises`.
- The forges of a workspace are resolved for the ingress by `targetForge`
  (`internal/forge/resolve.go`): `Resolve`'s first checks, in its order
  (the API URL setting, the remote, `forgeOf`), without its credential and
  without requiring a default API URL, since `Resolve` reads `GIT_PAT`.
- Because `Verify` checks the identity too, a forge whose proof is a header
  alone is verified with no body before the body is read, and only
  `ErrDeliveryUnverified` is refused there (`401`); the id and the event
  name are answered after the body, so the order of the refusals is as
  before: `401` before `413`, `413` before `400`.
- `forge.Reduce` keeps its signature; its kind is the registered name of
  the forge that took the delivery, whose scheme it asks. A name with no
  registration or no scheme reduces with an empty scheme: a body that is
  not one JSON object is `malformed`, any other `ignored`.
- `issuex` returns no repository when a body's events are malformed. The
  hub reads the repository with a copy of the scheme whose `Events` is
  nil, so a `malformed` delivery keeps its target as before.

## Behaviour that changed for GitHub and GitLab

Goal 1 asks that the existing tests pass unchanged. Where keeping today's
answer would mean reading a GitHub or GitLab payload in the hub, which
goal 4 forbids, the hub follows `issuex`. Every test row still runs and
asserts the new answer.

- **The recorded action.** `issuex.Reduction` carries no action. A
  delivery's `action` (in the delivery log) is now the action of the first
  forge-neutral event, cut to 64 bytes, `""` when there is none: GitLab's
  `open` is recorded `opened`, an `update` `edited`, `unlabeled` or
  `labeled`, a merged GitHub pull request `merged`, and an action the hub
  relays nothing for, a ping and a malformed payload `""`. The rows of
  `TestReduce_ReadsTheActionAndTheTargetOfAnyObject` expect `""` (their
  bodies lack the number, so they have no event), with rows added that
  give an action; `TestRecordDelivery_StoresItsFieldsWithoutThePayloadOrTheSecret`
  expects `""` for its unmapped delivery.
- **A GitHub comment on a pull request.** Any non-null
  `issue.pull_request` marks a comment as on a pull request, a string
  included (`TestReduce_RelaysTheEventOfAListedEventAndAction`).
- **A GitLab merge request update.** An `update` whose `oldrev` is present
  and not null, `""` included, is `synchronize`
  (`TestReduce_RelaysTheEventOfAListedEventAndAction`, moved there from the
  ignored updates). An `update` without `oldrev` is ignored even without an
  `iid`, where it was `malformed` (`TestReduce_IgnoresAnUpdateWithoutARelayedChange`).
- **The GitLab sender.** `user.username`, else `user_username`, for every
  hook; before, push hooks read `user_username` only and the others
  `user.username` only (`TestHookEvent_NamesTheForgeLoginAsTheActor`).
- **A GitLab title or description change of `null`** is no longer an
  edit (`TestReduce_IgnoresAnUpdateWithoutARelayedChange`).
- **The GitLab token** is compared by `issuex` with
  `subtle.ConstantTimeCompare` on the raw values, which returns early when
  the lengths differ; the hub compared SHA-256 digests. The secret's length
  can now be told by timing; its content cannot.
- **Which forge a workspace is on** can be told by an unauthenticated
  caller that sends both GitHub's signature and GitLab's token with a body
  over 1 MiB: a workspace on GitHub answers `413` (GitHub's signature is
  checked after the body), one on GitLab `401` (its token before). Before,
  GitHub's header always won and both answered `413`. It follows from
  asking the workspace's forge first and checking a header-only proof
  before the body, both of which the package asks.

## Rules the hub keeps

- An issue, comment or pull request event with a number below 1, a push
  with an empty ref, and a label event with an empty label make the
  delivery `malformed`, as before: `issuex` accepts them, but a hub event's
  resource must not be empty. As a consequence, a GitLab label change with
  an empty title is now `malformed`, where the hub skipped the label
  (`TestReduce_AnswersAMissingOrMistypedRequiredFieldAsMalformed`).
- An event the hub names is checked even when it falls past the 100 label
  events one delivery relays: a label event without its label after the
  hundredth still makes the delivery `malformed`.
- The size cuts (title 256 bytes, label 1,024 bytes, at most 100 labels an
  event, at most 100 label events a delivery) are the hub's; `issuex`
  cuts nothing.

## testforge

- `testforge`'s webhook scheme is set by `internal/forge/forgetest` when it
  registers `testforge`; `forgetest.Registration` still gives a forge
  without a scheme, so the other forges tests register take no
  deliveries. A test that needs a forge signing as GitHub does sets
  `forgetest.GitHubWebhook()` on its registration.
- `forgetest` is test-support code, imported by tests only: no production
  file names `testforge`.
- The delivery table stores any name, so no migration was needed.
