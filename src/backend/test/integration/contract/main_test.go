// Package contract holds the HTTP contract snapshot (refactor plan, phase 1, test T-10/T-4).
//
// It runs the real router against a SCRATCH database created for this package only: every
// migration applied, nothing else in it, so list endpoints and counters are deterministic
// and no other test's leftovers leak into a snapshot. The scratch database is dropped when
// the package finishes. See probe_test.go for what is recorded and how to refresh it.
package contract

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/hieumai1507/hpay-backend/test/testkit"
)

func TestMain(m *testing.M) { os.Exit(runMain(m)) }

func runMain(m *testing.M) int {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		return m.Run() // the tests skip themselves through testutil.PoolFromEnv
	}
	scratch, drop, err := testkit.ScratchDatabase(context.Background(), base, "contract",
		filepath.Join("..", "..", "..", "db", "migrations"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "contract: %v\n", err)
		return 1
	}
	defer drop()
	if err := os.Setenv("TEST_DATABASE_URL", scratch); err != nil {
		fmt.Fprintf(os.Stderr, "contract: %v\n", err)
		return 1
	}
	return m.Run()
}
