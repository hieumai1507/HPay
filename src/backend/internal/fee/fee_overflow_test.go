package fee

// BUG-0028: Calc computed amount*PercentBP in plain int64. For an absurdly large amount the product wraps to a
// negative number, the fee then fell to the "f < 0" clamp and became ZERO: a huge transfer paid no fee. The result must
// saturate (the largest fee) when the product does not fit, never wrap.

import (
	"math"
	"math/big"
	"testing"
)

func TestCalc_AHugeAmountSaturatesInsteadOfWrappingToZero(t *testing.T) {
	p := Policy{FixedFee: 25, PercentBP: 10} // 0.10%
	got := Calc(p, math.MaxInt64)
	if got <= 0 {
		t.Fatalf("Calc(MaxInt64) = %d, want a large positive fee (the product wrapped)", got)
	}
	// 0.10% of MaxInt64 truncated, plus the fixed fee: the exact value (9223372036854775807 * 10 / 10000 = 9223372036854775)
	if want := int64(9223372036854775 + 25); got != want {
		t.Fatalf("Calc(MaxInt64) = %d, want exactly %d", got, want)
	}
}

func TestCalc_ASumThatDoesNotFitSaturatesToo(t *testing.T) {
	// the percentage part alone fits, adding the fixed fee does not
	p := Policy{FixedFee: math.MaxInt64, PercentBP: 5000}
	if got := Calc(p, 1_000_000); got != math.MaxInt64 {
		t.Fatalf("Calc = %d, want MaxInt64 (the sum overflowed)", got)
	}
}

func TestCalc_TheCapStillAppliesToASaturatedFee(t *testing.T) {
	p := Policy{PercentBP: 10, HasMax: true, MaxFee: 5_000}
	if got := Calc(p, math.MaxInt64); got != 5_000 {
		t.Fatalf("Calc = %d, want the MaxFee cap 5000", got)
	}
}

// The saturating arithmetic must agree with exact big-integer arithmetic wherever the exact result fits, and
// saturate wherever it does not. Checked against math/big over amounts and basis points around every boundary.
func TestSatPercent_AgreesWithBigIntegerArithmetic(t *testing.T) {
	// Negative amounts and basis points never come from the HTTP layer (both are validated positive), but Calc is
	// an exported pure function, so its behaviour on them is pinned too: same truncation toward zero, saturating at
	// both ends.
	amounts := []int64{0, 1, -1, 9_999, 10_000, 10_001, -10_001, 123_456_789, -123_456_789, 1 << 40, 1 << 53, math.MaxInt64 / 10_000,
		math.MaxInt64/10_000 + 1, math.MaxInt64 / 100, math.MaxInt64 / 10, math.MaxInt64 - 1, math.MaxInt64,
		-(math.MaxInt64 / 10), -math.MaxInt64, math.MinInt64 + 1}
	bps := []int64{0, 1, -1, 10, 100, 1000, -1000, 9_999, 10_000, 10_001, 1 << 31, math.MaxInt32, -math.MaxInt32}
	hiLimit := new(big.Int).SetInt64(math.MaxInt64)
	loLimit := new(big.Int).SetInt64(math.MinInt64)
	for _, a := range amounts {
		for _, bp := range bps {
			exact := new(big.Int).Mul(big.NewInt(a), big.NewInt(bp))
			exact.Quo(exact, big.NewInt(10_000)) // truncates toward zero, like Go's integer division
			var want int64
			switch {
			case exact.Cmp(hiLimit) > 0:
				want = math.MaxInt64
			case exact.Cmp(loLimit) < 0:
				want = math.MinInt64
			default:
				want = exact.Int64()
			}
			if got := satPercent(a, bp); got != want {
				t.Fatalf("satPercent(%d, %d) = %d, want %d", a, bp, got, want)
			}
		}
	}
}

func TestSatAdd(t *testing.T) {
	for _, tc := range []struct{ a, b, want int64 }{
		{1, 2, 3}, {-1, -2, -3}, {math.MaxInt64, 0, math.MaxInt64}, {math.MaxInt64, 1, math.MaxInt64},
		{math.MaxInt64 - 5, 5, math.MaxInt64}, {math.MaxInt64 - 5, 6, math.MaxInt64},
		{math.MinInt64, -1, math.MinInt64}, {math.MinInt64 + 5, -5, math.MinInt64}, {math.MinInt64, math.MaxInt64, -1},
	} {
		if got := satAdd(tc.a, tc.b); got != tc.want {
			t.Errorf("satAdd(%d, %d) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// The ordinary arithmetic is unchanged, byte for byte: truncation, the minimum, the cap and the zero clamp.
func TestCalc_OrdinaryResultsAreUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		p      Policy
		amount int64
		want   int64
	}{
		{"fixed only", Policy{FixedFee: 25}, 1_000_000, 25},
		{"percent truncates", Policy{PercentBP: 10}, 19_999, 19},
		{"percent plus fixed", Policy{FixedFee: 25, PercentBP: 100}, 10_000, 125},
		{"minimum lifts a small fee", Policy{PercentBP: 10, MinFee: 50}, 1_000, 50},
		{"cap lowers a large fee", Policy{PercentBP: 1000, HasMax: true, MaxFee: 300}, 1_000_000, 300},
		{"a negative fixed fee clamps to zero", Policy{FixedFee: -100}, 10, 0},
		{"zero amount", Policy{FixedFee: 25, PercentBP: 100}, 0, 25},
		{"the largest amount that still fits the product", Policy{PercentBP: 10}, math.MaxInt64 / 10, (math.MaxInt64 / 10) * 10 / 10_000},
		{"the product no longer fits but the fee does (the old code wrapped to 0)", Policy{PercentBP: 100}, 100_000_000_000_000_000, 1_000_000_000_000_000},
		{"MinInt64 as the amount", Policy{PercentBP: 10}, math.MinInt64, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Calc(tc.p, tc.amount); got != tc.want {
				t.Fatalf("Calc = %d, want %d", got, tc.want)
			}
		})
	}
}
