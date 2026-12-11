---
spec_id: "70"
spec_name: "oidc_provider"
title: "Log in through any OpenID Connect provider"
status: "active"
created_at: "2026-12-11T17:06:05Z"
intent_hash: "0b1549441b572baa860679b21a0f5aeb37c6bde4845d35fa01b79f7810dbcc3b"
contract_hash:
  requirements.json: "e6f4fc03eeedc4d7d65c61b0feb175f260de8032672e4537574565e5c536acdb"
  tasks.json: "ec210f4a68b53a862afc524736f7c67136e46ab7c76af74b4a31e612ad013937"
schema_version: 3
source: "github.com/agent-fox-dev/apikit .specs/22_oidc_provider/prd.md"
---
# Log in through any OpenID Connect provider

## Intent

Let an organisation that runs Parley use the identity provider it already has, such as Keycloak, instead of only GitHub or Google: an operator names an OpenID Connect provider in the hub's configuration, by its issuer or by its endpoints, and people then sign in through it exactly as they do through GitHub today.

## Goals

- With one `[[oauth.providers]]` table of type `oidc` that names a Keycloak realm's issuer, a client id and a client secret, `parley login` signs a person in through that realm and stores their API key.
- A user who signs in this way carries the table's name as `provider`, the provider's subject identifier as `provider_id`, and the provider's username.
- A configuration with `github`, `google` and several `oidc` tables side by side loads, and each is offered by `GET /api/v1/auth/providers`.
- A hub whose OpenID Connect provider is down still starts and serves every request that does not sign in through that provider.
- A configuration that loads today loads unchanged and behaves as before.
- `docs/configuration.md`, `docs/api.md` and `docs/cli.md` describe all three kinds of provider and what to set up at Keycloak.

## Non-goals

- Changing how the `github` and `google` providers work.
- Limiting sign-in to some of the provider's users, by group, role or claim. The provider decides who may use the client; whoever it lets through becomes a user, as today.
- Verifying an ID token. The user's identity is read from the provider's userinfo endpoint with the access token, as for `google`; no signature is checked and no signing keys are fetched.
- PKCE and the `nonce` parameter. The flow stays the authorization code flow with a client secret that the hub has today.
- Logout at the provider, refresh tokens, and keeping a session with the provider. A sign-in ends with the hub's own API key.
- Linking one person's identities at two providers into one user.
- A setting for a private certificate authority of the provider. The hub trusts the system's authorities; on Linux the Go runtime reads more from `SSL_CERT_FILE` and `SSL_CERT_DIR`.
- New REST routes.
- A rule that treats the bootstrap `admin_email` differently for an `oidc` provider (see Design Decision 9).

## Background

- Parley does not use apikit; its login is its own code. The feature this package adopts was specified for apikit in that repository's package 22; the behaviour is the same, the names and the answers are Parley's.
- Providers are the `[[oauth.providers]]` tables of the hub's configuration file. `checkOAuth` in `internal/config/config.go` reads them: the keys are `name`, `client_id`, `client_secret`, `authorize_url`, `token_url` and `userinfo_url`, all strings; `name` must be `github` or `google` (`oauth.providers[<index>].name: must be github or google`); a name used twice is refused; each written URL must be an absolute `http` or `https` URL. A table becomes a `config.Provider`, with the provider's public endpoints filled in where the file gives none. Every error names the key as `oauth.providers[<index>].<key>` and never a value, so that a client secret does not reach a log.
- `internal/identity/provider.go` holds what the configuration does not: per provider name, the scope and the extra query parameters of the authorize URL (`google`: `openid email profile` and `response_type=code`).
- `GET /api/v1/auth/providers` (`listProviders` in `internal/identity/routes.go`) is public, paged, ordered by name, and answers each provider's `name` and `authorize_url`, the provider's authorize endpoint with `client_id` and the scope. The route's `Cache-Control` is `public, max-age=300`. The client adds `redirect_uri` and `state`.
- `POST /api/v1/auth/callback` (`callback` in `internal/identity/login.go`) takes `provider`, `code`, `redirect_uri` and `expires`. It validates the body first (an unknown provider is `400 invalid_request` with `provider is not a configured identity provider`; a redirect address must be `http` on `localhost` or `127.0.0.1`, or on the hub's `external_url`), then reads the identity through `identity.OAuthClient` (`internal/identity/oauth.go`): the code is exchanged at the token endpoint with the client id and secret in the form body, and the user is read with the access token. A rejected code is `401 unauthenticated` with `the identity provider rejected the code`; a provider that fails, or vouches for no e-mail address, is `502 upstream_error` with `the identity provider failed`. Both texts are fixed, so nothing of the provider's answer reaches the client.
- The `google` reading takes `sub`, `name`, `email` and `email_verified` from the userinfo endpoint and refuses an address that is missing or not verified. A user is found by `(provider, provider_id)`; an empty username becomes `<provider>-<provider_id>`; a username taken by another user gets the first free of `<name>-2` to `<name>-10` at the first login; a blocked user is refused with 403; an e-mail that is another user's is refused with 409. The first user whose e-mail is the bootstrap `admin_email` becomes an admin while no admin exists.
- `parley login` (`internal/cli/login.go`) reads `GET /auth/providers`, looks for the provider named by `--provider`, whose default is `github`, opens the browser at its `authorize_url` and waits for the code on `http://127.0.0.1:<port>/callback`. A provider that is not listed is a client error, exit status 2: `the hub does not offer the identity provider "<name>"; it offers <names>`, or `the hub offers no identity provider, so "<name>" cannot be used` when the list is empty.
- The hub composes the identity service in `internal/hub/identity.go`, in a start hook that runs before the first request is served. The hub logs through `Runtime.Logger`, a `*slog.Logger`.
- `docs/configuration.md` has the section "Sign-in providers", `docs/api.md` describes the login routes, `docs/cli.md` describes `parley login`.

## Requirements

### Configuring an OpenID Connect provider

An operator adds a provider by writing a table, with no code.

A `[[oauth.providers]]` table gains three optional keys: `type` and `issuer`, strings, and `require_verified_email`, a boolean. The keys it has today keep their meaning. `type` is `oidc` or left out. Left out, the table is what it is today: its name must be `github` or `google` and picks that provider.

With `type = "oidc"`:

- `name` is the operator's choice: 1 to 32 characters of `a-z`, `0-9`, `-` and `_`, starting with a letter. It is what `--provider` takes, what `GET /auth/providers` lists and what is stored as the user's `provider`. `github` and `google` cannot be used.
- `client_id` and `client_secret` are required and not empty, as for every provider.
- The provider's endpoints come from `issuer`, from the three keys `authorize_url`, `token_url` and `userinfo_url`, or from both. A URL written in the table wins over the discovered one.
- `issuer` and each written URL must be an absolute URL with a host whose scheme is `https`, or `http` when the host is `localhost` or `127.0.0.1`, with any port.
- `require_verified_email` is `true` when left out.

Several `oidc` tables may be configured, each with its own name, beside `github` and `google`.

Failures, each of which keeps the configuration from loading, so that the hub does not start, with an error that names the table and the key as `oauth.providers[<index>].<key>` and holds no value of the table: a `type` that is not the string `oidc` (key `type`); a name without `type` that is not `github` or `google` (key `name`); with `type = "oidc"`, a name that breaks the rule above or is `github` or `google` (key `name`); a name an earlier table has, whatever the types (key `name`, as today); with `type = "oidc"`, neither `issuer` nor all three URLs (key `issuer`); an `issuer` or URL of an `oidc` table that breaks the URL rule (that key); `issuer` or `require_verified_email` in a table without `type = "oidc"` (that key); a `require_verified_email` that is not a boolean (that key).

A table without `type` keeps today's URL rule, an absolute `http` or `https` URL.

### Flow: Reading the provider's discovery document

The hub does not depend on the provider to start.

A provider is ready when every endpoint it needs is known. An `oidc` provider with all three URLs written is ready at once, with or without `issuer`, and its discovery document is never read. `github` and `google` are always ready.

For each other `oidc` provider the hub reads the discovery document when it starts, before it serves its first request, from the configured `issuer` without a trailing `/`, followed by `/.well-known/openid-configuration`, with a timeout of 10 s. The documents of several providers are read at the same time, so that the start is delayed by at most 10 s however many providers are down. The document is accepted when the answer has status 200, is a JSON object whose `issuer` equals the configured `issuer` as a string, one trailing `/` removed from both, and holds `authorization_endpoint`, `token_endpoint` and `userinfo_endpoint` for every endpoint the table did not write, each under the URL rule of a written URL.

When the document was accepted, the provider is ready, and the document is not read again until the hub restarts. When it was not, the hub starts all the same and logs a warning with the provider's name and the reason: the provider did not answer (unreachable or timed out), the status was not 200, the answer was not JSON, the document names another issuer, or the name of the endpoint that is missing or refused. The log holds nothing of the provider's answer and no client secret.

A provider that is not ready is left out of `GET /auth/providers`, and while at least one configured provider is not ready the answer carries `Cache-Control: no-store` instead of `public, max-age=300`, so that no cache keeps the shorter list after the provider came back.

The hub reads the document again at a request that lists the providers or names the provider in `POST /auth/callback`, at most once every 30 s for each provider, counted from the start of its last read. The request that starts a read waits for it, at most 10 s, and sees its result. A request inside the 30 s, and a request that arrives while a read is running, starts no read and gets the provider as not ready.

Failures: `POST /auth/callback` validates its body first, as today, an unknown provider still being 400. Naming a known provider that is not ready, it answers `503 unavailable` with the message `provider unavailable: <name>`, calls no endpoint of the provider but the discovery document, and creates no user and no key. A provider that changes its endpoints while the hub runs is followed only after a restart.

### Flow: Logging in through an OpenID Connect provider

A person signs in as through GitHub; only what is read from the provider differs.

A ready `oidc` provider is listed by `GET /auth/providers` with its `name` and its `authorize_url`: the authorization endpoint with `client_id`, `response_type=code` and `scope=openid email profile`, query parameters the endpoint already carries being kept. `POST /auth/callback` with the provider's name exchanges the code at the token endpoint, sending the client id and secret in the form body as today, and reads the userinfo endpoint with the access token.

From the userinfo answer: `sub`, a non-empty string, is the user's `provider_id`; `email`, a non-empty string, is the e-mail; the username is `preferred_username`, or `name` when that is empty after trimming, or the hub's existing `<provider>-<provider_id>` when both are; `name` is the full name of a new user. Everything after that is today's sign-in: the user is found by `(provider, provider_id)` or created with a personal org, a blocked user is refused, a username taken by another user gets today's numeric suffix, the user's live API keys are revoked and the answer carries the user and a new API key.

An e-mail counts as verified when `email_verified` is the JSON boolean `true`. Absent, `false`, or any other value or type, the string `"true"` among them, counts as not verified and is no decoding failure. With `require_verified_email = false`, the e-mail is accepted whatever `email_verified` says.

Failures, each creating and changing no user and no key: a rejected code, `401 unauthenticated` as today; a userinfo call that fails, answers another status than 200, answers no JSON object, or answers without a non-empty string `sub` or without a non-empty `email`, `502 upstream_error` with today's `the identity provider failed`; an e-mail that is not verified while `require_verified_email` is `true`, `502 upstream_error` with the message `the identity provider has not verified the e-mail address`. The `github` and `google` providers' own answers do not change.

### Choosing the provider in the CLI

A hub with one provider needs no `--provider`.

The default of `--provider` becomes empty, and its help says how the provider is chosen. `parley login` without `--provider` uses the hub's only provider when the list it reads from `GET /auth/providers` holds exactly one, whatever its name. When the list holds several it uses `github` if that is one of them, as today. `--provider <name>` always means that provider.

Failures, each opening no browser, sending no `POST /auth/callback` and saving nothing, with exit status 2: without `--provider`, several providers and none named `github`, a usage error `--provider is required: <names>`, the names sorted and separated by `, `; without `--provider` and no provider listed, a client error `the hub offers no identity provider`; `--provider` naming one that is not listed, today's two client errors.

### Documentation

`docs/configuration.md` describes the three kinds of provider and every key in its section "Sign-in providers", what the hub does when the provider is down, and how to set up a Keycloak client: a confidential client with the standard flow, a redirect address on the loopback interface with any port, and the scopes `email` and `profile`; it holds an example table for Keycloak and says what `require_verified_email = false` means for the bootstrap `admin_email`. `docs/api.md` describes the `oidc` provider's claims, the 503 of `POST /auth/callback` and the `Cache-Control` of `GET /auth/providers`. `docs/cli.md` describes how `parley login` chooses the provider.

## Design Decisions

1. **How is an OpenID Connect provider told apart from the built-in ones?** By a new key `type = "oidc"`; without it the name picks `github` or `google`, as today. Why: The name of such a provider is the operator's and several may coexist; every existing configuration keeps loading. Taken from the apikit package.
2. **Issuer or endpoints?** Either: `issuer` with discovery, the three URLs written out, or both, a written URL winning. Taken from the apikit package.
3. **Which username does a user get?** `preferred_username`, then `name`, then the existing fallback; not configurable. Taken from the apikit package.
4. **Must the e-mail be verified?** Yes, unless the table says `require_verified_email = false`. Why: safe by default, usable with an internal provider that does not verify addresses. Taken from the apikit package.
5. **Does the hub need the provider to start?** No: it starts, leaves the provider out until its discovery document was read, and answers 503 for it meanwhile. Why: A hub that cannot start because its identity provider is down also locks out every caller with an API key or a token, who needs no provider. Taken from the apikit package.
6. **Where does the identity come from?** The userinfo endpoint, read with the access token; no ID token is verified. Why: It is what the `google` provider does and needs no key handling. Taken from the apikit package.
7. **Which names may an `oidc` provider have?** Lower-case letters, digits, `-` and `_`, at most 32 characters, starting with a letter, and not `github` or `google`. apikit also reserves `local`, the provider of its local users; Parley has no local users, so `local` is a name like any other. Decided in this run.
8. **What do the errors and answers say?** Parley's own: a configuration error names `oauth.providers[<index>].<key>` and no value, as every error of `checkOAuth` does; the refusals of a login keep Parley's fixed texts and error types, and the two new ones are `503 unavailable` `provider unavailable: <name>` and `502 upstream_error` `the identity provider has not verified the e-mail address`. Why: apikit's texts belong to apikit's API; Parley's clients know Parley's. Decided in this run.
9. **Does an unverified e-mail earn the bootstrap admin role?** Yes, as any e-mail a provider gives: with `require_verified_email = false` the operator vouches for the provider's addresses, and the first user whose address is `admin_email` becomes an admin while none exists. `docs/configuration.md` says so. Why: The key is the operator's explicit choice for a provider they trust, and a second rule for one key would make the admin bootstrap depend on the provider. Decided in this run; reported to the person as the one decision to weigh.
10. **In which order does `POST /auth/callback` refuse?** The whole body first, as today (provider known, redirect address allowed, `expires`), then the 503 of a provider that is not ready, then the provider is called. apikit answers the 503 before it checks the redirect address; Parley keeps its rule that a body is judged before anything else is. Decided in this run.
11. **How is the 30 s between two reads counted?** For each provider, from the start of its last read, on the hub's clock. A request that starts a read waits for it; one that arrives while a read is running starts no second one and gets the provider as not ready. Taken from the apikit package.
12. **How is the discovered `issuer` compared?** As a string, after one trailing `/` is removed from both. Taken from the apikit package.
13. **Does the scheme rule apply to `github` and `google` tables?** No, to `oidc` tables only; a table without `type` keeps today's rule. Why: A configuration that loads today keeps loading. Taken from the apikit package.
14. **What does `parley login` do without `--provider` when the hub lists no provider?** It fails with `the hub offers no identity provider`, without a provider's name. Why: apikit keeps naming `github` there; Parley's message would name a provider nobody asked for. Decided in this run.
15. **Over what does `parley login` choose?** Over the items of the one answer of `GET /auth/providers` it reads today, the list's first page. Why: The command reads no second page today, and a hub with more providers than a page holds is not a case this package serves. Decided in this run.
16. **Is a new error kind needed?** Yes, one: the identity client reports an unverified e-mail of an `oidc` provider apart from a failing provider, so that the callback can answer its own message. `google`'s unverified address stays a failing provider. Decided in this run.
17. **Where is the Keycloak set-up described?** In `docs/configuration.md`, section "Sign-in providers"; Parley has no `docs/authentication.md`. Decided in this run.
18. **Is this one package?** Yes, with the `full` profile: four requirements (configuration, discovery, login, the CLI's choice) that only together let a person sign in through Keycloak. The documentation is part of each task, not a requirement: no check reads a document.
19. **Is a separate PRD written under `docs/prd/`?** No. The source is the apikit package's PRD, and this file holds what Parley takes from it. Decided in this run.

## Dependencies

- Package 03, `server_lifecycle_and_configuration` (active, every task done): the configuration loader and the `[[oauth.providers]]` tables this package extends.
- Package 04, `authentication_and_login` (active, every task done): the providers route, the callback, the identity client and the sign-in rules this package extends. Its erratum keeps the providers' public endpoints in `internal/config`.
- Package 09, `cli_foundation` (active, every task done): `parley login`, its errors and exit statuses.
- An OpenID Connect provider with a discovery document or known endpoints, a confidential client, and a redirect address on the loopback interface that allows any port.
- No new Go module: the standard library's HTTP client and JSON decoding do what the existing providers already do with them.

## Verified External API

### Keycloak's discovery document

Taken from the apikit package, which read it from a realm of a Red Hat build of Keycloak (2026-12-11) at `<issuer>/.well-known/openid-configuration`, the issuer being `https://<host>/realms/<realm>`: JSON with `issuer` equal to that URL, `authorization_endpoint`, `token_endpoint` and `userinfo_endpoint`, `token_endpoint_auth_methods_supported` including `client_secret_post`, `scopes_supported` including `openid`, `email` and `profile`, and `claims_supported` including `sub`, `name`, `preferred_username` and `email`. Not read again in this run, and no login through it was tried.

Status: **unverified**

### Keycloak: `email_verified` and loopback redirect addresses

Assumed: the userinfo endpoint answers `email_verified` with the scope `email`, and a Keycloak client can allow a redirect address on `127.0.0.1` with any port. Neither was read or tried.

Status: **unverified**

## Glossary

- **OpenID Connect provider**: An identity provider that speaks OpenID Connect: an authorization endpoint, a token endpoint and a userinfo endpoint, usually announced in a discovery document.
- **issuer**: The URL that identifies an OpenID Connect provider; for Keycloak, the URL of a realm.
- **discovery document**: The JSON document at `<issuer>/.well-known/openid-configuration` that names the provider's endpoints.
- **userinfo endpoint**: The provider's endpoint that answers the signed-in user's claims for an access token.
- **claim**: One named value about the user that the provider reports, such as `sub`, `email` or `preferred_username`.
- **ready**: Of a provider: every endpoint it needs is known, written in the table, the provider's public one, or read from the discovery document.
