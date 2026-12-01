# Let other apps sign people in through the hub

## Intent

A Parley user can sign in to another app, such as a web console built on
the hub's REST API, with the same Parley user they use at the terminal. The
hub becomes the app's sign-in provider: the operator registers the app and
its callback with the hub, the app completes the hub's existing OAuth
sign-in and receives the user and an API key, and signing in to the app
never signs the person out of their CLI, nor signing in at the CLI out of
the app.

## Goals

- An operator registers an app by name with its redirect URIs in
  `config.toml`, and after a restart `POST /api/v1/auth/callback` accepts a
  `redirect_uri` equal to one of them; every other URI that is neither a
  loopback listener nor on `[server].external_url` is still refused with
  `400 invalid_request`, before the provider is called.
- A sign-in through an app's redirect URI issues an API key whose `client`
  is the app's name, and revokes no key at all.
- A sign-in through `parley login` or a page of the hub revokes the user's
  live keys of the client `cli` only, so every app key stays live.
- Every Key object shows its `client`; `parley keys list` and
  `parley admin keys list` print it.
- A sign-in may ask for a key that lives 1 or 7 days, besides 0, 30, 60
  and 90.
- When the hub starts, every live key of an app that is no longer
  registered is revoked.
- A hub with no `[[oauth.clients]]` table and no key issued to an app
  behaves exactly as it does today, apart from the new `client` member and
  the two new lifetimes.

## Non-goals

- The app itself: its pages, its own session cookie, its `state` check and
  where it keeps the API key. The app's own work.
- Calls from a browser page straight to the hub: the hub sends no CORS
  headers, and the app's server is the one that posts the code and holds the
  key.
- A credential narrower than an API key for an app (scopes, a workspace
  binding, path limits): an app acts with the person's full authority, as
  the CLI does.
- Registering or removing apps at runtime through REST routes or CLI
  commands: the configuration file is the one place, read at start.
- OpenID Connect, ID tokens, a hub-hosted login page or a consent screen:
  the hub stays a broker in front of GitHub and Google, not an OAuth
  authorization server.
- New identity providers, and the provider-side registration of the app's
  callback (the operator's task, documented in `docs/configuration.md`).
- Any change to PATs: a sign-in still never touches them.

## Background

Signing in is `POST /api/v1/auth/callback`, in
`internal/identity/login.go`: the caller posts `provider`, the OAuth
`code`, the `redirect_uri` the code was issued for and an optional
`expires`; the hub exchanges the code with GitHub or Google
(`internal/identity/oauth.go`), creates or refreshes the user, and answers
the user with a new API key. `GET /api/v1/auth/providers` gives each
configured provider's `authorize_url`, to which the caller adds its own
`redirect_uri` and `state`. `parley login` (`internal/cli/login.go`) is the
one client today.

Two rules of package 04 (PLAT-FR-031, PLAT-FR-032 in
`docs/prd/03_platform.md`) stop another app from using this:

- **The redirect check.** `allowedRedirect` in
  `internal/identity/redirect.go` accepts only `http` on `localhost` or
  `127.0.0.1`, any port and path (the loopback listener of `parley login`),
  and a URI with the scheme, host and port of `[server].external_url`. An
  app at `https://console.example.com/auth/callback` is refused with
  `400 invalid_request`, message `redirect_uri is not allowed: it must be
  http on localhost or 127.0.0.1, or on the hub's external_url`.
- **The revocation at every sign-in.** `signIn` calls `revokeLiveAPIKeys`
  (`internal/identity/store.go`), which revokes every live API key of the
  user before `IssueAPIKey` issues the new one. Signing in to the app would
  revoke the key in `~/.parley/config.toml`, and the next CLI command would
  get `401 credential revoked`; signing in at the CLI would end the app's
  session the same way.

API keys live in the `api_keys` table (`internal/identity/schema.go`) with
`key_id`, `user_id`, the lifetime in days, `expires_at`, `revoked_at` and
`created_at`; nothing records which client asked for a key. The lifetimes a
sign-in may ask for are `keyLifetimes` (0, 30, 60, 90) in `login.go`, and
`parley login --expires` checks the same list (`loginExpires`).
`POST /user/keys/{key_id}/refresh` rotates a key's secret, keeping its id
and lifetime; `DELETE /user/keys/{key_id}` revokes one.
`GET /user/keys`, `GET /users/{id}/keys`, `parley keys list` and
`parley admin keys list` show the Key object.

`internal/config` loads `config.toml`; `[oauth]` holds only
`[[oauth.providers]]` tables today, and the loader refuses unknown keys
with an error naming them, which fails the hub's start.

At the provider, the OAuth application must also allow the app's callback.
A GitHub OAuth App has one callback URL, and a `redirect_uri` must share its
host and port; a GitHub App allows several callback URLs; Google allows
several redirect URIs per client.

## Requirements

### Registering an app

The operator registers each app in `config.toml`:

```toml
[[oauth.clients]]
name = "console"
redirect_uris = ["https://console.example.com/auth/callback"]
```

- `name`: required; 1 to 32 characters of `[a-z0-9-]`; unique among the
  `[[oauth.clients]]` tables; `cli` is reserved.
- `redirect_uris`: required; 1 to 10 entries; each an absolute URL with a
  host and a path, without user information, query or fragment, whose
  scheme is `https`, or `http` only when the host is `localhost` or
  `127.0.0.1`. An entry may appear in one table only.
- At most 20 `[[oauth.clients]]` tables.
- A key the table does not know, a missing key, a value of the wrong type
  or one that breaks a rule above fails the hub's start with the loader's
  configuration error, naming the table index and the key, for example
  `oauth.clients[0].redirect_uris[1]: must be an https URL`,
  `oauth.clients[1].name: "cli" is reserved`,
  `oauth.clients[2].name: "console" is used by oauth.clients[0]`. Nothing
  is served.
- The tables are read at start; a change takes effect at the next start.
- No table is the default: no app is registered.

### The redirect check

`POST /api/v1/auth/callback` takes its client from `redirect_uri`, trying
three rules in this order and using the first that matches:

1. **The loopback listener**, as today: `http` on `localhost` or
   `127.0.0.1`, any port and path. Client `cli`.
2. **A page of the hub**, as today: the scheme, host and port of
   `[server].external_url`, when it is set. Client `cli`.
3. **A registered redirect URI**: the scheme and the host equal one entry's
   without regard to case, the port equals it (a missing port is the
   scheme's default: 443 for `https`, 80 for `http`), the path equals it
   exactly, and the `redirect_uri` has no user information, no query and no
   fragment. Client: that entry's app `name`.

A `redirect_uri` that matches no rule is `400 invalid_request` with the
message `redirect_uri is not allowed: it must be http on localhost or
127.0.0.1, on the hub's external_url, or a redirect URI of a registered
client`. The provider is not called, and nothing is created or revoked.
Every other check of the body, and its order, is unchanged.

So the registered `https://console.example.com/auth/callback` is matched
by `https://CONSOLE.example.com:443/auth/callback` and refused as
`…/auth/callback/`, `…/auth/callback?next=/x`, `…/auth/callback#x`,
`http://console.example.com/auth/callback` and
`https://console.example.com/auth/other`.

### Revocation by client

Every API key records the `client` it was issued to: `cli`, or an app's
`name`. Every key that exists before this change is `cli`.

- A sign-in whose client is `cli` revokes the user's live API keys whose
  client is `cli` and no other, then issues the new key with client `cli`.
- A sign-in whose client is an app revokes no key, and issues the new key
  with the app's name as its client. A person signed in to the app on
  several browsers or devices stays signed in on each.
- `POST /user/keys/{key_id}/refresh` keeps the key's client.
- `DELETE /user/keys/{key_id}` is unchanged; it is how an app signs a user
  out, with the key it holds.
- A sign-in that fails, at any check, revokes nothing and issues nothing,
  as today.
- The answer of a sign-in is unchanged apart from `api_key.client`.

### Keys of an app that is no longer registered

When the hub starts, after the configuration is loaded and before it
serves requests, it revokes every live API key whose client is neither
`cli` nor the `name` of a registered app, with `revoked_at` the start time.

- A key revoked this way answers `401 credential revoked`, as any revoked
  key does, and shows its `revoked_at` and its old `client` in the key
  lists.
- The hub writes one log line at level `info` per such client with the
  client name and the number of keys revoked, and none when there are none.
- An app registered again later does not bring its revoked keys back.
- A key already revoked or expired is left as it is.
- If the revocation cannot be written, the start fails with the store's
  error, as any other start step that fails does.

### The key's client is visible

The Key object gains `client` (string) wherever it is answered:
`GET /user/keys`, `DELETE /user/keys/{key_id}`, `GET /users/{id}/keys` and
`DELETE /users/{id}/keys/{key_id}`. The `api_key` of a sign-in answer and the answer of
`POST /user/keys/{key_id}/refresh` gain `client` too. `parley keys list`
and `parley admin keys list` print it as part of the Key object.

### Lifetimes of a key

`expires` of `POST /auth/callback` accepts 0, 1, 7, 30, 60 and 90 days; 90
stays the default and 0 a key that never expires, for every client. Any
other value is `400 invalid_request` with the message
`expires must be one of 0, 1, 7, 30, 60 and 90`. `parley login --expires`
accepts the same six values; another is exit 2 with `usage_error` and
`--expires must be 0, 1, 7, 30, 60 or 90, got "<value>"`. A refresh keeps
the key's lifetime in days, 1 and 7 included.

### End-to-end flows

- **App sign-in.** The operator adds `[[oauth.clients]]` `console` with
  `https://console.example.com/auth/callback` and restarts `parleyd`. A
  person who is already signed in with `parley login` opens the console.
  The console's server reads `GET /auth/providers`, sends the browser to the
  provider's `authorize_url` with its `redirect_uri` and `state`, receives
  the code at its callback and posts it to `POST /auth/callback` with that
  `redirect_uri` and `expires` 7. The hub exchanges the code, answers `200`
  with the user and a key whose `client` is `console` and which expires in
  7 days. The person's CLI key still answers `GET /user` with `200`, and
  `GET /user/keys` lists both keys, one `cli` and one `console`.
- **CLI sign-in after an app sign-in.** The same person runs
  `parley login`. Their older CLI key now answers `401 credential revoked`;
  the console's key still answers `200`.
- **Second device.** The person signs in to the console on a second
  browser. Both console keys answer `200`.
- **Sign-out.** The console calls `DELETE /user/keys/{key_id}` with its key
  for that browser; that key answers `401 credential revoked` afterwards,
  and every other key is untouched.
- **Unregistered redirect.** A sign-in with
  `redirect_uri=https://evil.example/cb` is `400 invalid_request`; the
  provider is not called and no key is revoked or issued.
- **App removed.** The operator removes the `console` table and restarts
  `parleyd`. Every live `console` key answers `401 credential revoked`; the
  CLI keys answer `200`; a sign-in with the console's `redirect_uri` is
  `400 invalid_request`.

## Design Decisions

1. **Apps are registered in `config.toml`** as `[[oauth.clients]]`, beside
   the providers: the operator who configures the providers registers the
   apps, and the configuration is read only at start. Runtime registration
   is not needed for the first app.
2. **The client of a sign-in follows from its `redirect_uri`**, not from a
   field of the body: the provider has bound the code to that URI, so a
   caller cannot claim an app's name without receiving codes at that app's
   callback.
3. **An app's sign-in revokes nothing.** A web app is used from several
   browsers and devices, and one sign-in must not end the others; a key
   ends by its expiry or by the app's sign-out through the existing
   `DELETE /user/keys/{key_id}`.
4. **A CLI sign-in keeps today's rule within `cli`**: it revokes the older
   CLI keys, so PLAT-FR-032's behaviour holds for `parley login`.
5. **Exact matching of a registered redirect URI**, path included, with no
   query and no fragment: another page of the app's host must not receive
   codes, and the app keeps its return path in its `state`.
6. **`https` only outside loopback**: the code and the key would otherwise
   cross the network in clear.
7. **Removing an app revokes its keys at the next start**, so removing it
   from the configuration is how an operator cuts an app off.
8. **Lifetimes of 1 and 7 days** are added for every client, so an app can
   ask for a key that lasts as long as a web session; the default stays 90.
9. **The app's server talks to the hub**, so the hub needs no CORS.
10. **Profile: full**, with the flows above as execution paths.

## Dependencies

- Package 04 authentication_and_login (active, every task done): this
  changes its redirect rule (PLAT-FR-031) and the revocation at every
  sign-in (PLAT-FR-032), and the lifetimes `expires` accepts. Its intent
  says a login "revokes the user's older API keys at every login"; this
  package supersedes that part.
- Package 06 api_keys_and_access_tokens (active, every task done): the Key
  object, refresh and revoke gain the key's `client`; refresh keeps it.
- Package 03 server_lifecycle_and_configuration (active, every task done):
  the loader gains `[[oauth.clients]]`, and the start gains the revocation
  of keys of apps no longer registered.
- GitHub and Google: the OAuth application at the provider must allow the
  app's callback as a redirect URI.

## Glossary

- **Client**: Whom a sign-in, and the key it issues, is for: `cli` for
  `parley login` and pages of the hub, or the `name` of a registered app.
- **Registered app**: An `[[oauth.clients]]` table: a name and the redirect
  URIs the hub accepts for it.
- **Live**: Of an API key: neither revoked nor expired (package 04's sense).
