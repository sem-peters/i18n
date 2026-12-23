# Phase 0 SQLite connection verification

Date: 2026-12-22

## Scope

This report covers only the SQLite adapter connection-helper remediation in:

- `internal/storage/sqlite/connection.go`
- `internal/storage/sqlite/connection_test.go`

The helpers now use non-nil contexts, optional `driver.StmtExecContext` and
`driver.StmtQueryContext` interfaces, and `errors.Join` for statement and rows
close failures. A narrowly annotated legacy fallback retains compatibility with
custom drivers that implement only the original `driver.Stmt` methods.
Regression tests cover context forwarding, avoidance of deprecated methods on
context-aware drivers, nil-context defense, and joined execution/close errors.

## Commands and results

The PostgreSQL commands used the exact Phase 0 DSN supplied in the task and
`I18N_REQUIRE_POSTGRES=1`. The credential is redacted in this report.

### Focused race test

```text
go test -race -count=1 ./internal/storage/sqlite
ok  	github.com/sempeters/i18n/internal/storage/sqlite	1.018s
```

### Focused vet

```text
go vet ./internal/storage/sqlite
```

Exit code 0; no output.

### Focused lint

```text
.tmp/tools/golangci-lint run --config .github/golangci.yml ./internal/storage/sqlite/...
0 issues.
```

The first lint run reported SA1012 for two intentional nil-context literals in
the defensive regression test. Those two test calls now have explicit,
scenario-specific `nolint:staticcheck` comments; the final run above is clean.

### Both-backend storage race tests

```text
I18N_POSTGRES_DSN='[supplied Phase 0 DSN; redacted]' I18N_REQUIRE_POSTGRES=1 \
  go test -race -count=1 ./internal/storage/... ./conformance ./cmd/conformance
```

Final result:

```text
?   	github.com/sempeters/i18n/internal/storage\t[no test files]
?   	github.com/sempeters/i18n/internal/storage/contract\t[no test files]
?   	github.com/sempeters/i18n/internal/storage/postgres\t[no test files]
ok  	github.com/sempeters/i18n/internal/storage/sqlite\t1.005s
ok  	github.com/sempeters/i18n/conformance\t1.208s
ok  	github.com/sempeters/i18n/cmd/conformance\t1.007s
```

Both SQLite and PostgreSQL conformance legs ran with PostgreSQL required; no
skip was accepted as evidence. This was a focused storage/conformance run, not
a claim that the full repository or all requested Phase 0 refactor items are
complete.
