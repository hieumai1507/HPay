package money

// Characterization of ExecuteEngineRequest's order of checks and of its replay behaviour
// (refactor plan, phase 1; report 02 section 3.3). The function is long and mixes eight
// responsibilities, so it is the first thing a refactor will want to split. These tests pin what
// it does TODAY, including the parts that look wrong:
//
//   - a retry with the same key and the same payload is NOT answered from the stored row: it runs
//     the service lookup and the OfferGuard again and only then reaches the insert conflict, so a
//     limit that changed in between (or the interval throttle) refuses the retry;
//   - an unknown service code silently becomes P2P_TRANSFER;
//   - with no auth matrix configured the required method is "pin" (authFor fails open).
//
// The error precedence (amount, then key, then payload hash, then service, then guard) is also
// part of the contract: a client sees a different error depending on which check comes first.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/offerguard"
	"github.com/hieumai1507/hpay-backend/internal/transfer"
	"github.com/hieumai1507/hpay-backend/internal/wallet"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

// engineOffer gives the user a private offer for P2P_TRANSFER so the test controls every limit.
// withMatrix adds the standard pin/otp/2fa tiers; without it the guard falls back to "pin".
func engineOffer(t *testing.T, e *testkit.Env, userID uuid.UUID, perTxn int64, intervalSeconds int, withMatrix bool) (offerServiceID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	code := "OFFER_TEST_" + uuid.NewString()[:8]
	if err := e.Pool.QueryRow(ctx, `
		WITH o AS (INSERT INTO offers (code, name, role, level, is_active) VALUES ($1, 'engine contract', 'customer', 1, true) RETURNING id)
		INSERT INTO offer_services (offer_id, service_id, is_enabled, min_amount, max_amount_per_txn, daily_limit, monthly_limit, interval_seconds)
		SELECT o.id, s.id, true, 0, $2, 0, 0, $3 FROM o, services s WHERE s.code = 'P2P_TRANSFER'
		RETURNING id`, code, perTxn, intervalSeconds).Scan(&offerServiceID); err != nil {
		t.Fatalf("insert offer: %v", err)
	}
	if withMatrix {
		for _, tier := range []struct {
			min    int64
			max    any
			method string
		}{{0, int64(8_000), "pin"}, {8_000, int64(200_000), "otp"}, {200_000, nil, "2fa"}} {
			if _, err := e.Pool.Exec(ctx, `INSERT INTO offer_auth_matrix (offer_service_id, min_amount, max_amount, auth_method) VALUES ($1,$2,$3,$4)`,
				offerServiceID, tier.min, tier.max, tier.method); err != nil {
				t.Fatalf("insert matrix: %v", err)
			}
		}
	}
	e.SetOffer(t, userID, code)
	return offerServiceID
}

type engineWorld struct {
	e             *testkit.Env
	sender        uuid.UUID
	receiverPhone string
	offerService  uuid.UUID
	// baseTxns is how many transactions the sender already has once the fixture is built:
	// Fund posts one of its own, which must not count as a request made by the code under test.
	baseTxns int
}

func newEngineWorld(t *testing.T, perTxn int64, intervalSeconds int, withMatrix bool) *engineWorld {
	t.Helper()
	e := testkit.NewEnv(t, "")
	// Fund posts straight to the ledger; a Topup of 20,000 would hit the default offer's
	// per-transaction cap before this test has set up its own offer.
	sender, senderWallet, _ := e.UserWithMoney(t, 0)
	testkit.Fund(t, e.Pool, sender, senderWallet, 20_000)
	_, _, receiverPhone := e.UserWithMoney(t, 0)
	w := &engineWorld{e: e, sender: sender, receiverPhone: receiverPhone,
		offerService: engineOffer(t, e, sender, perTxn, intervalSeconds, withMatrix)}
	// Fund inserted a P2P transaction "just now", which the interval throttle would count as the
	// sender's previous attempt. Move it into the past so only the calls under test count.
	testkit.AgeUserTransactions(t, e, sender, "1 day")
	w.baseTxns = w.rawTxnCount(t)
	return w
}

func (w *engineWorld) rawTxnCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := w.e.Pool.QueryRow(context.Background(), `SELECT count(*) FROM transactions WHERE initiated_by = $1`, w.sender).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (w *engineWorld) in(key string, amount int64) transfer.EngineRequestInput {
	return transfer.EngineRequestInput{ServiceCode: "P2P_TRANSFER", SenderUserID: w.sender,
		ReceiverPhone: w.receiverPhone, Amount: amount, Idempotency: key}
}

// txnCount is the number of transactions created since the fixture was built.
func (w *engineWorld) txnCount(t *testing.T) int {
	t.Helper()
	return w.rawTxnCount(t) - w.baseTxns
}

func TestEngineRequest_FirstRequestIsHeldForAuthWithTheQuotedFee(t *testing.T) {
	w := newEngineWorld(t, 10_000, 0, true)
	res, err := w.e.Svc.ExecuteEngineRequest(context.Background(), w.in(uuid.NewString(), 2_000))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if res.Status != "awaiting_auth" || res.AuthRequired != "pin" || res.ServiceCode != "P2P_TRANSFER" {
		t.Fatalf("result = %+v, want awaiting_auth, pin, P2P_TRANSFER", res)
	}
	if res.Amount != 2_000 || res.Fee != 25 || res.Total != 2_025 {
		t.Fatalf("money = amount %d fee %d total %d, want 2000 / 25 / 2025", res.Amount, res.Fee, res.Total)
	}
	if res.TransactionID == uuid.Nil || res.RefCode == "" || res.CreatedAt.IsZero() {
		t.Fatalf("identity fields missing: %+v", res)
	}
	if w.e.InstanceCount(t, res.TransactionID) != 0 {
		t.Fatal("a held request must not start the workflow")
	}
}

func TestEngineRequest_RetryWithTheSameKeyReturnsTheSameTransaction(t *testing.T) {
	w := newEngineWorld(t, 10_000, 0, true)
	ctx := context.Background()
	key := uuid.NewString()

	first, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000))
	if err != nil {
		t.Fatal(err)
	}
	again, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if again.TransactionID != first.TransactionID || again.RefCode != first.RefCode ||
		again.Amount != first.Amount || again.Fee != first.Fee || again.Total != first.Total ||
		again.Status != first.Status || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("retry must return the stored transaction:\n first %+v\n retry %+v", first, again)
	}
	if n := w.txnCount(t); n != 1 {
		t.Fatalf("%d transactions for the key, want 1", n)
	}
}

// PRESERVE QUIRK (report 02 3.3 item 3): the result of FindReplay is discarded, so a retry is not
// answered before the guard. A limit that tightened since the first request refuses the retry.
func TestEngineRequest_RetryRunsTheOfferGuardAgain(t *testing.T) {
	w := newEngineWorld(t, 10_000, 0, true)
	ctx := context.Background()
	key := uuid.NewString()
	if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000)); err != nil {
		t.Fatal(err)
	}

	if _, err := w.e.Pool.Exec(ctx, `UPDATE offer_services SET max_amount_per_txn = 1_000 WHERE id = $1`, w.offerService); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000)); !errors.Is(err, offerguard.ErrLimitPerTxn) {
		t.Fatalf("a retry after the limit tightened: err = %v, want ErrLimitPerTxn (the guard runs before the insert conflict)", err)
	}
	if n := w.txnCount(t); n != 1 {
		t.Fatalf("%d transactions, want 1", n)
	}
}

// The interval throttle looks at the sender's last attempt of the same type but IGNORES requests
// that are still held for authentication (LastUserTxnAt: status <> 'awaiting_auth'). So at request
// time a held request does not arm the throttle: neither a retry nor a new request is refused.
// The throttle is enforced again at confirm time (limit_window_race_test), which is where a held
// request starts counting. Recorded as-is; this is easy to misread as "retries are rate limited".
func TestEngineRequest_AHeldRequestDoesNotArmTheIntervalThrottle(t *testing.T) {
	w := newEngineWorld(t, 10_000, 3_600, true)
	ctx := context.Background()
	key := uuid.NewString()
	if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000)); err != nil {
		t.Fatalf("retry inside the interval: %v (a held request must not arm the throttle)", err)
	}
	if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(uuid.NewString(), 2_000)); err != nil {
		t.Fatalf("a NEW request inside the interval: %v (a held request must not arm the throttle)", err)
	}
	if n := w.txnCount(t); n != 2 {
		t.Fatalf("%d transactions, want 2: the retry reuses the first, the new key makes a second", n)
	}
}

// An attempt that is NOT held does arm the throttle: a transaction the sender completed a moment
// ago refuses the next request as too frequent, whatever its key.
func TestEngineRequest_ACompletedAttemptArmsTheIntervalThrottle(t *testing.T) {
	w := newEngineWorld(t, 10_000, 3_600, true)
	ctx := context.Background()
	// Funding is itself a P2P transaction of this sender; put it back to "just now".
	if _, err := w.e.Pool.Exec(ctx, `UPDATE transactions SET created_at = now(), started_at = now() WHERE initiated_by = $1`, w.sender); err != nil {
		t.Fatal(err)
	}
	if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(uuid.NewString(), 2_000)); !errors.Is(err, offerguard.ErrTooFrequent) {
		t.Fatalf("err = %v, want ErrTooFrequent", err)
	}
	if n := w.txnCount(t); n != 0 {
		t.Fatalf("%d transactions created by the refused request, want 0", n)
	}
}

// Order of the checks, from first to last. Each case makes ONE earlier check fail while every
// later check would also fail, and requires the earlier error.
func TestEngineRequest_ErrorPrecedence(t *testing.T) {
	w := newEngineWorld(t, 10_000, 0, true)
	ctx := context.Background()
	key := uuid.NewString()
	if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000)); err != nil {
		t.Fatal(err)
	}
	// from here on the stored request exists and the offer cap is below any new amount
	if _, err := w.e.Pool.Exec(ctx, `UPDATE offer_services SET max_amount_per_txn = 100 WHERE id = $1`, w.offerService); err != nil {
		t.Fatal(err)
	}

	t.Run("amount before key: amount 0 with no key is an amount error", func(t *testing.T) {
		in := w.in("", 0)
		if _, err := w.e.Svc.ExecuteEngineRequest(ctx, in); !errors.Is(err, wallet.ErrAmountInvalid) {
			t.Fatalf("err = %v, want ErrAmountInvalid", err)
		}
	})
	t.Run("negative amount", func(t *testing.T) {
		if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(uuid.NewString(), -5)); !errors.Is(err, wallet.ErrAmountInvalid) {
			t.Fatalf("err = %v, want ErrAmountInvalid", err)
		}
	})
	t.Run("key before service: no key with an unknown service", func(t *testing.T) {
		in := w.in("", 2_000)
		in.ServiceCode = "NO_SUCH_SERVICE"
		if _, err := w.e.Svc.ExecuteEngineRequest(ctx, in); !errors.Is(err, wallet.ErrIdempotencyKeyRequired) {
			t.Fatalf("err = %v, want ErrIdempotencyKeyRequired", err)
		}
	})
	t.Run("payload hash before the guard: same key, other amount, over the cap", func(t *testing.T) {
		if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 3_000)); !errors.Is(err, wallet.ErrIdempotencyKeyReused) {
			t.Fatalf("err = %v, want ErrIdempotencyKeyReused (not ErrLimitPerTxn)", err)
		}
	})
	t.Run("the guard answers once the key is new", func(t *testing.T) {
		if _, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(uuid.NewString(), 2_000)); !errors.Is(err, offerguard.ErrLimitPerTxn) {
			t.Fatalf("err = %v, want ErrLimitPerTxn", err)
		}
	})
	if n := w.txnCount(t); n != 1 {
		t.Fatalf("%d transactions after the refused calls, want 1: a refused request must not leave a row", n)
	}
}

// Many requests with the same key at the same moment all pass the pre-check (no row exists yet);
// one inserts, the others hit the unique index and are answered from the stored row by the
// conflict branch. Every caller must get the same transaction, with the quote the first one got.
// This is the only test that reaches that branch, so it also pins what the branch reports.
func TestEngineRequest_ConcurrentRequestsWithOneKeyShareOneTransaction(t *testing.T) {
	w := newEngineWorld(t, 10_000, 0, true)
	ctx := context.Background()
	key := uuid.NewString()

	const n = 16
	results := make([]transfer.EngineRequestResult, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			results[i], errs[i] = w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000))
		})
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		r, first := results[i], results[0]
		if r.TransactionID != first.TransactionID || r.RefCode != first.RefCode {
			t.Fatalf("call %d got another transaction: %+v vs %+v", i, r, first)
		}
		if r.Status != "awaiting_auth" || r.AuthRequired != "pin" || r.ServiceCode != "P2P_TRANSFER" ||
			r.Amount != 2_000 || r.Fee != 25 || r.Total != 2_025 {
			t.Fatalf("call %d result = %+v, want awaiting_auth / pin / P2P_TRANSFER / 2000 + 25", i, r)
		}
	}
	if got := w.txnCount(t); got != 1 {
		t.Fatalf("%d transactions for one key, want 1", got)
	}
}

// A key belongs to one user: another user using the same string starts an independent request.
func TestEngineRequest_TheSameKeyForAnotherUserIsIndependent(t *testing.T) {
	w := newEngineWorld(t, 10_000, 0, true)
	ctx := context.Background()
	key := uuid.NewString()
	first, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(key, 2_000))
	if err != nil {
		t.Fatal(err)
	}

	other, otherWallet, _ := w.e.UserWithMoney(t, 0)
	testkit.Fund(t, w.e.Pool, other, otherWallet, 20_000)
	engineOffer(t, w.e, other, 10_000, 0, true)
	in := w.in(key, 2_000)
	in.SenderUserID = other
	got, err := w.e.Svc.ExecuteEngineRequest(ctx, in)
	if err != nil {
		t.Fatalf("other user with the same key: %v", err)
	}
	if got.TransactionID == first.TransactionID {
		t.Fatal("another user received the first user's transaction")
	}
}

// PRESERVE QUIRK: an unknown service code is replaced by P2P_TRANSFER instead of being refused.
func TestEngineRequest_UnknownServiceCodeFallsBackToP2P(t *testing.T) {
	w := newEngineWorld(t, 10_000, 0, true)
	in := w.in(uuid.NewString(), 2_000)
	in.ServiceCode = "no_such_service"
	res, err := w.e.Svc.ExecuteEngineRequest(context.Background(), in)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if res.ServiceCode != "P2P_TRANSFER" {
		t.Fatalf("service = %q, want the fallback P2P_TRANSFER", res.ServiceCode)
	}
}

// PRESERVE QUIRK (authFor fails open): an offer with no auth matrix needs "pin", whatever the amount.
func TestEngineRequest_NoAuthMatrixMeansPinForAnyAmount(t *testing.T) {
	w := newEngineWorld(t, 0, 0, false) // cap 0 = no cap
	ctx := context.Background()
	for _, amount := range []int64{2_000, 9_000, 250_000} {
		if amount > 20_000 {
			testkit.Fund(t, w.e.Pool, w.sender, mustWallet(t, w), amount)
		}
		res, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(uuid.NewString(), amount))
		if err != nil {
			t.Fatalf("amount %d: %v", amount, err)
		}
		if res.AuthRequired != "pin" {
			t.Fatalf("amount %d: auth = %q, want pin (no matrix configured)", amount, res.AuthRequired)
		}
	}
}

func mustWallet(t *testing.T, w *engineWorld) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := w.e.Pool.QueryRow(context.Background(), `SELECT id FROM wallets WHERE owner_id=$1 AND owner_type='user' AND purpose='main'`, w.sender).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// With the standard matrix the same amounts need a stronger method.
func TestEngineRequest_AuthMethodFollowsTheMatrixBands(t *testing.T) {
	w := newEngineWorld(t, 0, 0, true)
	ctx := context.Background()
	for _, tc := range []struct {
		amount int64
		want   string
	}{{2_000, "pin"}, {7_999, "pin"}, {8_000, "otp"}, {9_000, "otp"}} {
		res, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(uuid.NewString(), tc.amount))
		if err != nil {
			t.Fatalf("amount %d: %v", tc.amount, err)
		}
		if res.AuthRequired != tc.want {
			t.Fatalf("amount %d: auth = %q, want %q", tc.amount, res.AuthRequired, tc.want)
		}
	}
}

func TestEngineRequest_InsufficientBalanceIsRefusedBeforeAnyRowIsWritten(t *testing.T) {
	w := newEngineWorld(t, 0, 0, true)
	in := w.in(uuid.NewString(), 19_990) // 20,000 funded; amount + the 25 fee does not fit
	if _, err := w.e.Svc.ExecuteEngineRequest(context.Background(), in); err == nil {
		t.Fatal("a request the balance cannot cover was accepted")
	}
	if n := w.txnCount(t); n != 0 {
		t.Fatalf("%d transactions left behind, want 0", n)
	}
}
