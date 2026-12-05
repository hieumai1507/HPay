package offerguard_test

// Characterization of the order of the offer checks (refactor plan, phase 1; report 02 R1).
// Check, CheckAmount and CheckWindows each repeat the same four tests on the resolved offer
// (offer active, service enabled, amount at least the minimum, amount at most the per-transaction
// cap). Which error a caller sees when several fail at once depends on that order, so it is pinned
// here for ALL THREE entry points before the copies are merged.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hieumai1507/hpay-backend/internal/offerguard"
	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
	"github.com/hieumai1507/hpay-backend/internal/testutil"
)

type entryPoint struct {
	name string
	call func(g *offerguard.Guard, user uuid.UUID, amount int64) error
}

func entryPoints() []entryPoint {
	ctx := context.Background()
	return []entryPoint{
		{"Check", func(g *offerguard.Guard, u uuid.UUID, a int64) error {
			_, err := g.Check(ctx, u, "P2P_TRANSFER", store.TxnTypeP2p, a)
			return err
		}},
		{"CheckAmount", func(g *offerguard.Guard, u uuid.UUID, a int64) error {
			return g.CheckAmount(ctx, u, "P2P_TRANSFER", a)
		}},
		{"CheckWindows", func(g *offerguard.Guard, u uuid.UUID, a int64) error {
			return g.CheckWindows(ctx, u, "P2P_TRANSFER", store.TxnTypeP2p, a, 0)
		}},
	}
}

func setOfferState(t *testing.T, pool *pgxpool.Pool, user uuid.UUID, offerActive, serviceEnabled bool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE offers SET is_active = $2 WHERE id = (SELECT offer_id FROM user_offers WHERE user_id = $1)`, user, offerActive); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE offer_services SET is_enabled = $2 WHERE offer_id = (SELECT offer_id FROM user_offers WHERE user_id = $1)`, user, serviceEnabled); err != nil {
		t.Fatal(err)
	}
}

func TestOfferChecks_SameOrderInEveryEntryPoint(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	g := offerguard.New(pool)
	lim := offerLimits{enabled: true, min: 100, perTxn: 1_000, daily: 0, monthly: 0, interval: 0}

	for _, tc := range []struct {
		name           string
		offerActive    bool
		serviceEnabled bool
		amount         int64
		want           error
	}{
		{"inactive offer beats a disabled service, a small amount and a large one", false, false, 50, offerguard.ErrOfferInactive},
		{"inactive offer beats an over-cap amount", false, true, 5_000, offerguard.ErrOfferInactive},
		{"a disabled service beats a below-minimum amount", true, false, 50, offerguard.ErrServiceDisabled},
		{"a disabled service beats an over-cap amount", true, false, 5_000, offerguard.ErrServiceDisabled},
		{"below the minimum", true, true, 99, offerguard.ErrBelowMin},
		{"exactly the minimum passes", true, true, 100, nil},
		{"exactly the cap passes", true, true, 1_000, nil},
		{"one over the cap", true, true, 1_001, offerguard.ErrLimitPerTxn},
		{"inside the band", true, true, 500, nil},
	} {
		for _, ep := range entryPoints() {
			t.Run(tc.name+" / "+ep.name, func(t *testing.T) {
				user := setupOffer(t, pool, "P2P_TRANSFER", lim)
				setOfferState(t, pool, user, tc.offerActive, tc.serviceEnabled)
				err := ep.call(g, user, tc.amount)
				if !errors.Is(err, tc.want) {
					t.Fatalf("%s(%d): err = %v, want %v", ep.name, tc.amount, err, tc.want)
				}
			})
		}
	}
}

// CheckWindows takes the fee separately: the minimum and the per-transaction cap are judged on the
// AMOUNT alone, and only the daily and monthly volume uses amount plus fee. Pinned because the
// merged helper must not start adding the fee to the per-transaction test.
func TestCheckWindows_FeeCountsTowardsVolumeButNotTowardsThePerTransactionCap(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	g := offerguard.New(pool)
	ctx := context.Background()
	user := setupOffer(t, pool, "P2P_TRANSFER", offerLimits{enabled: true, min: 0, perTxn: 1_000, daily: 1_200, monthly: 0, interval: 0})

	// amount 1,000 is at the cap; fee 500 would push it over if the fee counted: it must not
	if err := g.CheckWindows(ctx, user, "P2P_TRANSFER", store.TxnTypeP2p, 1_000, 0); err != nil {
		t.Fatalf("amount at the cap, no fee: %v", err)
	}
	err := g.CheckWindows(ctx, user, "P2P_TRANSFER", store.TxnTypeP2p, 1_000, 500)
	if errors.Is(err, offerguard.ErrLimitPerTxn) {
		t.Fatal("the fee was added to the per-transaction cap")
	}
	if !errors.Is(err, offerguard.ErrLimitDaily) {
		t.Fatalf("amount 1000 + fee 500 against a daily limit of 1200: err = %v, want ErrLimitDaily", err)
	}
	if err := g.CheckWindows(ctx, user, "P2P_TRANSFER", store.TxnTypeP2p, 1_000, 200); err != nil {
		t.Fatalf("amount 1000 + fee 200 is exactly the daily limit: %v", err)
	}
}

// A user with no explicit offer is judged by the default offer, and an unknown service is not in the offer.
func TestOfferChecks_UnknownServiceIsNotInTheOffer(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	g := offerguard.New(pool)
	user := setupOffer(t, pool, "P2P_TRANSFER", offerLimits{enabled: true})
	for _, ep := range []struct {
		name string
		call func() error
	}{
		{"Check", func() error {
			_, err := g.Check(context.Background(), user, "NO_SUCH_SERVICE", store.TxnTypeP2p, 100)
			return err
		}},
		{"CheckAmount", func() error { return g.CheckAmount(context.Background(), user, "NO_SUCH_SERVICE", 100) }},
		{"CheckWindows", func() error {
			return g.CheckWindows(context.Background(), user, "NO_SUCH_SERVICE", store.TxnTypeP2p, 100, 0)
		}},
	} {
		if err := ep.call(); !errors.Is(err, offerguard.ErrServiceNotInOffer) {
			t.Fatalf("%s for an unknown service: err = %v, want ErrServiceNotInOffer", ep.name, err)
		}
	}
}
