# Backlog

Work that is agreed but not scheduled. Pick items from the top. Move an item to a spec under `docs/specs/` when you start it, and delete it here when done.

## Load tests (added 2026-11-25)

Today there is one load test: `src/backend/test/loadtest/p2p_load_test.go` (`TestP2PLoad`, build tag `loadtest`, not in CI). It covers only the P2P transfer path: request, confirm with PIN, workflow, ledger integrity. How to run it: `src/backend/scripts/loadtest/README.md`; skill gate: `hpay-feature` stage 7 step 6. Results: `docs/quality/performance/`.

Keep every load test in `src/backend/test/loadtest/` behind the `loadtest` tag, so `go test ./...` and CI never run them. Add one file per feature.

| # | Item | Why |
|---|------|-----|
| L1 | Find out why 12 transfers failed in the after-ADR-0018 run (`2026-11-24-load-test-baseline.md`) | Not investigated; may be a real bug under load |
| L2 | End-to-end p50 grew from 43.7 s to 67.2 s after intake got faster: the workflow is now the limit. Profile consumers, relay and step handlers | Intake is no longer the bottleneck |
| L3 | Load test for offer limits: many parallel requests from one user against the daily limit (per-user lock, `offerguard.CheckWindows`) | Checks the limit holds under contention |
| L4 | Load test for top-up and withdraw, and for bill/service payments through the engine | Only P2P is covered |
| L5 | Load test for login and PIN verify (argon2 cost, rate limits) | The pepper change moved the cost here |
| L6 | Load test for admin reads (workflow list, KYC queue, audit) with large tables | No data volume tests exist |
| L7 | Rewrite or delete `scripts/loadtest/k6-transfer.js` (stale: old endpoints, hits rate limits) | Dead file |
| L8 | Optional scheduled or manual GitHub workflow (`workflow_dispatch`) that runs the load test and uploads the numbers | Numbers are noisy on a laptop; a fixed runner is better |
| L9 | Repeat each before/after load run 3 times and report the median | One run per column is not reliable |

## Money-path architecture review (added 2026-12-18, not scheduled)

Source: a read of `ledger/ledger.go`, `workflow/handlers/handlers.go`, `transfer/service.go` and the outbox/workflow sections of `docs/audit/AUDIT-REPORT.md`, compared with a Go payments course (Wallet writes the ledger in one DB transaction, Saga only between services with separate DBs). The ledger core (ordered wallet locks, `(transaction, kind)` posting guard, overdraft check, idempotency) is sound and is not on this list. Items marked "recheck" come from the audit report and were not re-verified against current code. Anything that changes P2P settlement needs an ADR first (`hpay-feature`).

| # | Item | Why |
|---|------|-----|
| A1 | Outbox: add `attempts` and `last_error`, a dead-letter state or table, and an alert on it (recheck audit "Outbox", `outbox/relay.go`, migration 000003:69-78) | A poison event blocks the head of the queue; there is no dead-letter |
| A2 | Outbox relay: align the pending index with the query order (index on `available_at`, query `ORDER BY id`) (recheck) | Index does not match the query |
| A3 | `workflow/consumer.go`: replace `time.Sleep(1s)` with a `select` on `ctx.Done()` (recheck) | Shutdown and cancellation wait on a sleep |
| A4 | ADR: synchronous fast path for `P2P_TRANSFER` (and the DB-only strategies `user_to_user`, `user_to_vault`): `ledger.Post` and `status = completed` in one DB transaction at confirm; keep the engine for services with external calls, maker-checker or manual steps. Look first at the "sync topup" path hinted at in `transfer.TimelineFor` | Today settlement is 4-5 async hops (outbox, Redis, worker) for a write that is one Postgres transaction |
| A5 | Fold `CONFIRM` (`Confirmer`, `handlers.go`) into `MOVE_FUNDS`, or set `completed` inside the posting transaction | Funds can be moved while the transaction is not yet `completed`; the gap needs compensation logic that one transaction would not |
| A6 | Redis or broker outage: the transaction stays `processing` until the relay catches up and the client only polls `/timeline`. Add a metric and alert for oldest unpublished outbox row and for stuck instances, and a user-facing "still processing" state in mobile | Outbox keeps the data safe, but the user sees a stalled payment; related: `docs/guides/debug-a-stuck-transaction.md` |
| A7 | Reduce balance pre-checks: request (`transfer/service.go`), `VALIDATE` and `MOVE_FUNDS` all read the balance; keep the first for UX and the last for truth, drop or merge the middle one | Three reads for one decision; only the last is authoritative |
| A8 | Move PIN attempt counters (`pin_failed_attempts`, `pin_locked_until`) off the hot `users` row into a per-user table such as `user_pin`, like `user_totp` | Every wrong PIN updates the same row that login and profile read; relevant under load (see L5) |
| A9 | Optional: PIN history (no reuse of the last N PINs) | Only if product wants it; today there is a reset cooling period but no history |
| A10 | Optional: hold, capture, release for external payouts (`TOPUP_BANK`, `ORG_DISBURSEMENT`) instead of debit-then-refund | Reserved funds make compensation a release, not a mirrored posting |
| A11 | Tie the result of L2 (workflow p50 67 s) to A4 and A6: profile first, then decide how much of the engine stays on the money path | Evidence for or against A4 |

## Backend code-quality review (added 2026-12-18, not scheduled)

Source: a read of `ledger/ledger.go` and `transfer/service.go`. Verdict: ledger core is sound (ordered locks, posting guard, int64 amounts, append-only entries, idempotency with race handling). Tests were not run and other modules (workflow, outbox, auth) were not read in this pass. Small enhancements only; none changes settlement.

| # | Item | Why |
|---|------|-----|
| Q1 | Split `transfer/service.go` (28 KB: transfer, timeline, fee preview, per-service strategy dispatch) into files by concern (`transfer.go`, `timeline.go`, `dispatch.go`) | One file carries four jobs; hard to review |
| Q2 | `failureCode` (`transfer/service.go`) matches stored step errors with `strings.Contains` on message text. Store a typed error code on the step execution and map from it | Rewording an error silently turns `ERR_INSUFFICIENT_BALANCE` into `ERR_TRANSFER_FAILED` |
| Q3 | `NewService` reads `os.Getenv("ENGINE_DYNAMIC_DISPATCH")` directly. Move it into `Config` like `OfferGuardEnabled`, with the same refuse-off-outside-dev guard | Config read in two styles; env read hidden in a constructor |
| Q4 | `ledger.PostWithQueries` inserts one entry per leg in a loop. Batch insert (`CopyFrom` or `unnest`) if postings with many legs appear | Only matters for multi-leg postings; ignore for 2-3 legs |
| Q5 | Run the full backend test suite and the load test, and read `workflow/`, `outbox/`, `auth/` in the same depth, then extend this section | Verdict above covers two files only |

## Lessons from the `dev-marker/payments` course repo (added 2026-12-20, not scheduled)

Source: a read of `internal/wallet/{holds,reconcile,fx}.go` and `internal/fx/convert.go` in https://github.com/dev-marker/payments (teaching code, MIT; its own README says not to use it as-is for real money). HPay's `fee.Calc` is already stronger than the course (saturating 128-bit math, BUG-0028). Only things HPay lacks or does weaker are listed. Course findings come from a summary of the source, so open the file before copying a design.

| # | Item | Why |
|---|------|-----|
| G1 | ADR: fee rounding direction. `fee.satPercent` truncates toward zero, so a percent fee is rounded DOWN (0.10% of 19,999 cents = 19, not 20). Decide "fees charged round up, payouts round down" or keep truncation and document it in `docs/domain/transfer-and-fees.md` | The platform loses up to one cent per transaction; the course makes the direction explicit (`Up` for charges, `Down` for payouts) |
| G2 | `fee.Service.For` returns fee 0 when no `fee_policies` row matches `(txn_type, kyc_tier)`. Add a startup or test check that every txn type and KYC tier has a row (or log a warning) | A missing seed row silently makes a transaction type free |
| G3 | Internal ledger reconcile job, read-only, one `REPEATABLE READ` snapshot, returns only violating rows: (a) sum of signed entries per currency is 0, (b) every transaction balances, (c) no non-system wallet is negative, (d) each wallet `balance` equals the sum of its entries, (e) oldest unpublished outbox row older than a threshold. Export the count as a metric; a failed query must show as unknown (NaN), never 0. Check first what `internal/recon` already covers (it looks bank-facing) | Catches drift the posting guard cannot see; (e) is the alert A6 asks for. HIGH value |
| G4 | Fuzz and property tests for `ledger.ValidateLegs` and `ledger.Post`: random legs, assert sum of entries is 0 and no non-system balance goes negative | Cheap, pins the core invariants |
| G5 | Chaos test (behind a tag, like the load test): kill Redis or Postgres mid-run, then run the G3 checks | Ties to L1 (12 unexplained failed transfers) and A6 |
| G6 | When doing A10 (hold, capture, release): design partial capture and hold expiry from the start; the course supports neither (full capture only, no expiry). Also check idempotency BEFORE the frozen-wallet check, the course gets that order wrong | Avoids repeating the course's gaps |
| G7 | Only if HPay becomes multi-currency: integer rates with `big.Int`, a per-currency exponent table (JPY 0, USD 2, KWD 3), single-use quotes with a TTL on the DB clock, four-entry FX postings. Do not start before a product need | HPay is USD only today |

## Suspense account (added 2026-12-20, not scheduled)

Finding: P2P does NOT route money through a suspense wallet. `workflow/handlers/handlers.go:135` posts sender debit (amount + fee), receiver credit (amount), fee credit to `SYSTEM_FEE`, in ONE `ledger.Post`. A `SYSTEM_SUSPENSE` wallet is seeded (000002:100, 000006:99) and documented, but no Go code uses it (grep over `src/backend`). It is dead.

| # | Item | Why |
|---|------|-----|
| S1 | Decide: delete the unused `SYSTEM_SUSPENSE` seed (and its doc lines in `domain/ledger.md`, `wallet.md`, `data-model.md`, `glossary.md`) or give it a job. Do not leave a wallet that looks used | A dead system wallet misleads readers and auditors |
| S2 | Use a clearing/suspense wallet only for flows where money leaves HPay's control: `TOPUP_BANK`, withdraw, `ORG_DISBURSEMENT` (debit user to suspense, then suspense to bank-out on success or back to user on failure). Same idea as A10; do it together with A10 and A4 | Reserved funds make a failed external call a release, not a mirrored posting. P2P between two HPay wallets does not need it: one atomic posting is already safe |
| S3 | Optional, product-scale decision: a "GL posting" step that books amount, fee and discount each through hold/suspense accounts, all inside ONE DB transaction (the pattern large production e-wallets use). Benefits: every component of a payment (principal, fee, discount, tax) has its own account and its own trail, finance can reconcile each account on its own, and a later step (settle, refund, partial refund) moves money out of a named account. Cost: 2 to 3 times more entries per transaction, more accounts to reconcile. HPay today books amount and fee in one posting and has no discount or tax account. Adopt it when a discount, voucher, tax or partial-refund feature needs a separate account; combine with G3 (reconcile each account) and A10 | Not needed for plain P2P with a fee. It becomes the right shape once money has more than two parties or components |
| S4 | Demo feature to exercise S3: bill/service payment with a discount or voucher, booked as a GL posting (principal, fee, discount each to its own hold/suspense account, one DB transaction), plus a partial refund that moves money back out of those accounts. Write it through `hpay-feature` (spec and ADR first; it changes settlement) | Shows the multi-account ledger pattern end to end, and G3 can reconcile each account |

## Found by the review of the US-dollar change (2026-11-26, not fixed)

Fixed the same day: the split-bill screen crash on a total below one cent per person (HIGH), the per-transaction limit test at 40,001 cents, the wrong "$400.00/day" copy in the mobile KYC and onboarding screens (now $5,000.00, the seeded L1 daily limit), and the raw cents in the fraud AMOUNT_SPIKE text. These remain:

| # | Item | Why |
|---|------|-----|
| R1 | Existing databases: migrations 000002, 000004, 000006 and 000023 were edited in place, so a database that already ran them keeps `VND` wallets and every lookup for `USD` finds nothing (`EnsureMainWallet` would add a second, empty wallet). ADR-0019 says no such database exists | Add a guard or a conversion migration before any real database is created |
| R2 | Mobile `parseAmountToBigInt` has no maximum on the money-request and transfer-amount screens (`requests/create.tsx`, `requests/split.tsx`, `transfer/amount.tsx`); a huge number is sent and the server refuses it with a generic error | AC-4 says over-maximum is rejected in the app |
| R3 | `formatAmountWhileTyping` turns a pasted `1.234.567` into `1.23` silently; AC-3 says it is rejected with a message | A user pasting a Vietnamese-formatted number gets $1.23 |
| R4 | Raw cents without a unit in the recon Excel detail JSON (`recon/xlsx.go`) and in the text sent to the LLM summary (`recon/recon.go:217`) | Reads as dollars |
| R5 | `fee.Calc` has no overflow check on `amount * percent_bp`, and `FeePreview` has no upper bound on `amount` (latent: the seeded p2p policy has 0 bp) | A huge amount wraps negative | **Partly fixed by BUG-0028 (2026-12-20):** `fee.Calc` saturates and `fee.Service.For` refuses an amount whose total does not fit; the upper bound in the HTTP layer (see B1) and the `FeePreview` bound remain
| R6 | The load test now sends 40 to 399 cent amounts against a 10,000 cent daily cap, so most requests are refused by the daily limit and the integrity check runs under lighter load than before | Use larger amounts or an L1 sender so the test keeps its pressure |
| R7 | Stale comments and messages: `offer_limits_test.go` ("2.5M", "3M"), `limit_window_race_test.go` ("2.5M", "1,249,500"), `wallet/currency_test.go` ignores a `WalkDir` error and only finds double-quoted literals | Misleading on failure |
| R8 | Stale non-code references: `.claude/skills/hpay-backend-recipes/references/seed-demo-data.md` (12,450,000), `hpay-qa-testcases/scripts/generate_test_cases.py` (all dong), onboarding mock balances vs the seed, `openapi.yaml` stays at version 0.10.0 and several amount fields have no "cents" note | Drift |
| R9 | No component test of mobile `AmountDisplay`; admin e2e has no money assertion | Display is covered only by unit tests |

## Found by the BUG-0028 review (2026-12-20)

| # | Item | Why |
|---|------|-----|
| B1 | Upper bound on money amounts in the HTTP layer (`binding:"...,lte=..."` on `engineRequestReq.Amount`, the money-request and org bodies, `GET /fees/preview?amount=`); then every place that builds `amount + fee` can rely on it. Constitution C-01 asks for it | `fee.Service.For` now refuses a total that overflows, but an amount of 9e18 should be a 400 at the door, not reach the service |
| B2 | `workflow/handlers/handlers.go:124`: add `ledger.ErrInvalidLeg`, `ErrUnbalanced` and `ErrSelfTransfer` to the TERMINAL errors of `MOVE_FUNDS`; today they become `RetryableError` although they can never succeed on retry | A deterministic error is retried until the step gives up |
| B3 | Mobile and admin: show `ERR_AMOUNT_TOO_LARGE` next to the amount field instead of a generic error, once B1 exists | Better message |
