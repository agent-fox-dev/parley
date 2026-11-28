# 14. Keep an agent's row inside the uniqueness rules of the users table

## Status

Accepted.

## Context

An agent is a user of kind `agent` (package 62). It has no e-mail and no
provider identity, and a user manages up to five of them. The `users` table
was created with `email TEXT NOT NULL UNIQUE`, `provider_id TEXT NOT NULL`
and `UNIQUE (provider, provider_id)` (`identity.SchemaStep`), and these rules are
what keeps two persons from sharing an e-mail or a provider identity. Two
agents with an empty e-mail and an empty provider identity break both.

SQLite cannot drop or change a table constraint. The documented way round
is to rebuild the table: create a new one, copy the rows, drop the old one
and rename. A schema step runs in one transaction with foreign keys on,
and they cannot be switched off inside a transaction. `DROP TABLE users`
there deletes the table's rows first and runs the foreign keys' actions:
every API key, token and membership is deleted (`ON DELETE CASCADE`) and
every org loses its owner (`ON DELETE SET NULL`). Tried on a copy of a
store, that is what happened.

The options were a rebuild outside the step mechanism, with foreign keys
off, which every existing store would have to go through at its next start
and which the store's migration (`internal/store/migrate.go`) has no place
for; a table of their own for agents, which would make every reader of a
user (authentication, the admin routes, the removers of ADR 03, tokens)
read two tables; or values in the agent's row that satisfy the old rules.

## Decision

The step `identity.AgentUsersStep` only adds columns: `kind`, `person` for
every stored user, and `managed_by`, and a check that a user is an agent
exactly when it has a manager. The uniqueness rules stay as they are.

An agent's row stores placeholders that are unique by construction: its
own id as `email` and as `provider_id`, and the empty string as
`provider`. `identity.CreateAgent` is the only code that writes such a
row.

The placeholders never leave the store. Every read of a user goes through
one column list, `userColumns` in `internal/identity/store.go`, which
answers `email` and `provider_id` as empty strings for an agent, so
`identity.User` and the User object of the API have `""` for the three
members. A query that reads `users.email` or `users.provider_id` without
that list must do the same, or leave agents out.

`managed_by` references `users (id)` without a delete action. Deleting a
manager first deletes the manager's agents, each after the user removers
were called with its id (ADR 03); a delete that forgot them fails on the
foreign key instead of removing agents whose removers never ran.

## Consequences

- A store created before the step opens with every user a person, and no
  row is rewritten.
- No sign-in resolves to an agent: a provider's name is never empty, and a
  lookup by e-mail never matches an id.
- A selector with an `@` is compared with `email` and a UUID has none, so
  no selector finds an agent by its placeholder.
- `POST /api/v1/users` with an `email` that is, letter for letter, the id
  of an agent is answered `409 conflict` as for an e-mail that is taken.
- The rules of the table cannot tell an agent's placeholder from a real
  value. The kind decides, and nothing changes a user's kind.
