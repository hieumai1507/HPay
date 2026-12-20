package auth

// BUG-0026: PUT /v1/me/pin ("set the first PIN") only checked the account password, so anyone holding the
// password (a phished one, a shared device with an open session) could REPLACE an existing PIN without knowing it.
// Replacing needs the current PIN (ChangePIN, same counter and lockout as a payment) or the one-time-code reset
// (ADR-0016). Setting is for a user with no PIN yet.

import (
	"context"
	"errors"
	"testing"
)

func TestSetPIN_RefusesWhenAPINAlreadyExistsAndKeepsTheOldOne(t *testing.T) {
	svc, uid, pw := newPinService(t)
	ctx := context.Background()
	if err := svc.SetPIN(ctx, uid, pw, "482915"); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := svc.pool.QueryRow(ctx, `SELECT pin_hash FROM users WHERE id=$1`, uid).Scan(&before); err != nil {
		t.Fatal(err)
	}

	// the right password and a valid new PIN, but a PIN already exists
	if err := svc.SetPIN(ctx, uid, pw, "135790"); !errors.Is(err, ErrPINAlreadySet) {
		t.Fatalf("SetPIN over an existing PIN: err = %v, want ErrPINAlreadySet", err)
	}
	var after string
	if err := svc.pool.QueryRow(ctx, `SELECT pin_hash FROM users WHERE id=$1`, uid).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("the stored PIN hash was replaced by a refused SetPIN")
	}
	if err := svc.VerifyPIN(ctx, uid, "482915"); err != nil {
		t.Fatalf("the original PIN must still work: %v", err)
	}
	if err := svc.VerifyPIN(ctx, uid, "135790"); !errors.Is(err, ErrPINIncorrect) {
		t.Fatalf("the attempted new PIN must not work: %v", err)
	}
}

// The refusal is audited and the audit row carries no PIN. A wrong password is still refused FIRST with the
// generic credentials error, so the already-set answer is only reachable with the correct password.
func TestSetPIN_AlreadySetIsAuditedAndOnlyAfterThePasswordIsRight(t *testing.T) {
	svc, uid, pw := newPinService(t)
	ctx := context.Background()
	if err := svc.SetPIN(ctx, uid, pw, "482915"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPIN(ctx, uid, "wrong-password", "135790"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password over an existing PIN: err = %v, want ErrInvalidCredentials (no oracle on PIN state)", err)
	}
	if err := svc.SetPIN(ctx, uid, pw, "135790"); !errors.Is(err, ErrPINAlreadySet) {
		t.Fatal(err)
	}
	var n int
	if err := svc.pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_logs WHERE actor_id=$1 AND action='pin.set_refused' AND coalesce(reason,'') LIKE '%already%'`, uid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d 'already set' audit rows, want 1", n)
	}
	var leaked int
	if err := svc.pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_logs WHERE actor_id=$1 AND (coalesce(reason,'') LIKE '%135790%' OR coalesce(reason,'') LIKE '%482915%')`, uid).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatal("a PIN appears in an audit row")
	}
}

// A user whose stored hash is empty counts as having no PIN, so the first set still works (same rule VerifyPIN uses).
func TestSetPIN_AnEmptyStoredHashCountsAsNoPIN(t *testing.T) {
	svc, uid, pw := newPinService(t)
	ctx := context.Background()
	if _, err := svc.pool.Exec(ctx, `UPDATE users SET pin_hash = '' WHERE id=$1`, uid); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPIN(ctx, uid, pw, "482915"); err != nil {
		t.Fatalf("first set after an empty hash: %v", err)
	}
	if err := svc.VerifyPIN(ctx, uid, "482915"); err != nil {
		t.Fatal(err)
	}
}

// Two concurrent first-sets must not both win: exactly one stores, the other is refused (the guard is in the UPDATE).
func TestSetPIN_ConcurrentFirstSetsHaveOneWinner(t *testing.T) {
	svc, uid, pw := newPinService(t)
	ctx := context.Background()
	pins := []string{"482915", "135790", "908172", "246813"}
	errs := make(chan error, len(pins))
	for _, p := range pins {
		go func() { errs <- svc.SetPIN(ctx, uid, pw, p) }()
	}
	ok, already := 0, 0
	for range pins {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, ErrPINAlreadySet):
			already++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || already != len(pins)-1 {
		t.Fatalf("%d succeeded and %d refused as already set, want exactly 1 and %d", ok, already, len(pins)-1)
	}
}
