// Package contract holds the HTTP contract snapshot (refactor plan, phase 1, test T-10/T-4).
//
// It runs the real router against a SCRATCH database created for this package only: every
// migration applied, nothing else in it, so list endpoints and counters are deterministic
// and no other test's leftovers leak into a snapshot. The scratch database is dropped when
// the package finishes. See probe_test.go for what is recorded and how to refresh it.
package contract

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestMain(m *testing.M) { os.Exit(runMain(m)) }

func runMain(m *testing.M) int {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		return m.Run() // the tests skip themselves through testutil.PoolFromEnv
	}
	scratch, drop, err := scratchDatabase(context.Background(), base)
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

// scratchDatabase creates a new database next to the one in base, applies every *.up.sql
// migration in order and returns its URL plus a function that drops it again.
func scratchDatabase(ctx context.Context, base string) (string, func(), error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", nil, fmt.Errorf("parse TEST_DATABASE_URL: %w", err)
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", nil, err
	}
	name := "contract_" + hex.EncodeToString(rnd[:])

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		return "", nil, fmt.Errorf("connect to create the scratch database: %w", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		_ = admin.Close(ctx)
		return "", nil, fmt.Errorf("create scratch database (needs CREATEDB): %w", err)
	}
	_ = admin.Close(ctx)

	drop := func() {
		c, err := pgx.Connect(ctx, base)
		if err != nil {
			fmt.Fprintf(os.Stderr, "contract: cannot drop scratch database %s: %v\n", name, err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			fmt.Fprintf(os.Stderr, "contract: drop scratch database %s: %v\n", name, err)
		}
	}

	u.Path = "/" + name
	scratch := u.String()
	conn, err := pgx.Connect(ctx, scratch)
	if err != nil {
		drop()
		return "", nil, fmt.Errorf("connect to the scratch database: %w", err)
	}
	defer conn.Close(ctx)

	files, err := filepath.Glob(filepath.Join("..", "..", "..", "db", "migrations", "*.up.sql"))
	if err != nil || len(files) == 0 {
		drop()
		return "", nil, fmt.Errorf("no migrations found (err=%v)", err)
	}
	sort.Strings(files) // zero-padded version prefix, so lexical order is migration order
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			drop()
			return "", nil, err
		}
		if _, err := conn.Exec(ctx, string(b)); err != nil {
			drop()
			return "", nil, fmt.Errorf("apply %s: %w", filepath.Base(f), err)
		}
	}
	return scratch, drop, nil
}
