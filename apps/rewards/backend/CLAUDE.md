# Rewards backend — conventions

Go 1.27.4, Gin, slog, golang-jwt v5 + keyfunc v3, MySQL 8.4 with sqlc. The infrastructure packages
(`middleware`, `reqctx`, `apierror`, `httpsec`, `migrate`, `testdb`, `dbconn`) are copies of the Swag Store
backend's (`apps/swag-store/backend`); they live in another module's `internal/`, so they are copied,
not imported. Fix a bug in both places. The `coins` and `hr` clients are trimmed copies too (Rewards uses
`Wallets` and the employee query only); a fix to their shared code (token, GraphQL, cache) goes in both.
Rewards-only so far, to carry over when the copies are next synced: `apierror.LogSafe`, `httpsec.RefuseRedirects`
(both upstream clients refuse redirects, on the token client too), the `hr.Cache` shared fetch that outlives its
first caller, and the health probe deadline that holds when a probe ignores its context.

## Layout and layering

`cmd/server` → `handler` → domain packages and `repository` → `apierror`. Handlers depend on small
interfaces declared next to them, never on concrete clients. `reqctx` holds the user, correlation id and
user assertion in the request context so slog and the clients never import Gin.

## Rules that are easy to break

- **Auth.** Accounts come only from the company directory, so the token's `email` is authoritative. A token whose
  `email_verified` is false is refused (401, logged as `email not verified`); a token without the claim is
  accepted, because the gateway may leave it out. The claim's type never fails the parse (`emailVerified`).
  Rewards-only: the Swag Store's copy of the middleware has no such check.
- **One permission.** `handler.PermAuthenticated` (any valid token from an allowed email domain) is the only
  permission in milestone 1. Every route names one; an unknown permission is refused.
- **Another user's row** answers 404, never 403.
- **Errors.** Clients branch on `errorCode`. Messages are fixed `ErrMsg*` constants. Upstream bodies are
  never logged, never returned (`apierror.LogSafe`).
- **Logs.** Never log emails, names, notes, links, file names, tokens or balances. `userID` and
  `correlationID` are added by the slog handler. An upstream failure is logged as `apierror.LogSafe(err)`
  (the status, never the body, which can echo an address), not as `err`: `Error()` includes the body.
  `LogSafe` exists only in this copy of `apierror`; the Swag Store logs bodies.
- **No approver email** in any response.
- **SQL.** Every value is a parameter. Tables are prefixed `rw_`.
- **Requests.** Decode with `readJSON` (1 MiB cap, unknown fields refused). Validate UUID params with
  `uuidParam`.
- **Config.** One flat, single-line env var per setting, read in `cmd/server/config.go`, which names every
  bad variable at once. Nothing at startup calls an upstream.

## How to add an endpoint

1. Add the handler method (and its interface methods) in `internal/handler/<resource>.go`.
2. Add a row to `routeTable` in `cmd/server/routes.go` with its `Perm*` and a rate limit if the spec gives one.
   Use the same Gin param name as neighbouring paths (Gin panics on `:id` vs `:slug` in one segment).
3. Add the row to `expectedPerms` in `cmd/server/routes_test.go`.
4. Document the operation in `openapi.yaml` with a `403` response.

## Gotchas

- Integration tests skip unless `REWARDS_TEST_DATABASE_URL` is set. Run them before every PR that touches
  `migrations` or `repository`.
- A migration file must be safe to replay: MySQL commits each DDL statement on its own, so a run stopped
  halfway is replayed in full (`CREATE TABLE IF NOT EXISTS`).
- After changing `migrations/` or `queries/`, run `make generate` and commit `internal/store`.
- `0001` is still edited in place until the first deploy. After that an applied migration is never edited:
  `rw_applied_migrations` records file names only, so an edited file would not run again and nobody would notice.
  Every later change is a new numbered file.
- `rw_claims.decided_at` is set exactly when the status is APPROVED or REJECTED (`ck_claims_decided`). A decision
  sets the status and `decided_at` in one statement; a withdrawal leaves it NULL. A test that fakes a decision
  sets `decided_at = UTC_TIMESTAMP(6)` too.
- Every `*_email` column stores lower case only (a `ck_<table>_<column>_lower` CHECK). A new email column needs
  one too; `TestStoredEmailsAreLowerCase` fails without it.
