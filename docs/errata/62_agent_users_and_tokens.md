# Errata: 62_agent_users_and_tokens

Where the implementation of package 62 (`.specs/62_agent_users_and_tokens`)
differs from what the package says, or decides what it leaves open.

## An agent's row holds placeholders, and the step only adds columns

The package has the schema step let several agents exist with no e-mail and
no provider identity while two persons still cannot share one. SQLite cannot
relax the uniqueness rules of `users`, and rebuilding the table inside a
step deletes every key, token and membership. The step adds `kind` and
`managed_by` and nothing else; an agent's row stores its id as `email` and
`provider_id` and `''` as `provider`, and every read of a user answers the
three as empty strings. The API and `identity.User` are as the package
says. The decision and what follows from it are ADR 14
(`docs/adr/14-keep-an-agents-row-inside-the-uniqueness-rules-of-the-users-table.md`).
Code: `identity.AgentUsersStep`, `userColumns`, `identity.CreateAgent`;
test: `TestCreateAgent_CreatesAnActiveAgentManagedByTheCaller`.

## A replay answers 200

The package has a replay of `POST /user/agents` and of
`POST /user/agents/:username/tokens` with the same `Idempotency-Key` answer
`201`. The idempotency stage answers every replay of every create route
`200` with the stored body (`internal/server/idempotency.go`), and these
two routes are create routes like the others: the first answer is `201`,
a replay `200` with the same body, for a token without the member `token`.
Tests: `TestCreateAgent_ReplaysTheFirstAnswerAndCreatesNoSecondAgent`,
`TestMintAgentToken_ReplaysTheFirstAnswerWithoutTheTokenValue`.

## A PAT is refused in the access check as well as in the handlers

The package puts the credential rule of `/user/agents` in one place that
every handler of the family runs first. The idempotency stage runs before
the handlers, and its records are kept per user, so a user's PAT shares
them with the user's API key: with the rule in the handlers alone, a PAT
that repeated the `Idempotency-Key` and the body of a create its user's key
had sent would be answered the stored answer, for a token with what the
record keeps of it. The routes of the family carry a mark, and
`(*Service).AdminCheck`, which runs before the idempotency stage wherever
the identity routes are served, applies the same function (`agentCaller`)
to a marked route. The handlers still call it, to learn the caller. Test:
`TestAgentRoutes_RefuseAPAT`, the replay rows.

The package says the PAT is refused "before the body is read". The pipeline
buffers every body and checks its size and media type before any check
runs, so what holds is: before the body is decoded and before any agent is
looked up. A PAT gets the same `403 forbidden` for a valid body and for one
that is not JSON.

## The admin token on `GET /user/agents` is answered as on every route that needs a user

The package refuses the list for the admin token with `403 forbidden`. The
route is marked as needing a user, so the answer is the authenticator's,
with the message "this route needs a user", as on the routes under
`/user`.

## An agent whose manager is blocked is answered "user is blocked"

The package gives the refusal no message. It is the blocked user's own:
`403 forbidden`, "user is blocked", whether the agent or its manager is
blocked. A revoked or expired token of the agent stays `401` meanwhile:
the order of the refusals of a credential did not change. Tests:
`TestAuthenticate_RefusesTheCredentialsOfABlockedUserAndLeavesThemAsTheyAre`,
`TestAuthenticate_AcceptsTheLiveCredentialsOfAUserUnblockedAgain`.

## The scopes of an agent's token are checked where a token is minted, after the agent and the limit

The package has the route refuse a scope outside the six and the minting
hold the rule as well. One place holds it: `identity.MintPAT` reads the
kind of the user the token is for from the store, in its transaction, and
refuses the scope there, for the route and for every other caller. The
route answers in this order: a PAT `403`; a body whose members have the
wrong JSON types `400`; a username that is no agent of the caller `404`;
ten live tokens `409`; then what the minting refuses, `400`. A request for
an agent at its limit whose body is also invalid is therefore `409`, and a
body tells nothing about a username that is not the caller's agent. Tests:
`TestMintAgentToken_RefusesAScopeAnAgentMayNotHoldOrAnInvalidBody`,
`TestMintPAT_HoldsAnAgentToItsScopesWhoeverMints`.

## The reviewer of the first flow needs `workspaces:read`

The PRD's first flow mints the reviewer's token with `changes:read`,
`changes:approve`, `git:read` and `audit:read` and then lists the
workspaces with it. Listing workspaces needs `workspaces:read`; the
package's first execution path mints with it, and so does the end-to-end
test (`TestIdentity_ADeveloperGivesAReviewerAnIdentityAndEndsIt`).

## An agent cannot be the owner of an org

The package refuses an agent as a member of an org and says nothing of
`owner_id`. `POST /orgs` with an `owner_id` that names an agent is refused
too, `409 conflict` with "an agent cannot be the owner of an org", as the
member route refuses it: the id is a user's, so it is not the `400` of an
id that is no user's, and an agent that owned an org would be more than a
reviewer. No other route sets an org's owner. Code: `createOrg` in
`internal/identity/handlers_orgs.go`; test:
`TestCreateOrg_RefusesAnAgentAsOwner`.

## An agent's username has a rule of its own

The package gives the username of `POST /user/agents` the rules of
`POST /users`: present, a string, not empty. `POST /users` is an admin
route, and this one is open to every user with an API key, so a blank
username, one with control characters or of any length could be stored and
listed, and one in the form of a UUID or with an `@` could not be named
where a user selector is read, which takes the first as an id and the
second as an e-mail. An agent's username is therefore 1 to 39 of the
characters `a-z`, `A-Z`, `0-9`, `.`, `_` and `-`, starts with a letter or a
digit, and does not have the form of a UUID; any other is refused
`400 invalid_request` and nothing is created, for an API key and for the
admin token alike. The usernames of persons, which the provider or an
administrator gives, are as they were, and so is an agent created before
the rule. Code: `validAgentUsername` in `internal/identity/agents.go`;
tests: `TestCreateAgent_RefusesABadBodyOrManager`,
`TestCreateAgent_AcceptsEveryUsernameInsideTheRule`.
