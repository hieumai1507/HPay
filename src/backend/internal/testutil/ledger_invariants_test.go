package testutil

// The sweep is only worth something if it really fires. Each case below builds a small
// ledger inside a transaction that is ALWAYS rolled back (ledger_entries is append-only, so
// nothing may be committed), breaks exactly one thing, and requires exactly the expected
// invariants to report new violations. The counts are compared with a baseline taken first,
// so these tests do not depend on what other tests left in the database.

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type fixture struct {
	tx      pgx.Tx
	txnID   uuid.UUID
	walletA uuid.UUID // system wallet, funding side (may be negative)
	walletB uuid.UUID // user wallet, receives 100
}

func mustExec(t *testing.T, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("setup %q: %v", sql, err)
	}
}

// seed creates a consistent transaction: A pays 100 to B. balanceAfterB is what the
// credit entry records (100 when consistent); withPosting controls the ledger_postings row.
func seed(t *testing.T, tx pgx.Tx, balanceAfterB int64, withPosting bool) fixture {
	t.Helper()
	ctx := context.Background()
	f := fixture{tx: tx}
	userID := uuid.New()
	mustExec(t, tx, `INSERT INTO users (id, phone, password_hash, full_name) VALUES ($1, $2, 'x', 'Invariant Test')`,
		userID, fmt.Sprintf("08%08d", userID.ID()%100_000_000))
	if err := tx.QueryRow(ctx, `INSERT INTO wallets (owner_type, owner_id, currency, purpose, system_code, balance)
		VALUES ('system', $1, 'USD', 'main', $2, -100) RETURNING id`,
		uuid.New(), "SYS_INV_"+uuid.NewString()[:8]).Scan(&f.walletA); err != nil {
		t.Fatalf("insert system wallet: %v", err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO wallets (owner_type, owner_id, currency, purpose, balance)
		VALUES ('user', $1, 'USD', 'main', 100) RETURNING id`, userID).Scan(&f.walletB); err != nil {
		t.Fatalf("insert user wallet: %v", err)
	}
	f.txnID = newTxn(t, tx, userID, "completed", "")
	mustExec(t, tx, `INSERT INTO ledger_entries (transaction_id, wallet_id, direction, amount, balance_after) VALUES ($1,$2,'debit',100,-100)`, f.txnID, f.walletA)
	mustExec(t, tx, `INSERT INTO ledger_entries (transaction_id, wallet_id, direction, amount, balance_after) VALUES ($1,$2,'credit',100,$3)`, f.txnID, f.walletB, balanceAfterB)
	if withPosting {
		mustExec(t, tx, `INSERT INTO ledger_postings (transaction_id, kind, total_amount) VALUES ($1,'forward',100)`, f.txnID)
	}
	return f
}

func newTxn(t *testing.T, tx pgx.Tx, userID uuid.UUID, status, workflow string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := tx.QueryRow(context.Background(), `INSERT INTO transactions (ref_code, type, amount, initiated_by, status, workflow_name)
		VALUES ($1, 'p2p', 100, $2, $3::txn_status, NULLIF($4, '')) RETURNING id`,
		"INV"+uuid.NewString()[:12], userID, status, workflow).Scan(&id)
	if err != nil {
		t.Fatalf("insert transaction: %v", err)
	}
	return id
}

func firedChecks(t *testing.T, tx pgx.Tx, baseline map[string]int64) map[string]int64 {
	t.Helper()
	now, err := LedgerViolationCounts(context.Background(), tx)
	if err != nil {
		t.Fatalf("count violations: %v", err)
	}
	delta := map[string]int64{}
	for id, n := range now {
		if n != baseline[id] {
			delta[id] = n - baseline[id]
		}
	}
	return delta
}

func TestLedgerSweep_FiresOnExactlyTheBrokenInvariant(t *testing.T) {
	pool := PoolFromEnv(t)
	ctx := context.Background()

	cases := []struct {
		name  string
		build func(t *testing.T, tx pgx.Tx)
		want  map[string]int64 // check id -> new violating rows
	}{
		{"a consistent transaction breaks nothing", func(t *testing.T, tx pgx.Tx) { seed(t, tx, 100, true) },
			map[string]int64{}},
		{"L1 an extra credit with no matching debit", func(t *testing.T, tx pgx.Tx) {
			f := seed(t, tx, 100, true)
			// Keep the wallet and balance_after consistent so only double entry is wrong.
			mustExec(t, tx, `INSERT INTO ledger_entries (transaction_id, wallet_id, direction, amount, balance_after) VALUES ($1,$2,'credit',7,107)`, f.txnID, f.walletB)
			mustExec(t, tx, `UPDATE wallets SET balance = 107 WHERE id = $1`, f.walletB)
		}, map[string]int64{"L1": 1}},
		{"L2 a wallet balance edited without a ledger entry", func(t *testing.T, tx pgx.Tx) {
			f := seed(t, tx, 100, true)
			mustExec(t, tx, `UPDATE wallets SET balance = 999 WHERE id = $1`, f.walletB)
		}, map[string]int64{"L2": 1, "L6": 1}}, // the newest balance_after no longer matches either
		{"L3 a completed engine transaction that moved no money", func(t *testing.T, tx pgx.Tx) {
			f := seed(t, tx, 100, true)
			var userID uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT initiated_by FROM transactions WHERE id = $1`, f.txnID).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			newTxn(t, tx, userID, "completed", "p2p_transfer") // violation
			newTxn(t, tx, userID, "completed", "")             // hand-made row, NOT a violation
			newTxn(t, tx, userID, "failed", "p2p_transfer")    // not completed, NOT a violation
		}, map[string]int64{"L3": 1}},
		{"L4 entries without a ledger_postings row", func(t *testing.T, tx pgx.Tx) { seed(t, tx, 100, false) },
			map[string]int64{"L4": 1, "L5": 1}}, // a missing posting also counts as a total of 0
		{"L5 posting total differs from the debits", func(t *testing.T, tx pgx.Tx) {
			f := seed(t, tx, 100, false)
			mustExec(t, tx, `INSERT INTO ledger_postings (transaction_id, kind, total_amount) VALUES ($1,'forward',50)`, f.txnID)
		}, map[string]int64{"L5": 1}},
		{"L6 newest balance_after differs from the wallet balance", func(t *testing.T, tx pgx.Tx) { seed(t, tx, 555, true) },
			map[string]int64{"L6": 1}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }() // never commit: ledger_entries is append-only

			baseline, err := LedgerViolationCounts(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			tc.build(t, tx)
			got := firedChecks(t, tx, baseline)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("new violations = %v, want exactly %v", got, tc.want)
			}

			lines, err := LedgerViolations(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			if len(tc.want) > 0 && len(lines) == 0 {
				t.Fatal("LedgerViolations returned nothing although a check fired")
			}
			var ids []string
			for id := range tc.want {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			t.Logf("fired %v; report lines: %d", ids, len(lines))
		})
	}
}
