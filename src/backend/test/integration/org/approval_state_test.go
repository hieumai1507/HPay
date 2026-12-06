package org

// State table of an org approval request (docs/domain/approval-maker-checker.md section 4). A request
// is `pending` until a checker approves or rejects it, the maker cancels it, or the sweeper expires it;
// each of those is final. This pins, for every final state, what a checker's Decide, the maker's Cancel,
// an outsider's Cancel and the sweeper do, and that none of them moves the request again.
//
// Equivalent mutant, on purpose: deleting the status check in Cancel changes nothing a caller can see,
// because finalize's guarded UPDATE (FinalizeApprovalRequest, pending -> final only) refuses the second
// finalization with the same ErrAlreadyFinalized. The check in Cancel is the first of two layers.
//
// Each state is reached through the real service calls, never by editing the status column (except the
// deadline, which has to be moved back to make the request overdue).

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/approval"
)

func newFinalApproval(t *testing.T, state string) *pendingRequest {
	t.Helper()
	ctx := context.Background()
	p := newPendingRequest(t, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
	switch state {
	case "approved", "rejected":
		if _, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, state == "approved"); err != nil {
			t.Fatalf("decide: %v", err)
		}
	case "cancelled":
		if err := p.e.Asvc.Cancel(ctx, p.f.MakerID, p.reqID); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	case "expired":
		if _, err := p.e.Pool.Exec(ctx, `UPDATE approval_requests SET expires_at = now() - interval '1 hour' WHERE id=$1`, p.reqID); err != nil {
			t.Fatal(err)
		}
		if n, err := p.e.Asvc.ExpireDue(ctx); err != nil || n < 1 {
			t.Fatalf("sweep: n=%d err=%v", n, err)
		}
	default:
		t.Fatalf("unknown state %q", state)
	}
	p.e.Drain(t)
	if got := p.row(t); got.Status != state || !got.Final {
		t.Fatalf("request = %+v, want a final %s", got, state)
	}
	return p
}

func TestApprovalStateTable_NothingMovesAFinalRequest(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{"approved", "rejected", "cancelled", "expired"} {
		t.Run(state, func(t *testing.T) {
			p := newFinalApproval(t, state)
			before := p.row(t)
			actionsBefore := p.actions(t)

			// a checker: the request is already final (this beats membership, level and everything else)
			if _, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, true); !errors.Is(err, approval.ErrAlreadyFinalized) {
				t.Errorf("checker Decide on %s: err = %v, want ErrAlreadyFinalized", state, err)
			}
			// the maker: already final
			if err := p.e.Asvc.Cancel(ctx, p.f.MakerID, p.reqID); !errors.Is(err, approval.ErrAlreadyFinalized) {
				t.Errorf("maker Cancel on %s: err = %v, want ErrAlreadyFinalized", state, err)
			}
			// somebody else: not found, so the request's existence is not revealed
			outsider, _, _ := p.e.UserWithMoney(t, 0)
			if err := p.e.Asvc.Cancel(ctx, outsider, p.reqID); !errors.Is(err, approval.ErrNotFound) {
				t.Errorf("outsider Cancel on %s: err = %v, want ErrNotFound", state, err)
			}
			// an unknown id
			if err := p.e.Asvc.Cancel(ctx, p.f.MakerID, uuid.New()); !errors.Is(err, approval.ErrNotFound) {
				t.Errorf("Cancel of an unknown id: err = %v, want ErrNotFound", err)
			}

			if after := p.row(t); after != before || p.actions(t) != actionsBefore {
				t.Errorf("the refused actions changed the request: %+v -> %+v, actions %d -> %d", before, after, actionsBefore, p.actions(t))
			}
			// the sweeper only takes pending requests, even an overdue final one
			if _, err := p.e.Pool.Exec(ctx, `UPDATE approval_requests SET expires_at = now() - interval '2 hours' WHERE id=$1`, p.reqID); err != nil {
				t.Fatal(err)
			}
			if _, err := p.e.Asvc.ExpireDue(ctx); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if got := p.row(t).Status; got != state {
				t.Errorf("status after the sweeper = %s, want %s", got, state)
			}
		})
	}
}

// A final request writes exactly one audit row for the action that finalized it, and the refused
// actions above write none.
func TestApprovalStateTable_OneAuditRowPerFinalizingAction(t *testing.T) {
	ctx := context.Background()
	p := newFinalApproval(t, "cancelled")
	if n, actor, _ := p.audit(t, "approval.cancel"); n != 1 || actor != "user" {
		t.Fatalf("approval.cancel audit rows = %d (actor %q), want 1 by a user", n, actor)
	}
	_ = p.e.Asvc.Cancel(ctx, p.f.MakerID, p.reqID) // refused: already final
	if n, _, _ := p.audit(t, "approval.cancel"); n != 1 {
		t.Fatalf("a refused Cancel wrote an audit row: %d rows, want 1", n)
	}

	q := newFinalApproval(t, "expired")
	if n, actor, _ := q.audit(t, "approval.expire"); n != 1 || actor != "system" {
		t.Fatalf("approval.expire audit rows = %d (actor %q), want 1 by the system", n, actor)
	}
}
