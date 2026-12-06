package testutil

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Ledger invariants (refactor plan, phase 1: "ledger invariant sweep").
//
// These hold for ANY database the code has written to, whatever tests ran before. They are
// the cheapest net under every money refactor: a change that moves, drops or double-writes a
// ledger entry breaks at least one of them even if no test asserts that particular amount.
//
//	L1  every transaction's debits equal its credits (double entry, C-02)
//	L2  every wallet's balance equals the sum of its ledger entries
//	L3  every completed engine transaction (workflow_name set) has ledger entries
//	L4  every transaction with ledger entries has a ledger_postings row (ADR-0010)
//	L5  per transaction, the ledger_postings total equals the sum of its debit entries
//	L6  every wallet's balance equals the balance_after of its newest entry
//
// L3 is limited to transactions that went through the engine: tests also insert bare
// "completed" rows by hand (no workflow, no entries) and those are not violations.

// Querier is what the checks need; *pgxpool.Pool, *pgx.Conn and pgx.Tx all satisfy it.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type ledgerCheck struct {
	id    string
	what  string
	inner string // SELECT returning one text column "id" per offending row
}

var ledgerChecks = []ledgerCheck{
	{"L1", "transactions whose debits differ from their credits",
		`SELECT transaction_id::text AS id FROM ledger_entries GROUP BY transaction_id
		 HAVING SUM(CASE direction WHEN 'debit' THEN amount ELSE 0 END) <> SUM(CASE direction WHEN 'credit' THEN amount ELSE 0 END)`},
	{"L2", "wallets whose balance differs from the sum of their ledger entries",
		`SELECT w.id::text AS id FROM wallets w
		 WHERE w.balance <> COALESCE((SELECT SUM(CASE le.direction WHEN 'credit' THEN le.amount ELSE -le.amount END)
		                               FROM ledger_entries le WHERE le.wallet_id = w.id), 0)`},
	{"L3", "completed engine transactions without any ledger entry",
		`SELECT t.id::text AS id FROM transactions t
		 WHERE t.status = 'completed' AND COALESCE(t.workflow_name, '') <> ''
		   AND NOT EXISTS (SELECT 1 FROM ledger_entries le WHERE le.transaction_id = t.id)`},
	{"L4", "transactions with ledger entries but no ledger_postings row",
		`SELECT e.transaction_id::text AS id FROM (SELECT DISTINCT transaction_id FROM ledger_entries) e
		 WHERE NOT EXISTS (SELECT 1 FROM ledger_postings p WHERE p.transaction_id = e.transaction_id)`},
	{"L5", "transactions whose ledger_postings total differs from the sum of their debit entries",
		`SELECT x.transaction_id::text AS id
		 FROM (SELECT e.transaction_id, SUM(CASE WHEN e.direction = 'debit' THEN e.amount ELSE 0 END) AS d
		       FROM ledger_entries e GROUP BY e.transaction_id) x
		 WHERE x.d <> COALESCE((SELECT SUM(p.total_amount) FROM ledger_postings p WHERE p.transaction_id = x.transaction_id), 0)`},
	{"L6", "wallets whose balance differs from the balance_after of their newest entry",
		`SELECT w.id::text AS id FROM wallets w
		 JOIN LATERAL (SELECT le.balance_after FROM ledger_entries le WHERE le.wallet_id = w.id ORDER BY le.id DESC LIMIT 1) l ON true
		 WHERE l.balance_after <> w.balance`},
}

// runLedgerCheck returns how many rows violate c and up to three example ids.
func runLedgerCheck(ctx context.Context, q Querier, c ledgerCheck) (int64, string, error) {
	var n int64
	var sample string
	err := q.QueryRow(ctx, `SELECT count(*), COALESCE(string_agg(id, ', ') FILTER (WHERE rn <= 3), '')
		FROM (SELECT id, row_number() OVER () AS rn FROM (`+c.inner+`) bad) numbered`).Scan(&n, &sample)
	if err != nil {
		return 0, "", fmt.Errorf("ledger check %s: %w", c.id, err)
	}
	return n, sample, nil
}

// LedgerViolationCounts returns, per check id (L1..L6), how many rows violate it.
func LedgerViolationCounts(ctx context.Context, q Querier) (map[string]int64, error) {
	counts := make(map[string]int64, len(ledgerChecks))
	for _, c := range ledgerChecks {
		n, _, err := runLedgerCheck(ctx, q, c)
		if err != nil {
			return nil, err
		}
		counts[c.id] = n
	}
	return counts, nil
}

// LedgerViolations runs every check on q and returns one line per violated invariant
// (empty means the ledger is consistent). The checks are separate statements, so pass a
// Querier that reads one snapshot (see CheckLedger) when other writers may be active.
func LedgerViolations(ctx context.Context, q Querier) ([]string, error) {
	var out []string
	for _, c := range ledgerChecks {
		n, sample, err := runLedgerCheck(ctx, q, c)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			out = append(out, fmt.Sprintf("%s: %d %s (first ids: %s)", c.id, n, c.what, sample))
		}
	}
	return out, nil
}

// CheckLedger runs LedgerViolations inside one read-only REPEATABLE READ transaction, so all
// six checks see the same snapshot and a commit that lands between two of them cannot cause
// a false report.
func CheckLedger(ctx context.Context, conn *pgx.Conn) ([]string, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return LedgerViolations(ctx, tx)
}

// sweepLedger is the end-of-package check used by RunSerialized. It returns a printable
// message when the ledger is inconsistent, or "" when it is fine.
func sweepLedger(ctx context.Context, url string) string {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return fmt.Sprintf("testutil: ledger sweep could not connect: %v\n", err)
	}
	defer conn.Close(ctx)
	bad, err := CheckLedger(ctx, conn)
	if err != nil {
		return fmt.Sprintf("testutil: ledger sweep failed: %v\n", err)
	}
	if len(bad) == 0 {
		return ""
	}
	var msg strings.Builder
	msg.WriteString("testutil: LEDGER INVARIANT VIOLATED after the tests of this package:\n")
	for _, line := range bad {
		fmt.Fprintf(&msg, "  %s\n", line)
	}
	return msg.String()
}

func reportSweep(msg string) { fmt.Fprint(os.Stderr, msg) }
