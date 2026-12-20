package ledger_test

// Characterization of ledger.Post / PostWithQueries (refactor plan, phase 1, ledger group; report 03
// sections 3.1 and 5 R2). The 90-line function is the first target of the "split into steps" refactor,
// so these tests pin the observable contract of the steps, including the order they run in:
//
//	validate legs -> lock all wallets in one statement -> claim the (transaction, kind) guard
//	-> overdraft check on the NET delta per wallet -> one entry per leg (running balance_after, in leg
//	order) -> one balance update per wallet whose net delta is not zero.
//
// Part of the contract is odd: the ledger ignores wallet status, replays are recognised by the TOTAL
// alone, balance_after can be negative for a wallet that ends non-negative, and Post never commits.
// They are recorded as found, not endorsed.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hieumai1507/hpay-backend/internal/ledger"
	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
	"github.com/hieumai1507/hpay-backend/internal/testutil"
)

type entryRow struct {
	Wallet    uuid.UUID
	Direction string
	Amount    int64
	After     int64
}

type reader interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func entriesOf(t *testing.T, q reader, txn uuid.UUID) []entryRow {
	t.Helper()
	rows, err := q.Query(context.Background(),
		`SELECT wallet_id, direction::text, amount, balance_after FROM ledger_entries WHERE transaction_id = $1 ORDER BY id`, txn)
	if err != nil {
		t.Fatalf("read entries: %v", err)
	}
	defer rows.Close()
	var out []entryRow
	for rows.Next() {
		var e entryRow
		if err := rows.Scan(&e.Wallet, &e.Direction, &e.Amount, &e.After); err != nil {
			t.Fatalf("scan entry: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantEntries(t *testing.T, got, want []entryRow) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries in id order =\n  %+v\nwant\n  %+v", got, want)
	}
}

func versionOf(t *testing.T, pool *pgxpool.Pool, wallet uuid.UUID) int32 {
	t.Helper()
	var v int32
	if err := pool.QueryRow(context.Background(), `SELECT version FROM wallets WHERE id = $1`, wallet).Scan(&v); err != nil {
		t.Fatalf("read version: %v", err)
	}
	return v
}

func guardRows(t *testing.T, q reader, txn uuid.UUID) int {
	t.Helper()
	var n int
	if err := q.QueryRow(context.Background(), `SELECT count(*) FROM ledger_postings WHERE transaction_id = $1`, txn).Scan(&n); err != nil {
		t.Fatalf("count guard rows: %v", err)
	}
	return n
}

func debit(w uuid.UUID, amount int64) ledger.Leg {
	return ledger.Leg{WalletID: w, Direction: store.EntryDirectionDebit, Amount: amount}
}
func credit(w uuid.UUID, amount int64) ledger.Leg {
	return ledger.Leg{WalletID: w, Direction: store.EntryDirectionCredit, Amount: amount}
}

// balance_after is the wallet's running balance after each leg, in LEG order, not in wallet order.
func TestPostContract_BalanceAfterIsARunningBalanceInLegOrder(t *testing.T) {
	t.Run("two legs", func(t *testing.T) {
		f := newFixture(t) // sender holds 1,000, receiver 0
		txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
		if err := postKind(t, f.pool, txn, ledger.KindForward, f.legs(100)); err != nil {
			t.Fatal(err)
		}
		wantEntries(t, entriesOf(t, f.pool, txn), []entryRow{
			{f.sender, "debit", 100, 900},
			{f.receiver, "credit", 100, 100},
		})
	})

	t.Run("three legs with a fee wallet", func(t *testing.T) {
		f := newFixture(t)
		fee := testutil.SystemWallet(t, f.pool, "SYSTEM_FEE")
		feeBefore := testutil.WalletBalance(t, f.pool, fee)
		txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
		if err := postKind(t, f.pool, txn, ledger.KindForward, []ledger.Leg{debit(f.sender, 102), credit(f.receiver, 100), credit(fee, 2)}); err != nil {
			t.Fatal(err)
		}
		wantEntries(t, entriesOf(t, f.pool, txn), []entryRow{
			{f.sender, "debit", 102, 898},
			{f.receiver, "credit", 100, 100},
			{fee, "credit", 2, feeBefore + 2},
		})
	})

	// The same wallet on two legs: its running balance goes below zero between the legs, and
	// that is recorded. Only the NET effect on the wallet is checked against the overdraft rule.
	t.Run("a wallet on two legs dips below zero in between", func(t *testing.T) {
		f := newFixture(t)
		txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
		legs := []ledger.Leg{debit(f.sender, 1_500), credit(f.receiver, 500), credit(f.sender, 1_000)}
		if err := postKind(t, f.pool, txn, ledger.KindForward, legs); err != nil {
			t.Fatal(err)
		}
		wantEntries(t, entriesOf(t, f.pool, txn), []entryRow{
			{f.sender, "debit", 1_500, -500},
			{f.receiver, "credit", 500, 500},
			{f.sender, "credit", 1_000, 500},
		})
		if got := testutil.WalletBalance(t, f.pool, f.sender); got != 500 {
			t.Fatalf("sender balance = %d, want 500", got)
		}
	})
}

// The overdraft rule is judged on the net change of each non-system wallet, at the boundary.
func TestPostContract_OverdraftIsJudgedOnTheNetDeltaPerWallet(t *testing.T) {
	for _, tc := range []struct {
		name       string
		legs       func(f fixture) []ledger.Leg
		wantErr    error
		wantSender int64
	}{
		{"spend exactly the balance", func(f fixture) []ledger.Leg { return f.legs(1_000) }, nil, 0},
		{"one unit over the balance", func(f fixture) []ledger.Leg { return f.legs(1_001) }, ledger.ErrInsufficientBalance, 1_000},
		{"net spend equal to the balance (debit 1100, credit back 100)",
			func(f fixture) []ledger.Leg {
				return []ledger.Leg{debit(f.sender, 1_100), credit(f.receiver, 1_000), credit(f.sender, 100)}
			}, nil, 0},
		{"net spend one over the balance (debit 1101, credit back 100)",
			func(f fixture) []ledger.Leg {
				return []ledger.Leg{debit(f.sender, 1_101), credit(f.receiver, 1_001), credit(f.sender, 100)}
			}, ledger.ErrInsufficientBalance, 1_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
			err := postKind(t, f.pool, txn, ledger.KindForward, tc.legs(f))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got := testutil.WalletBalance(t, f.pool, f.sender); got != tc.wantSender {
				t.Fatalf("sender balance = %d, want %d", got, tc.wantSender)
			}
			if tc.wantErr != nil && entryCount(t, f.pool, txn) != 0 {
				t.Fatal("a refused posting left entries behind")
			}
		})
	}
}

// System wallets (cash in, fee, suspense) may go negative: that is how money enters the system.
func TestPostContract_SystemWalletsMayGoNegative(t *testing.T) {
	f := newFixture(t)
	cash := testutil.SystemWallet(t, f.pool, "SYSTEM_CASH_IN")
	before := testutil.WalletBalance(t, f.pool, cash)
	txn := insertTxn(t, f.pool, f.user, cash, f.receiver, 5_000_000)
	if err := postKind(t, f.pool, txn, ledger.KindForward, []ledger.Leg{debit(cash, 5_000_000), credit(f.receiver, 5_000_000)}); err != nil {
		t.Fatalf("a debit larger than the system wallet balance: %v", err)
	}
	if got := testutil.WalletBalance(t, f.pool, cash); got != before-5_000_000 {
		t.Fatalf("cash-in balance = %d, want %d", got, before-5_000_000)
	}
}

// FINDING, recorded as-is: the posting engine never looks at wallet status. A locked or closed
// wallet can be debited and credited; any account lock must be enforced by the callers.
func TestPostContract_LedgerDoesNotLookAtWalletStatus(t *testing.T) {
	for _, status := range []string{"locked", "closed"} {
		t.Run(status+" receiver", func(t *testing.T) {
			f := newFixture(t)
			if _, err := f.pool.Exec(context.Background(), `UPDATE wallets SET status = $2::wallet_status WHERE id = $1`, f.receiver, status); err != nil {
				t.Fatal(err)
			}
			txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
			if err := postKind(t, f.pool, txn, ledger.KindForward, f.legs(100)); err != nil {
				t.Fatalf("posting to a %s wallet: %v (the ledger used to ignore wallet status; if that changed on purpose, update this test and the plan)", status, err)
			}
			if got := testutil.WalletBalance(t, f.pool, f.receiver); got != 100 {
				t.Fatalf("receiver balance = %d, want 100", got)
			}
		})
	}
	t.Run("locked sender", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.pool.Exec(context.Background(), `UPDATE wallets SET status = 'locked' WHERE id = $1`, f.sender); err != nil {
			t.Fatal(err)
		}
		txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
		if err := postKind(t, f.pool, txn, ledger.KindForward, f.legs(100)); err != nil {
			t.Fatalf("posting from a locked wallet: %v", err)
		}
	})
}

// One balance update per wallet, however many legs it has, and none for a wallet whose net change
// is zero (its entries are still written).
func TestPostContract_OneBalanceUpdatePerWalletAndNoneForANetZeroWallet(t *testing.T) {
	f := newFixture(t)
	_, third := testutil.NewUserWithWallet(t, f.pool)
	txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
	senderV, receiverV, thirdV := versionOf(t, f.pool, f.sender), versionOf(t, f.pool, f.receiver), versionOf(t, f.pool, third)

	legs := []ledger.Leg{debit(f.sender, 100), credit(f.receiver, 100), debit(third, 40), credit(third, 40)}
	if err := postKind(t, f.pool, txn, ledger.KindForward, legs); err != nil {
		t.Fatal(err)
	}
	wantEntries(t, entriesOf(t, f.pool, txn), []entryRow{
		{f.sender, "debit", 100, 900},
		{f.receiver, "credit", 100, 100},
		{third, "debit", 40, -40}, // a wallet with no money may go negative between its own legs
		{third, "credit", 40, 0},
	})
	if got := versionOf(t, f.pool, f.sender); got != senderV+1 {
		t.Fatalf("sender version %d -> %d, want +1", senderV, got)
	}
	if got := versionOf(t, f.pool, f.receiver); got != receiverV+1 {
		t.Fatalf("receiver version %d -> %d, want +1", receiverV, got)
	}
	if got := versionOf(t, f.pool, third); got != thirdV {
		t.Fatalf("net-zero wallet version %d -> %d, want unchanged", thirdV, got)
	}
	if got := testutil.WalletBalance(t, f.pool, third); got != 0 {
		t.Fatalf("net-zero wallet balance = %d, want 0", got)
	}

	// a wallet with two legs and a non-zero net still gets exactly one update
	f2 := newFixture(t)
	txn2 := insertTxn(t, f2.pool, f2.user, f2.sender, f2.receiver, 100)
	v := versionOf(t, f2.pool, f2.sender)
	if err := postKind(t, f2.pool, txn2, ledger.KindForward, []ledger.Leg{debit(f2.sender, 300), credit(f2.receiver, 250), credit(f2.sender, 50)}); err != nil {
		t.Fatal(err)
	}
	if got := versionOf(t, f2.pool, f2.sender); got != v+1 {
		t.Fatalf("a wallet on two legs: version %d -> %d, want exactly +1", v, got)
	}
}

// The guard records the sum of the debit legs and replays are recognised by that total alone.
func TestPostContract_TheGuardComparesOnlyTheTotal(t *testing.T) {
	f := newFixture(t)
	fee := testutil.SystemWallet(t, f.pool, "SYSTEM_FEE")
	txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)

	if err := postKind(t, f.pool, txn, ledger.KindForward, []ledger.Leg{debit(f.sender, 102), credit(f.receiver, 100), credit(fee, 2)}); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := f.pool.QueryRow(context.Background(), `SELECT total_amount FROM ledger_postings WHERE transaction_id=$1 AND kind='forward'`, txn).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 102 {
		t.Fatalf("guard total = %d, want 102 (the sum of the debit legs)", total)
	}
	senderAfter, receiverAfter := testutil.WalletBalance(t, f.pool, f.sender), testutil.WalletBalance(t, f.pool, f.receiver)

	// the same total through entirely different wallets is still "already posted", and changes nothing
	err := postKind(t, f.pool, txn, ledger.KindForward, f.reverse(102))
	if !errors.Is(err, ledger.ErrAlreadyPosted) {
		t.Fatalf("same total, other wallets: err = %v, want ErrAlreadyPosted", err)
	}
	if testutil.WalletBalance(t, f.pool, f.sender) != senderAfter || testutil.WalletBalance(t, f.pool, f.receiver) != receiverAfter {
		t.Fatal("a recognised replay changed a balance")
	}

	err = postKind(t, f.pool, txn, ledger.KindForward, f.legs(40))
	if !errors.Is(err, ledger.ErrPostingConflict) {
		t.Fatalf("other total: err = %v, want ErrPostingConflict", err)
	}
	for _, part := range []string{"txn " + txn.String(), "kind forward", "recorded 102, now 40"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("conflict message %q does not contain %q", err.Error(), part)
		}
	}
}

// Not testable, recorded so nobody adds a test that cannot work:
//   - the Go-side sort of the wallet ids (uniqueSortedIDs) does not decide the lock order. The lock
//     statement says ORDER BY id and its plan is LockRows over Sort(id), whatever order the array
//     arrives in (checked with EXPLAIN on 2026-12-05), so reversing the Go sort changes nothing a
//     test can see. The lock order is the SQL's job (E03, covered by funding_deadlock and
//     TestEdge_E03_CrossTransferNoDeadlock). Removing the Go sort is safe; reversing the SQL is not.
//   - the guard total is the sum of the DEBIT legs, but ValidateLegs has already proved that the
//     credit legs sum to the same number, so summing the credits instead gives the same value.
//
// The order of the steps, observed from inside the caller's transaction (before it is rolled back).
func TestPostContract_OrderOfSteps(t *testing.T) {
	ctx := context.Background()

	t.Run("legs are validated before any database access", func(t *testing.T) {
		f := newFixture(t)
		txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
		// unbalanced AND naming a wallet that does not exist: the validation error wins
		err := postKind(t, f.pool, txn, ledger.KindForward, []ledger.Leg{debit(f.sender, 100), credit(uuid.New(), 99)})
		if !errors.Is(err, ledger.ErrUnbalanced) {
			t.Fatalf("err = %v, want ErrUnbalanced", err)
		}
	})

	t.Run("an unknown wallet is reported before the guard is claimed", func(t *testing.T) {
		f := newFixture(t)
		txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		err = ledger.Post(ctx, tx, txn, ledger.KindForward, []ledger.Leg{debit(f.sender, 100), credit(uuid.New(), 100)})
		if !errors.Is(err, ledger.ErrWalletNotFound) {
			t.Fatalf("err = %v, want ErrWalletNotFound", err)
		}
		if n := guardRows(t, tx, txn); n != 0 {
			t.Fatalf("%d guard row(s) inside the transaction, want 0: the guard is claimed after the wallets are locked", n)
		}
	})

	t.Run("the guard is claimed before the overdraft check", func(t *testing.T) {
		f := newFixture(t)
		txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 5_000)
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		err = ledger.Post(ctx, tx, txn, ledger.KindForward, f.legs(5_000))
		if !errors.Is(err, ledger.ErrInsufficientBalance) {
			t.Fatalf("err = %v, want ErrInsufficientBalance", err)
		}
		if n := guardRows(t, tx, txn); n != 1 {
			t.Fatalf("%d guard row(s) inside the transaction, want 1: the guard is claimed before the overdraft check", n)
		}
		if got := entriesOf(t, tx, txn); len(got) != 0 {
			t.Fatalf("%d entries written before the overdraft check refused the posting", len(got))
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if n := guardRows(t, f.pool, txn); n != 0 {
			t.Fatalf("%d guard row(s) after the rollback, want 0", n)
		}
	})
}

// Post never commits or rolls back: the caller's transaction decides.
func TestPostContract_PostNeverCommitsOrRollsBack(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := ledger.Post(ctx, tx, txn, ledger.KindForward, f.legs(100)); err != nil {
		t.Fatal(err)
	}
	if got := entriesOf(t, tx, txn); len(got) != 2 {
		t.Fatalf("%d entries visible inside the transaction, want 2", len(got))
	}
	if n := entryCount(t, f.pool, txn); n != 0 {
		t.Fatalf("%d entries visible from another connection before the commit, want 0", n)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := entryCount(t, f.pool, txn); n != 0 {
		t.Fatalf("%d entries after the rollback, want 0", n)
	}
	if got := testutil.WalletBalance(t, f.pool, f.sender); got != 1_000 {
		t.Fatalf("sender balance = %d after the rollback, want 1000", got)
	}
	if n := guardRows(t, f.pool, txn); n != 0 {
		t.Fatalf("%d guard row(s) after the rollback, want 0", n)
	}
}

// BUG-0028 (was a recorded FINDING): legs whose int64 sums wrap used to pass ValidateLegs and fail at the
// database (ledger_postings.total_amount must be positive) with a raw constraint error. ValidateLegs now
// refuses them first with ErrInvalidLeg; the posting changes nothing either way.
func TestPostContract_WrappedSumsAreRefusedByValidateLegsBeforeAnythingIsWritten(t *testing.T) {
	f := newFixture(t)
	_, c := testutil.NewUserWithWallet(t, f.pool)
	_, d := testutil.NewUserWithWallet(t, f.pool)
	txn := insertTxn(t, f.pool, f.user, f.sender, f.receiver, 100)
	const max = int64(1<<63 - 1)

	err := postKind(t, f.pool, txn, ledger.KindForward, []ledger.Leg{
		debit(f.sender, max), debit(f.receiver, max), credit(c, max), credit(d, max),
	})
	if !errors.Is(err, ledger.ErrInvalidLeg) {
		t.Fatalf("err = %v, want ledger.ErrInvalidLeg (a leg sum that overflows int64)", err)
	}
	if got := testutil.WalletBalance(t, f.pool, f.sender); got != 1_000 {
		t.Fatalf("sender balance = %d, want 1000", got)
	}
	if n := guardRows(t, f.pool, txn); n != 0 {
		t.Fatalf("%d guard row(s) after the refusal, want 0 (nothing was claimed)", n)
	}
	if n := entryCount(t, f.pool, txn); n != 0 {
		t.Fatalf("%d entries left behind, want 0", n)
	}
}
