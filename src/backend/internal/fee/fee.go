// Package fee computes transaction fees from fee_policies. Fees are frozen
// onto the transaction row at creation time (docs f5 §5).
package fee

import (
	"context"
	"errors"
	"math"
	"math/bits"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
)

// Policy is the pure view used by Calc.
type Policy struct {
	FixedFee  int64
	PercentBP int64 // basis points: 10 = 0.10%
	MinFee    int64
	MaxFee    int64 // 0 with HasMax=false means no cap
	HasMax    bool
}

// Calc computes the fee for amount under p. Pure — unit-testable.
func Calc(p Policy, amount int64) int64 {
	f := satAdd(p.FixedFee, satPercent(amount, p.PercentBP))
	if f < p.MinFee {
		f = p.MinFee
	}
	if p.HasMax && f > p.MaxFee {
		f = p.MaxFee
	}
	if f < 0 {
		f = 0
	}
	return f
}

// satPercent is amount*bp/10_000 truncated, saturating at MaxInt64 when the product does not fit. In plain int64 the
// product wrapped negative for a huge amount, fell to Calc's "f < 0" clamp and the fee became ZERO (BUG-0028).
// Saturating makes the fee the largest value, which the policy cap (if any) then lowers as usual.
func satPercent(amount, bp int64) int64 {
	if amount == 0 || bp == 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(abs64(amount)), uint64(abs64(bp))) // the exact 128-bit product
	// Div64 panics when hi >= the divisor, and in that case the quotient cannot fit in 64 bits anyway.
	// mag is the magnitude of the exact result, capped at 2^63 (one more than MaxInt64) so that the negative side
	// can reach MinInt64 exactly.
	const limit = uint64(1) << 63
	mag := limit
	if hi < 10_000 {
		if q, _ := bits.Div64(hi, lo, 10_000); q < limit {
			mag = q
		}
	}
	if (amount < 0) != (bp < 0) {
		if mag == limit {
			return math.MinInt64
		}
		return -int64(mag)
	}
	if mag >= limit {
		return math.MaxInt64
	}
	return int64(mag)
}

// abs64 is |x| as a uint64, exact for every int64 including MinInt64.
func abs64(x int64) uint64 {
	if x < 0 {
		return uint64(-(x + 1)) + 1
	}
	return uint64(x)
}

// satAdd is a+b saturating at the int64 limits.
func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// ErrAmountTooLarge: the amount plus its fee does not fit in int64. Every caller adds the two (balance pre-check, the
// VALIDATE step, the MOVE_FUNDS legs), so a request like that is refused here, once, before any of them can wrap (BUG-0028).
var ErrAmountTooLarge = errors.New("amount plus fee is too large")

type Service struct{ q *store.Queries }

func NewService(pool *pgxpool.Pool) *Service { return &Service{q: store.New(pool)} }

// NewServiceWithQueries lets a caller that already holds a transaction read fee policies on
// that same connection instead of taking a second one from the pool.
func NewServiceWithQueries(q *store.Queries) *Service { return &Service{q: q} }

// For returns the fee for a transaction type given the user's KYC tier.
// No policy row means the transfer is free (explicit product default).
func (s *Service) For(ctx context.Context, txnType store.TxnType, tier store.KycStatus, amount int64) (int64, error) {
	row, err := s.q.GetFeePolicy(ctx, store.GetFeePolicyParams{TxnType: txnType, KycTier: tier})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	p := Policy{FixedFee: row.FixedFee, PercentBP: int64(row.PercentBp), MinFee: row.MinFee}
	if row.MaxFee.Valid {
		p.HasMax, p.MaxFee = true, row.MaxFee.Int64
	}
	f := Calc(p, amount)
	if amount > 0 && f > math.MaxInt64-amount { // amount + f would wrap negative in every caller
		return 0, ErrAmountTooLarge
	}
	return f, nil
}
