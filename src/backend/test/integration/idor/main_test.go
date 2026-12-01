// Package idor is the object-level authorisation sweep (refactor plan, phase 1, "IDOR sweep").
//
// Two users, A and B, each own real resources. For every user route that takes an id, a
// reference or a body field naming a resource, user B asks for A's resource and the answer
// must be identical to asking for one that does not exist. This is the only systematic proof
// that an ownership predicate survives a refactor of the handlers or the services.
//
// It runs on a scratch database created for the package (see testkit.ScratchDatabase), so
// nothing it creates can leak into another package's fixtures.
package idor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/hieumai1507/hpay-backend/internal/testutil"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

func TestMain(m *testing.M) { os.Exit(runMain(m)) }

func runMain(m *testing.M) int {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		return m.Run() // the tests skip themselves through testutil.PoolFromEnv
	}
	scratch, drop, err := testkit.ScratchDatabase(context.Background(), base, "idor",
		filepath.Join("..", "..", "..", "db", "migrations"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "idor: %v\n", err)
		return 1
	}
	defer drop()
	if err := os.Setenv("TEST_DATABASE_URL", scratch); err != nil {
		fmt.Fprintf(os.Stderr, "idor: %v\n", err)
		return 1
	}
	// RunSerialized retires stale outbox rows and, after the tests, sweeps the ledger.
	return testutil.RunSerialized(m)
}
