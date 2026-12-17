---
id: BUG-0026
title: PUT /v1/me/pin ("set the first PIN") replaces an existing PIN when given only the account password
status: fixed
severity: high
area: backend/auth
tags: [authz, race]
audit: []
found: 2026-11-26
fixed: 2026-12-18
commit: see git log (fix(auth) [BUG-0026])
regression_test: src/backend/internal/auth/pin_setonce_test.go:TestSetPIN_RefusesWhenAPINAlreadyExistsAndKeepsTheOldOne
related: [BUG-0012, BUG-0016]
---

# BUG-0026: SetPIN replaces an existing PIN with only the password

## Symptom
The PIN is the credential that authorizes a payment (ADR-0014). Changing it is guarded: `PATCH /v1/me/pin` needs the CURRENT PIN
and goes through the same attempt counter and lockout as a payment. But `PUT /v1/me/pin` is documented as "set the first PIN" and
only checked the account password, and it never looked at whether a PIN already existed. Anyone holding the password (a phished
password, an unlocked shared device with an open session) could replace the PIN without knowing it, skip the lockout, and then
confirm payments with the PIN they chose. Reproduced: set a PIN, call `SetPIN` again with the right password and another PIN:
`err = nil`, hash replaced (the old PIN stopped working).

## Root cause
`internal/auth/pin.go`, `SetPIN`: it verified the password, validated the new PIN and called `storePIN`, whose `SetUserPIN`
query is an unconditional `UPDATE users SET pin_hash = ...`. The "first PIN only" rule existed only in a comment and in
`ChangePIN`'s doc. The wrong assumption: that clients only call `PUT` when no PIN exists (the mobile app does, an attacker does not).

## Other places with the same flaw
- `storePIN` is also used by `ChangePIN` (guarded by the current PIN) and by the one-time-code reset (`pin_reset.go`, guarded by
  the code): both are intended ways to replace a PIN and are unchanged.
- Admin `ClearUserPIN` (`auth/admin.go`) deliberately clears a PIN (operator fallback, ADR-0016); unchanged.
- No other query writes `pin_hash` unconditionally except `RehashUserPIN`, which is guarded by the old hash.

## Fix
`SetPIN` refuses with the new `ErrPINAlreadySet` (HTTP 409 `ERR_PIN_ALREADY_SET`) when a PIN exists, and the guard is also in the
write itself: the new `SetFirstUserPIN` query only updates a row whose `pin_hash` is NULL or empty, so two concurrent first-sets
cannot both win. The check comes AFTER the password check, so a wrong password still gets the generic credentials error and learns
nothing about whether a PIN exists. The refusal is audited (`pin.set_refused`, reason without any PIN). An empty stored hash still
counts as no PIN, the same rule `VerifyPIN` uses.

## Regression test
`pin_setonce_test.go`: setting over an existing PIN is refused and the hash is unchanged (red before: `err = nil`); wrong password
first, then already-set, with the audit row and no PIN in it; an empty hash still allows the first set; four concurrent first-sets
have exactly one winner (red before: 4 succeeded). Test cases: `docs/bugs/BUG-0026-testcases.json`. The error table golden gained one
row and the OpenAPI file documents the 409. Performance: not affected (one UPDATE, as before).
Mobile: `ERR_PIN_ALREADY_SET` has user-facing copy (the error-copy contract test requires it). The independent review found that the account screen
always shows "Set PIN" and the app has no screen that calls `PATCH /v1/me/pin`, so before this fix a user WITH a PIN changed it through "Set PIN"
(which was the bug). After it they would hit a dead end. The set-PIN screen therefore shows the message and a "Change or reset PIN" button
(`set-pin.test.tsx`, 2 tests). A real change-PIN screen (current PIN + new PIN, `PATCH`) does not exist yet: see Open below.

## Open (found by the review, not fixed here)
- The app has no change-PIN screen; a user who remembers the PIN can only use the SMS reset (3 per hour, then a 24 h $100 cap, and 503 where no delivery provider is configured). A `has_pin` field on `/v1/users/me` plus a `PATCH` screen would fix it.
- `ChangePIN` verifies the current PIN and then updates by id only, so an operator `ClearUserPIN` that lands in between can be undone (low, needs the current PIN).
- `SetFirstUserPIN` does not start the post-reset cooling period; the step-up password has no lockout of its own (10/min per user, shared by PUT and PATCH).
- The `pin.set` audit row is written outside the UPDATE transaction and its error is ignored.

## How to recognize this again
- A "create" endpoint backed by an unconditional UPDATE, guarded only by a comment.
- `pin.set` audit rows for a user who already had a `pin.set` or `pin.changed` row and no reset between them.

## Docs updated
`docs/domain/identity-and-auth.md` (BR-AUTH-27), `docs/reference/error-codes.md`, `api/openapi.yaml`.
