package money

// State table of a money request (docs/domain/money-requests.md section 4). A request is created
// `pending`; Pay, Decline, Cancel and the expiry sweeper each move it to exactly one terminal state
// (`paid`, `declined`, `canceled`, `expired`), and nothing moves it again. This pins, for every
// terminal state, what each of the four actions answers, and that the actor check comes BEFORE the
// state check (a wrong actor is told "forbidden" even on a request that is already final).
//
// Each state is reached through the real service calls, never by editing the status column.

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/moneyrequest"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

type finalRequest struct {
	e         *testkit.Env
	id        uuid.UUID
	requester uuid.UUID
	payer     uuid.UUID
	outsider  uuid.UUID
}

// newFinalRequest creates a request and drives it to the named terminal state.
func newFinalRequest(t *testing.T, state string) finalRequest {
	t.Helper()
	ctx := context.Background()
	e := testkit.NewEnv(t, "")
	requesterID, _, _ := e.UserWithMoney(t, 0)
	payerID, _, payerPhone := e.UserWithMoney(t, 2_000)
	outsiderID, _, _ := e.UserWithMoney(t, 0)
	req, err := e.Msvc.Create(ctx, requesterID, payerPhone, 400, "state table", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	switch state {
	case "paid":
		if _, err := e.Msvc.Pay(ctx, payerID, req.ID, uuid.NewString()); err != nil {
			t.Fatalf("pay: %v", err)
		}
		e.Drain(t)
	case "declined":
		if err := e.Msvc.Decline(ctx, payerID, req.ID); err != nil {
			t.Fatalf("decline: %v", err)
		}
	case "canceled":
		if err := e.Msvc.Cancel(ctx, requesterID, req.ID); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	case "expired":
		if _, err := e.Pool.Exec(ctx, `UPDATE money_requests SET expires_at = now() - interval '1 minute' WHERE id=$1`, req.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Msvc.ExpireDue(ctx); err != nil {
			t.Fatalf("sweep: %v", err)
		}
	default:
		t.Fatalf("unknown state %q", state)
	}
	if got := statusOf(t, e, req.ID); got != state {
		t.Fatalf("request status = %s, want %s", got, state)
	}
	return finalRequest{e: e, id: req.ID, requester: requesterID, payer: payerID, outsider: outsiderID}
}

func statusOf(t *testing.T, e *testkit.Env, id uuid.UUID) string {
	t.Helper()
	var s string
	if err := e.Pool.QueryRow(context.Background(), `SELECT status::text FROM money_requests WHERE id=$1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMoneyRequestStateTable_NothingMovesAFinalRequest(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{"paid", "declined", "canceled", "expired"} {
		t.Run(state, func(t *testing.T) {
			f := newFinalRequest(t, state)
			svc := f.e.Msvc

			// the right actor on a final request: not payable
			if err := svc.Decline(ctx, f.payer, f.id); !testkit.ErrIs(err, moneyrequest.ErrNotPayable) {
				t.Errorf("payer Decline on %s: err = %v, want ErrNotPayable", state, err)
			}
			if err := svc.Cancel(ctx, f.requester, f.id); !testkit.ErrIs(err, moneyrequest.ErrNotPayable) {
				t.Errorf("requester Cancel on %s: err = %v, want ErrNotPayable", state, err)
			}
			if _, err := svc.Remind(ctx, f.id, f.requester); !testkit.ErrIs(err, moneyrequest.ErrNotPayable) {
				t.Errorf("requester Remind on %s: err = %v, want ErrNotPayable", state, err)
			}
			if _, err := svc.Pay(ctx, f.payer, f.id, uuid.NewString()); !testkit.ErrIs(err, moneyrequest.ErrNotPayable) {
				t.Errorf("payer Pay on %s: err = %v, want ErrNotPayable", state, err)
			}

			// the wrong actor on a final request: the actor check wins over the state check
			if err := svc.Decline(ctx, f.requester, f.id); !testkit.ErrIs(err, moneyrequest.ErrForbidden) {
				t.Errorf("requester Decline on %s: err = %v, want ErrForbidden", state, err)
			}
			if err := svc.Cancel(ctx, f.payer, f.id); !testkit.ErrIs(err, moneyrequest.ErrForbidden) {
				t.Errorf("payer Cancel on %s: err = %v, want ErrForbidden", state, err)
			}
			if _, err := svc.Remind(ctx, f.id, f.payer); !testkit.ErrIs(err, moneyrequest.ErrForbidden) {
				t.Errorf("payer Remind on %s: err = %v, want ErrForbidden", state, err)
			}
			if _, err := svc.Pay(ctx, f.outsider, f.id, uuid.NewString()); !testkit.ErrIs(err, moneyrequest.ErrForbidden) {
				t.Errorf("outsider Pay on %s: err = %v, want ErrForbidden", state, err)
			}

			// an unknown id is answered the same whatever the state of other requests
			if err := svc.Decline(ctx, f.payer, uuid.New()); !testkit.ErrIs(err, moneyrequest.ErrRequestNotFound) {
				t.Errorf("Decline of an unknown id: err = %v, want ErrRequestNotFound", err)
			}

			// none of the above moved it
			if got := statusOf(t, f.e, f.id); got != state {
				t.Errorf("status after the refused actions = %s, want %s", got, state)
			}
		})
	}
}

// The sweeper only expires PENDING requests: a final one stays as it is.
func TestMoneyRequestStateTable_TheSweeperLeavesFinalRequestsAlone(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{"paid", "declined", "canceled"} {
		t.Run(state, func(t *testing.T) {
			f := newFinalRequest(t, state)
			if _, err := f.e.Pool.Exec(ctx, `UPDATE money_requests SET expires_at = now() - interval '1 hour' WHERE id=$1`, f.id); err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.Msvc.ExpireDue(ctx); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if got := statusOf(t, f.e, f.id); got != state {
				t.Fatalf("status after the sweeper = %s, want %s", got, state)
			}
		})
	}
}
