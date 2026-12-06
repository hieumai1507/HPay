---
id: BUG-0024
title: An unmapped error becomes a bare 500 and its cause is written nowhere
status: fixed
severity: medium
area: backend/api
tags: [observability]
audit: []
found: 2026-12-06
fixed: 2026-12-06
commit: see git log (fix(api) [BUG-0024])
regression_test: src/backend/internal/api/error_log_test.go:TestAccessLog_AnUnmappedErrorIsLoggedWithTheRequestIDAndNotSentToTheClient
related: [BUG-0022]
---

# BUG-0024: An unmapped error becomes a bare 500 and its cause is written nowhere

## Symptom
`respondErr` answers any error that is not in `errTable` with `500 {"code":"ERR_INTERNAL","message":"internal error"}`, which
is right for the client (driver errors carry hosts, ports and sometimes credentials). But nothing recorded the cause on the
server either: `accessLog` wrote method, path, status and duration only. A 5xx could not be traced to what failed. Found by
the independent review of BUG-0022, whose fix turns a matrix read failure into exactly this kind of 500.

## Root cause
`internal/api/errmap.go`, `respondErr`: the unknown-error branch discarded `err` after choosing the status; `accessLog`
(`middleware.go`) had no way to learn it.

## Other places with the same flaw
- Handlers that answer 500 without `respondErr` (`c.JSON(http.StatusInternalServerError, ...)` directly) were not changed; there
  are none outside `respondErr` that carry an error value (checked with grep over `internal/api`).
- `respondValidation` answers 400 with a message written by the handler, not an error to trace.

## Fix
`respondErr` attaches the error to the gin context (`c.Error(err)`, skipped for a nil error, which has always answered 500) and
`accessLog` adds an `error` field to the request's log line when the context carries one. The response is unchanged byte for
byte. Mapped errors (4xx) attach nothing, so expected refusals add no log noise.
`respondErr` has 82 callers (GitNexus: CRITICAL by count); the change is additive and the contract golden and `errmap_test`
pass unchanged.

## Regression test
`error_log_test.go`: an unmapped error with a connection string in its text yields a log line with the request id and the
cause, and a client body without it; a mapped error and a successful request add no `error` field. Test case: not added to a
workbook (observability, no user-visible behavior). Performance: not affected.

## How to recognize this again
- A 5xx in the access log with no matching cause anywhere.
- An error-to-response function that drops the error value.

## Docs updated
None needed (no documented behavior changed).
