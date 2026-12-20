package fee

// BUG-0028 follow-up (found by the independent review): once Calc saturates instead of wrapping, a huge amount gets a
// huge fee, and every caller then adds amount+fee in plain int64 (balance pre-check, VALIDATE, MOVE_FUNDS legs). That
// sum wraps negative and slips under "balance < amount+fee". Service.For is the one place every caller gets the fee
// from, so it refuses a request whose amount plus fee does not fit in int64: then no caller can ever overflow.

import (
	"context"
	"errors"
	"math"
	"testing"

	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
	"github.com/hieumai1507/hpay-backend/internal/testutil"
)

// withPolicy runs fn against a Service whose p2p policy is the given one, inside a transaction that is rolled back,
// so the shared test database is never changed.
func withPolicy(t *testing.T, fixed int64, bp int32, fn func(*Service)) {
	t.Helper()
	pool := testutil.PoolFromEnv(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO fee_policies (txn_type, kyc_status, fixed_fee, percent_bp, min_fee, max_fee, is_active, version)
		VALUES ('p2p', NULL, $1, $2, 0, NULL, true, 999999)`, fixed, bp); err != nil {
		t.Fatal(err)
	}
	fn(NewServiceWithQueries(store.New(tx)))
}

func TestFor_RefusesAnAmountWhoseFeePushesTheTotalPastInt64(t *testing.T) {
	ctx := context.Background()
	withPolicy(t, 0, 10, func(s *Service) { // 0.10%
		fee, err := s.For(ctx, store.TxnTypeP2p, store.KycStatusNone, math.MaxInt64)
		if !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("For(MaxInt64) = fee %d, err %v; want ErrAmountTooLarge (amount + fee does not fit)", fee, err)
		}
		if fee != 0 {
			t.Fatalf("a refused request must not return a fee, got %d", fee)
		}
	})
	withPolicy(t, 0, 10_000, func(s *Service) { // 100%: the sum is exactly 2*amount
		over := int64(math.MaxInt64/2 + 1)
		if _, err := s.For(ctx, store.TxnTypeP2p, store.KycStatusNone, over); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("For(%d) at 100%% err = %v, want ErrAmountTooLarge", over, err)
		}
	})
}

// The edge: the largest amount whose total still fits is accepted, and ordinary requests are untouched.
func TestFor_AcceptsATotalThatJustFits(t *testing.T) {
	ctx := context.Background()
	withPolicy(t, 0, 10_000, func(s *Service) {
		ok := int64(math.MaxInt64 / 2) // fee = amount, total = MaxInt64 - 1
		fee, err := s.For(ctx, store.TxnTypeP2p, store.KycStatusNone, ok)
		if err != nil || fee != ok {
			t.Fatalf("For(%d) at 100%% = %d, %v; want fee %d and no error", ok, fee, err, ok)
		}
	})
	withPolicy(t, 25, 0, func(s *Service) {
		if fee, err := s.For(ctx, store.TxnTypeP2p, store.KycStatusNone, 1_000_000); err != nil || fee != 25 {
			t.Fatalf("ordinary request = %d, %v; want 25, nil", fee, err)
		}
		if fee, err := s.For(ctx, store.TxnTypeP2p, store.KycStatusNone, math.MaxInt64-25); err != nil || fee != 25 {
			t.Fatalf("a flat fee with a total that exactly fits = %d, %v; want 25, nil", fee, err)
		}
		if _, err := s.For(ctx, store.TxnTypeP2p, store.KycStatusNone, math.MaxInt64-24); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("a flat fee that tips the total over MaxInt64: err = %v, want ErrAmountTooLarge", err)
		}
	})
}
