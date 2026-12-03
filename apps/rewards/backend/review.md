# Pre-PR checklist — rewards/backend

Walk this against the diff before every commit and PR. Call out anything that matches.

## Cross-cutting

- [ ] No secret, token, `.env` or real email/name in the diff, tests or docs. Use placeholders.
- [ ] No PII (email, name, note, link, file name, balance) in a log line.
- [ ] An upstream or database error is logged only through `apierror.LogSafe(err)`, never as the raw `err` (an upstream
      body or a MySQL duplicate-entry message can echo an email).
- [ ] No upstream or driver error body returned to a caller.
- [ ] Every SQL value is a parameter.
- [ ] A new route has a `Perm*`, a row in `expectedPerms`, an `openapi.yaml` operation with `403`, and no Gin
      param-name conflict with its neighbours.
- [ ] New behaviour has a test that failed first.
- [ ] Config stays flat, single-line env vars.
- [ ] `go vet`, `gosec -fmt=text ./...` and `govulncheck ./...` are clean. Bump the `go` patch for a stdlib CVE.
- [ ] `make test-integration` passed on MySQL 8.4 if `repository` or `migrations` changed.
- [ ] `CLAUDE.md` updated for a new convention or gotcha.

## Rewards

- [ ] No response carries an approver's email.
- [ ] Another user's claim or upload answers 404, not 403.
- [ ] Notes and event names are counted in characters, not bytes.
- [ ] A malformed path id answers 400 before any database call.
