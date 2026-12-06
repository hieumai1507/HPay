package ledger

// Characterization of ValidateLegs (refactor plan, phase 1, ledger group; report 03).
// It runs before any database access, so the ORDER of its checks decides which error a caller
// sees when several things are wrong at once. The existing TestValidateLegs only checks one fault
// at a time. No database, no Redis.

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"

	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
)

func TestValidateLegs_OrderOfChecks(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	debit, credit := store.EntryDirectionDebit, store.EntryDirectionCredit

	for _, tc := range []struct {
		name    string
		legs    []Leg
		wantErr error
		inText  string // a fragment of the error text that identifies WHICH check fired
		bare    bool   // the sentinel is returned as is, not wrapped
	}{
		// the leg count comes first: it beats a bad amount on the legs that do exist
		{"no legs", nil, ErrInvalidLeg, "need at least 2 legs, got 0", false},
		{"one leg with a zero amount", []Leg{{a, debit, 0}}, ErrInvalidLeg, "need at least 2 legs, got 1", false},

		// inside one leg: amount, then wallet id, then direction
		{"zero amount and nil wallet and bad direction", []Leg{{uuid.Nil, "refund", 0}, {b, credit, 100}}, ErrInvalidLeg, "amount must be positive", false},
		{"nil wallet and bad direction", []Leg{{uuid.Nil, "refund", 5}, {b, credit, 5}}, ErrInvalidLeg, "nil wallet id", false},
		{"bad direction alone", []Leg{{a, "refund", 5}, {b, credit, 5}}, ErrInvalidLeg, `unknown direction "refund"`, false},
		{"empty direction", []Leg{{a, "", 5}, {b, credit, 5}}, ErrInvalidLeg, `unknown direction ""`, false},

		// across legs: the first bad leg in list order wins
		{"leg 0 nil wallet, leg 1 bad direction", []Leg{{uuid.Nil, debit, 5}, {b, "refund", 5}}, ErrInvalidLeg, "nil wallet id", false},
		{"leg 0 bad direction, leg 1 zero amount", []Leg{{a, "refund", 5}, {b, credit, 0}}, ErrInvalidLeg, "unknown direction", false},

		// every leg is validated before the balance is looked at
		{"a bad last leg beats an unbalanced total", []Leg{{a, debit, 100}, {b, credit, 50}, {c, credit, 0}}, ErrInvalidLeg, "amount must be positive", false},

		// balance before the distinct-wallet rule
		{"one wallet, unbalanced", []Leg{{a, debit, 100}, {a, credit, 50}}, ErrUnbalanced, "debit=100 credit=50", false},
		{"one wallet, balanced", []Leg{{a, debit, 100}, {a, credit, 100}}, ErrSelfTransfer, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLegs(tc.legs)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.bare && err != tc.wantErr {
				t.Fatalf("err = %v, want the bare sentinel (it is returned unwrapped)", err)
			}
			if tc.inText != "" && !strings.Contains(err.Error(), tc.inText) {
				t.Fatalf("err = %q, want it to contain %q (a different check fired)", err.Error(), tc.inText)
			}
		})
	}
}

// Shapes that are accepted today.
func TestValidateLegs_AcceptedShapes(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	debit, credit := store.EntryDirectionDebit, store.EntryDirectionCredit
	for _, tc := range []struct {
		name string
		legs []Leg
	}{
		{"the same wallet on both sides as long as two wallets take part", []Leg{{a, debit, 100}, {a, credit, 40}, {b, credit, 60}}},
		{"a wallet with a debit and an equal credit (net zero) next to a real transfer", []Leg{{a, debit, 100}, {b, credit, 100}, {c, debit, 40}, {c, credit, 40}}},
		{"two debits and one credit", []Leg{{a, debit, 60}, {b, debit, 40}, {c, credit, 100}}},
		{"the smallest legal amount", []Leg{{a, debit, 1}, {b, credit, 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateLegs(tc.legs); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
		})
	}
}

// FINDING, recorded as-is: the debit and credit sums are plain int64 additions, so two legs of
// MaxInt64 on each side wrap to the same negative number and the posting passes ValidateLegs as
// "balanced". Today the database stops it later (ledger_postings.total_amount > 0, see the
// integration test), but ValidateLegs itself has no overflow check (constitution C-01 asks for one).
func TestValidateLegs_Int64OverflowWrapsAndIsAccepted(t *testing.T) {
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	legs := []Leg{
		{a, store.EntryDirectionDebit, math.MaxInt64}, {b, store.EntryDirectionDebit, math.MaxInt64},
		{c, store.EntryDirectionCredit, math.MaxInt64}, {d, store.EntryDirectionCredit, math.MaxInt64},
	}
	if err := ValidateLegs(legs); err != nil {
		t.Fatalf("err = %v; ValidateLegs used to accept wrapped sums. If an overflow check was added on purpose, update this test, the integration test and the plan", err)
	}
}
