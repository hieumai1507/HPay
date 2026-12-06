package offerguard_test

// BUG-0022: a failed read of the auth matrix must stop the request, not lower the required credential.
// authFor used to turn ANY error from ListAuthMatrix into "pin", so a transient database error made a
// transfer that needs an OTP or a second factor ask for the PIN alone.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hieumai1507/hpay-backend/internal/offerguard"
	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
	"github.com/hieumai1507/hpay-backend/internal/testutil"
)

var errMatrixDown = errors.New("simulated: the auth matrix cannot be read")

// failingMatrixDB is a real pool that fails only the auth-matrix query.
type failingMatrixDB struct{ pool *pgxpool.Pool }

func (f failingMatrixDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return f.pool.Exec(ctx, sql, args...)
}

func (f failingMatrixDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "FROM offer_auth_matrix") {
		return nil, errMatrixDown
	}
	return f.pool.Query(ctx, sql, args...)
}

func (f failingMatrixDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return f.pool.QueryRow(ctx, sql, args...)
}

func TestCheck_AFailedAuthMatrixReadStopsTheRequest(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	userID := setupOffer(t, pool, "P2P_TRANSFER", defaultLimits())
	g := offerguard.NewWithQueries(store.New(failingMatrixDB{pool: pool}))

	// 36,000 is in the 2fa tier of defaultLimits. With the matrix unreadable the answer must be an
	// error, never a decision that asks for less than the tier requires.
	dec, err := g.Check(context.Background(), userID, "P2P_TRANSFER", store.TxnTypeP2p, 36_000)
	if err == nil {
		t.Fatalf("Check succeeded with auth method %q although the matrix could not be read", dec.AuthMethod)
	}
	if !errors.Is(err, errMatrixDown) {
		t.Fatalf("err = %v, want the matrix read error to be returned", err)
	}
	if dec != (offerguard.Decision{}) {
		t.Fatalf("a decision came back with the error: %+v", dec)
	}
}

// The deliberate fallback stays: an offer service with NO matrix row at all asks for the PIN, the floor
// every money movement already has.
func TestCheck_AnEmptyAuthMatrixStillMeansPin(t *testing.T) {
	pool := testutil.PoolFromEnv(t)
	lim := defaultLimits()
	lim.tiers = nil
	userID := setupOffer(t, pool, "P2P_TRANSFER", lim)
	g := offerguard.New(pool)
	dec, err := g.Check(context.Background(), userID, "P2P_TRANSFER", store.TxnTypeP2p, 36_000)
	if err != nil {
		t.Fatal(err)
	}
	if dec.AuthMethod != "pin" {
		t.Fatalf("auth = %q, want pin for an offer service without matrix rows", dec.AuthMethod)
	}
}
