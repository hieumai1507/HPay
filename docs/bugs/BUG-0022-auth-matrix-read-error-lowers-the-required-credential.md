---
id: BUG-0022
title: A failed read of the auth matrix lowers the required credential to the PIN
status: fixed
severity: high
area: backend/offerguard
tags: [authz, state-machine]
audit: []
found: 2026-11-26
fixed: 2026-12-06
commit: see git log (fix(offerguard) [BUG-0022])
regression_test: src/backend/internal/offerguard/authmatrix_failclosed_test.go:TestCheck_AFailedAuthMatrixReadStopsTheRequest
related: [BUG-0012, BUG-0017]
---

# BUG-0022: A failed read of the auth matrix lowers the required credential to the PIN

## Symptom
The credential a transfer needs comes from `offer_auth_matrix` (pin below one tier, otp above it, 2fa above the next).
When the matrix query failed for any reason (a dropped connection, a statement timeout, a pool under pressure) the
request was NOT refused: `authFor` answered `"pin"`, so a 36,000-cent transfer that needs the second factor asked for
the PIN alone. Found by reading the code during the refactor audit (plan section 8, item 1); reproduced with a test
database wrapper that fails only that query: `Check` returned `AuthMethod "pin"` and no error.

## Root cause
`internal/offerguard/offerguard.go`, `authFor`: `if err != nil || len(rows) == 0 { return "pin" }`. The condition joined two
different situations. "No matrix row is configured" is a deliberate floor (every money movement needs at least the PIN).
"The matrix could not be read" says nothing about the configuration, yet got the same answer, which is the weakest
one. The wrong assumption: that falling back to the floor is always safe; for a security control the floor is only
safe when it is the configured answer, not when the answer is unknown.

## Other places with the same flaw
- `moneyrequest.replay` (`err != nil || len(rows) == 0`) returns `nil, err`, so the error is propagated: not affected.
- `workflow/recovery.go:66` is a polling loop, an error there only delays recovery: not a decision.
- `auth.totp.go:99` ignores the error of `GetUserPhone` to build a label for the authenticator app: cosmetic only.
- Other error-to-default conversions on a credential decision: none found (`needsAuth`, `confirmCredential` and
  `requiredAuth` in `transfer` all propagate errors).

## Fix
`authFor` now returns `(string, error)`. A query error is returned, `Check` returns it with an empty `Decision`, and the
transfer service refuses the request (it was already treating a `Check` error as a refusal). An empty matrix still
means `pin`, unchanged. No query was added, no lock or ordering changed.

## Regression test
`TestCheck_AFailedAuthMatrixReadStopsTheRequest` runs `Check` over a pool whose `Query` fails only for
`offer_auth_matrix`, for an amount in the 2fa tier: it must return the read error and an empty decision (red before
the fix: "Check succeeded with auth method pin"). `TestCheck_AnEmptyAuthMatrixStillMeansPin` pins the deliberate fallback
that stays. Test cases: `docs/bugs/BUG-0022-testcases.json` (TC-B22-001, TC-B22-002).
Performance: not affected (no new query, same call order).

## How to recognize this again
- A condition of the form `if err != nil || len(x) == 0 { return <default> }` on a security decision.
- A transfer in a high tier that asked for a lower credential right after database errors in the logs.
- Any "fall back to the weakest option" branch that is reached by an error instead of by configuration.

## Docs updated
`docs/domain/transfer-and-fees.md` (BR-TRF-28: a query error is now an error, only an empty matrix yields `pin`).
