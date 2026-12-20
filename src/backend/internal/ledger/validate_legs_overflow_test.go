package ledger

// BUG-0028: ValidateLegs added leg amounts in plain int64, so legs whose sums wrap passed as "balanced" (the database
// check on ledger_postings.total_amount stopped it later, with a raw constraint error and not a ledger sentinel).
// A side whose sum does not fit in int64 is an invalid posting and must be refused here, by the ledger itself.

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"

	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
)

func TestValidateLegs_ASumThatOverflowsInt64IsRefused(t *testing.T) {
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, tc := range []struct {
		name string
		legs []Leg
	}{
		{"both sides wrap to the same negative number", []Leg{
			{a, store.EntryDirectionDebit, math.MaxInt64}, {b, store.EntryDirectionDebit, math.MaxInt64},
			{c, store.EntryDirectionCredit, math.MaxInt64}, {d, store.EntryDirectionCredit, math.MaxInt64},
		}},
		// Exactly ONE side wraps in each of the next two cases, so each detects its own side (the other side's sum
		// fits and is simply different, which is also unbalanced: the overflow must still be reported as such).
		{"only the debit side overflows", []Leg{
			{a, store.EntryDirectionDebit, math.MaxInt64}, {b, store.EntryDirectionDebit, 1},
			{c, store.EntryDirectionCredit, math.MaxInt64},
		}},
		{"only the credit side overflows", []Leg{
			{a, store.EntryDirectionDebit, math.MaxInt64},
			{b, store.EntryDirectionCredit, math.MaxInt64}, {c, store.EntryDirectionCredit, 1},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLegs(tc.legs)
			if !errors.Is(err, ErrInvalidLeg) {
				t.Fatalf("err = %v, want ErrInvalidLeg (a leg sum that does not fit in int64)", err)
			}
			if !strings.Contains(err.Error(), "overflow") {
				t.Fatalf("err = %v, want the message to say overflow", err)
			}
		})
	}
}

// The overflow check runs AFTER the per-leg checks, so a posting that is both wrapped and malformed keeps the error it
// always had. These cases overflow a side AND break a per-leg rule that comes later in the legs; each must still report
// the per-leg rule, with the same text as before the overflow check existed.
func TestValidateLegs_PerLegErrorsStillWinOverTheOverflowCheck(t *testing.T) {
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, tc := range []struct {
		name string
		legs []Leg
		want string
	}{
		{"a later zero amount", []Leg{
			{a, store.EntryDirectionDebit, math.MaxInt64}, {b, store.EntryDirectionDebit, math.MaxInt64},
			{c, store.EntryDirectionCredit, 0},
		}, "amount must be positive"},
		{"a later nil wallet", []Leg{
			{a, store.EntryDirectionDebit, math.MaxInt64}, {b, store.EntryDirectionDebit, math.MaxInt64},
			{uuid.Nil, store.EntryDirectionCredit, 1},
		}, "nil wallet id"},
		{"a later unknown direction", []Leg{
			{a, store.EntryDirectionDebit, math.MaxInt64}, {b, store.EntryDirectionDebit, math.MaxInt64},
			{c, store.EntryDirection("sideways"), 1}, {d, store.EntryDirectionCredit, 1},
		}, "unknown direction"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLegs(tc.legs)
			if !errors.Is(err, ErrInvalidLeg) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalidLeg mentioning %q (not the overflow error)", err, tc.want)
			}
			if strings.Contains(err.Error(), "overflow") {
				t.Fatalf("err = %v: the overflow check must not pre-empt a per-leg error", err)
			}
		})
	}
}

// The largest posting that still fits is accepted, and the ordinary checks keep their order.
func TestValidateLegs_TheLargestPostingThatFitsIsAccepted(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	legs := []Leg{{a, store.EntryDirectionDebit, math.MaxInt64}, {b, store.EntryDirectionCredit, math.MaxInt64}}
	if err := ValidateLegs(legs); err != nil {
		t.Fatalf("err = %v, want nil (MaxInt64 on each side does not overflow)", err)
	}
}

func TestValidateLegs_UnbalancedStillWinsOverNothingElseWhenNoOverflow(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	err := ValidateLegs([]Leg{{a, store.EntryDirectionDebit, 100}, {b, store.EntryDirectionCredit, 99}})
	if !errors.Is(err, ErrUnbalanced) {
		t.Fatalf("err = %v, want ErrUnbalanced", err)
	}
}
