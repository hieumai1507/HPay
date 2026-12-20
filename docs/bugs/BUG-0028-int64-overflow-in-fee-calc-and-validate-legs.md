---
id: BUG-0028
title: fee.Calc and ledger.ValidateLegs do int64 arithmetic with no overflow check (a huge amount paid no fee; wrapped leg sums passed as balanced)
status: fixed
severity: medium
area: backend/fee, backend/ledger
tags: [money-math]
audit: []
found: 2026-11-26
fixed: 2026-12-20
commit: see git log (fix(fee,ledger) [BUG-0028])
regression_test: src/backend/internal/fee/fee_overflow_test.go:TestCalc_AHugeAmountSaturatesInsteadOfWrappingToZero ; src/backend/internal/ledger/validate_legs_overflow_test.go:TestValidateLegs_ASumThatOverflowsInt64IsRefused
related: [BUG-0021]
---

# BUG-0028: int64 overflow in fee.Calc and ValidateLegs

## Symptom
Constitution C-01 says money is an int64 and "multiplication checks overflow". Two places did not:
- `fee.Calc` computed `amount*PercentBP/10_000` in plain int64. For an amount near `MaxInt64` with any positive percentage the product wrapped
  negative, fell to the `if f < 0 { f = 0 }` clamp and the fee became ZERO: a huge transfer paid no fee. (Latent today: the seeded policies have
  0 basis points and every request is also capped by the offer limit, but nothing in `fee` enforced it.) Reproduced: `Calc(Policy{PercentBP: 10}, MaxInt64)` returned 25.
- `ledger.ValidateLegs` added leg amounts in plain int64. Two debit legs and two credit legs of `MaxInt64` wrapped to the same negative number and the
  posting passed as "balanced"; only the database check on `ledger_postings.total_amount` stopped it, with a raw constraint error instead of a ledger error.

## Root cause
`fee/fee.go` and `ledger/ledger.go`: arithmetic written for realistic amounts, with the upper bound left to other layers (offer limits, the DB
check). The wrong assumption was that a caller upstream always bounds the amount; both functions are exported and tested in isolation.

## Other places with the same flaw
- `PostWithQueries` sums debit legs again to get the posting total (`total += l.Amount`), but it runs only after `ValidateLegs`, which now refuses an
  overflowing side, so the sum cannot wrap there.
- **Found by the independent review; the first version of this record claimed the opposite and was wrong.** Every caller adds `amount + fee` in plain
  int64 (`transfer` three times, `org`, `moneyrequest`, the `VALIDATE` step and the `MOVE_FUNDS` legs). With the old wrapping fee a huge amount got
  fee 0 and was refused as insufficient balance by accident. With a saturated fee the sum itself wraps negative and slips under
  `balance < amount+fee` (an offer with no per-transaction cap and a percentage policy is enough). No money would have moved (`ValidateLegs` refuses the
  negative leg), but the failure would surface deep in the workflow as a retried step. So the guard belongs where all callers get the fee:
  `fee.Service.For` now returns `ErrAmountTooLarge` (HTTP 400 `ERR_AMOUNT_TOO_LARGE`) when `amount + fee` does not fit in int64, and no caller can wrap.
- Org and moneyrequest keep their own limits (`orgTxnLimit`, offer limits) before any arithmetic.

## Fix
- `fee`: `satPercent` computes the exact 128-bit product with `math/bits`, divides by 10,000 truncating toward zero as before, and saturates at the
  int64 limits instead of wrapping (negative inputs included, so `MinInt64` is exact); `satAdd` saturates the sum with the fixed fee. For every input
  whose PRODUCT fits in int64 the result is exactly what it was (a test compares against `math/big` over the boundary values, including MinInt64);
  when the product did not fit the old code wrapped and the new one returns the correct value (e.g. 1e17 at 100 bp: the old fee was 0, the new one 1e15).
- `ledger`: `ValidateLegs` records when a side's running sum goes negative (amounts are positive, so a negative sum is a wrap) and returns
  `ErrInvalidLeg` ("a side's total overflows int64") after the per-leg checks, so the order of the existing checks is unchanged.
- The two earlier "FINDING, recorded as-is" tests were rewritten to assert the new behaviour on purpose.

## Not fixed here, listed for later
- `workflow/handlers/handlers.go` treats `ledger.ErrInvalidLeg` (like `ErrUnbalanced` before it) as a RETRYABLE step error although it is deterministic; the terminal list should include
  `ErrInvalidLeg`, `ErrUnbalanced` and `ErrSelfTransfer`.
- The HTTP layer still has no upper bound on an amount (C-01).

## Regression test
`fee_overflow_test.go`: a huge amount saturates instead of becoming 0; a sum that does not fit saturates; the cap still applies; ordinary results
(truncation, minimum, cap, zero clamp, fixed only) unchanged; `satPercent` agrees with `math/big` on 20 amounts by 13 basis-point values; `satAdd`
edge cases. `validate_legs_overflow_test.go`: both sides wrapping, only the debit side, only the credit side (each detected by its own check), the largest
posting that fits is accepted, unbalanced is still `ErrUnbalanced`, and a per-leg error (zero amount, nil wallet, unknown direction) still wins over the overflow error.
`fee_service_overflow_test.go` and `engine_request_overflow_test.go` (end to end, nothing written) pin the `For` guard. `post_contract_test.go`: the wrapped posting is now refused with `ErrInvalidLeg`
before any guard row or entry is written. Mutation-checked: 12 of 12 mutants killed, including the one that removes the `For` guard. Performance: not affected (a few integer operations per call).

## How to recognize this again
- A money value that is `0` after being computed from a very large input, or a "balanced" posting whose totals are negative.
- `a*b` or `a+b` on int64 money without a bound or a check, in an exported function.

## Docs updated
`docs/constitution.md` (C-01 status), `docs/domain/ledger.md` (BR-LED-03).
