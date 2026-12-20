package money

// BUG-0028 follow-up: the end-to-end version of the case the independent review found. An offer with NO per-transaction
// cap (max_amount_per_txn = 0 means unlimited) and a percentage fee policy: a request for MaxInt64 used to get a fee that
// wrapped to 0 and was refused as "insufficient balance"; with a saturating fee the total amount+fee would wrap negative
// in the callers and slip under the balance check. It must be refused at the front door, before any row is written.

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/fee"
)

func TestEngineRequest_AHugeAmountIsRefusedBeforeAnyRowIsWritten(t *testing.T) {
	// no per-transaction cap, and no auth matrix (so the required method is pin): with the standard matrix a huge
	// amount lands in the 2fa band and is refused for the missing authenticator before the fee is ever computed
	w := newEngineWorld(t, 0, 0, false)
	ctx := context.Background()
	// a 0.10% policy for p2p that wins over the seeded one (higher version); removed again when the test ends
	var policyID uuid.UUID
	if err := w.e.Pool.QueryRow(ctx, `
		INSERT INTO fee_policies (txn_type, kyc_status, fixed_fee, percent_bp, min_fee, max_fee, is_active, version)
		VALUES ('p2p', NULL, 0, 10, 0, NULL, true, 999998) RETURNING id`).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = w.e.Pool.Exec(ctx, `DELETE FROM fee_policies WHERE id = $1`, policyID) })

	_, err := w.e.Svc.ExecuteEngineRequest(ctx, w.in(uuid.NewString(), math.MaxInt64))
	if !errors.Is(err, fee.ErrAmountTooLarge) {
		t.Fatalf("err = %v, want fee.ErrAmountTooLarge", err)
	}
	if n := w.txnCount(t); n != 0 {
		t.Fatalf("%d transactions left behind, want 0", n)
	}
}
