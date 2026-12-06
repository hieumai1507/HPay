package testkit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"

	"github.com/jackc/pgx/v5"
)

// ScratchDatabase creates a new, empty database next to the one in baseURL, applies every
// *.up.sql file of migrationsDir in version order, and returns its URL together with a
// function that drops it again. A test package that must not see (or leave) other tests' rows
// calls it from TestMain and points TEST_DATABASE_URL at the result.
//
// prefix becomes the start of the database name ("<prefix>_<random>"). The role in baseURL
// needs CREATEDB.
func ScratchDatabase(ctx context.Context, baseURL, prefix, migrationsDir string) (string, func(), error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", nil, fmt.Errorf("parse database url: %w", err)
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", nil, err
	}
	name := prefix + "_" + hex.EncodeToString(rnd[:])

	admin, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		return "", nil, fmt.Errorf("connect to create the scratch database: %w", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		_ = admin.Close(ctx)
		return "", nil, fmt.Errorf("create scratch database (needs CREATEDB): %w", err)
	}
	_ = admin.Close(ctx)

	drop := func() {
		c, err := pgx.Connect(ctx, baseURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "testkit: cannot drop scratch database %s: %v\n", name, err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			fmt.Fprintf(os.Stderr, "testkit: drop scratch database %s: %v\n", name, err)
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

	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.up.sql"))
	if err != nil || len(files) == 0 {
		drop()
		return "", nil, fmt.Errorf("no migrations found in %s (err=%v)", migrationsDir, err)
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
