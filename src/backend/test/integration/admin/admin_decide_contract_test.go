package admin

// Characterization of approval.AdminDecide before its block shared with Decide is extracted
// (refactor plan, step C1; report 05 section 5 item 2). The admin path has NO one-time code, refuses
// org transactions, forbids self approval and writes an audit row with actor_type "admin" and the
// caller's free-text reason. The existing reversal tests cover the approve path and self approval;
// these pin the ORDER of the refusals and the state each outcome leaves.
//
// Order in AdminDecide: lock the request row, then org-transaction subject (answered as "not found"),
// then not pending, then expired, then self approval, then record the action, evaluate, finalize.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/approval"
	"github.com/hieumai1507/hpay-backend/internal/reversal"
	"github.com/hieumai1507/hpay-backend/internal/testutil"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

type reversalRequest struct {
	e      *testkit.Env
	reqID  uuid.UUID
	ref    string
	maker  uuid.UUID
	second uuid.UUID
}

func newReversalRequest(t *testing.T) *reversalRequest {
	t.Helper()
	e := testkit.NewEnv(t, "")
	ctx := context.Background()
	senderID, senderWallet, _ := e.UserWithMoney(t, 0)
	testkit.Fund(t, e.Pool, senderID, senderWallet, 12_000)
	_, _, receiverPhone := e.UserWithMoney(t, 0)
	testkit.AgeUserTransactions(t, e, senderID, "1 hour")
	res, err := e.Svc.Transfer(ctx, senderID, receiverPhone, 4_000, "admin decide contract", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	e.Drain(t)
	maker := e.SeedAdminID(t)
	cr, err := e.Revsvc.CreateRequest(ctx, maker, res.RefCode, "contract")
	if err != nil {
		t.Fatalf("create reversal: %v", err)
	}
	return &reversalRequest{e: e, reqID: cr.RequestID, ref: res.RefCode, maker: maker, second: e.SeedAdmin2ID(t)}
}

func (r *reversalRequest) status(t *testing.T) string {
	t.Helper()
	return r.e.ApprovalStatus(t, r.reqID)
}

func (r *reversalRequest) actions(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.e.Pool.QueryRow(context.Background(), `SELECT count(*) FROM approval_actions WHERE request_id=$1`, r.reqID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *reversalRequest) audit(t *testing.T, action string) (count int, actorType, reason string) {
	t.Helper()
	rows, err := r.e.Pool.Query(context.Background(),
		`SELECT actor_type, coalesce(reason,'') FROM audit_logs WHERE action=$1 AND resource LIKE '%approval_request '||$2::text||'%'`, action, r.reqID.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		count++
		if err := rows.Scan(&actorType, &reason); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func TestAdminDecide_RefusalOrder(t *testing.T) {
	ctx := context.Background()

	t.Run("an unknown request id", func(t *testing.T) {
		r := newReversalRequest(t)
		if _, err := r.e.Asvc.AdminDecide(ctx, r.second, uuid.New(), true, "x"); !errors.Is(err, approval.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("an org transaction request is answered as not found, for any admin", func(t *testing.T) {
		e := testkit.NewEnv(t, "")
		f := testkit.NewOrgFixture(t, e, 8_000, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
		res, err := e.Osvc.CreateDisbursement(ctx, f.MakerID, f.OrgID, f.ReceiverPhone, 4_000, "", uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		e.Drain(t)
		reqID := testkit.ApprovalRequestFor(t, e, res.RefCode)
		if _, err := e.Asvc.AdminDecide(ctx, e.SeedAdminID(t), reqID, true, "x"); !errors.Is(err, approval.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound (an admin must not learn an org request exists)", err)
		}
		if got := e.ApprovalStatus(t, reqID); got != "pending" {
			t.Fatalf("org request status = %s, want pending", got)
		}
	})

	t.Run("a finalized request beats self approval", func(t *testing.T) {
		r := newReversalRequest(t)
		if _, err := r.e.Asvc.AdminDecide(ctx, r.second, r.reqID, false, "no"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.e.Asvc.AdminDecide(ctx, r.maker, r.reqID, true, "self"); !errors.Is(err, approval.ErrAlreadyFinalized) {
			t.Fatalf("err = %v, want ErrAlreadyFinalized (not ErrSelfApproval)", err)
		}
	})

	t.Run("an expired request beats self approval", func(t *testing.T) {
		r := newReversalRequest(t)
		if _, err := r.e.Pool.Exec(ctx, `UPDATE approval_requests SET expires_at = now() - interval '1 hour' WHERE id=$1`, r.reqID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.e.Asvc.AdminDecide(ctx, r.maker, r.reqID, true, "self"); !errors.Is(err, approval.ErrExpired) {
			t.Fatalf("err = %v, want ErrExpired (not ErrSelfApproval)", err)
		}
		if _, err := r.e.Asvc.AdminDecide(ctx, r.second, r.reqID, true, "late"); !errors.Is(err, approval.ErrExpired) {
			t.Fatalf("err = %v, want ErrExpired", err)
		}
	})

	t.Run("self approval is refused and records nothing", func(t *testing.T) {
		r := newReversalRequest(t)
		if _, err := r.e.Asvc.AdminDecide(ctx, r.maker, r.reqID, true, "self"); !errors.Is(err, approval.ErrSelfApproval) {
			t.Fatalf("err = %v, want ErrSelfApproval", err)
		}
		if r.status(t) != "pending" || r.actions(t) != 0 {
			t.Fatalf("a refusal changed state: %s, %d actions", r.status(t), r.actions(t))
		}
		if n, _, _ := r.audit(t, "approval.approve"); n != 0 {
			t.Fatalf("%d approve audit rows after a refusal, want 0", n)
		}
	})
}

// The policy snapshot frozen at creation is the only thing the decision is evaluated against. One that
// cannot be read must stop the decision (fail closed): nothing is recorded, nothing is finalized. If the
// parse error were ignored, the request would be evaluated against an EMPTY policy instead.
func TestAdminDecide_ACorruptPolicySnapshotStopsTheDecision(t *testing.T) {
	ctx := context.Background()
	r := newReversalRequest(t)
	// valid jsonb, wrong shape: an array cannot be read as a PolicySnapshot object
	if _, err := r.e.Pool.Exec(ctx, `UPDATE approval_requests SET policy_snapshot = '[]'::jsonb WHERE id=$1`, r.reqID); err != nil {
		t.Fatal(err)
	}
	_, err := r.e.Asvc.AdminDecide(ctx, r.second, r.reqID, true, "go")
	if err == nil || !strings.Contains(err.Error(), "policy snapshot corrupt") {
		t.Fatalf("err = %v, want a 'policy snapshot corrupt' error", err)
	}
	if r.status(t) != "pending" || r.actions(t) != 0 {
		t.Fatalf("a failed decision changed state: %s, %d actions", r.status(t), r.actions(t))
	}
}

func TestAdminDecide_OutcomesAndAuditRow(t *testing.T) {
	ctx := context.Background()

	t.Run("approve finalizes, runs the reversal and writes the admin audit row with the free-text reason", func(t *testing.T) {
		r := newReversalRequest(t)
		res, err := r.e.Asvc.AdminDecide(ctx, r.second, r.reqID, true, "checked with the customer")
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "approved" || res.CurrentLevel != 0 {
			t.Fatalf("result = %+v, want approved", res)
		}
		if r.status(t) != "approved" {
			t.Fatalf("status = %s, want approved", r.status(t))
		}
		if got := r.e.TxnStatus(t, r.ref); got != "reversed" {
			t.Fatalf("original transaction = %s, want reversed (the executor ran inside the decision)", got)
		}
		n, actor, reason := r.audit(t, "approval.approve")
		if n != 1 || actor != "admin" || reason != "checked with the customer" {
			t.Fatalf("audit = (%d, %q, %q), want (1, admin, the free text)", n, actor, reason)
		}
	})

	t.Run("reject is final, leaves the original transaction alone and keeps an empty reason NULL", func(t *testing.T) {
		r := newReversalRequest(t)
		res, err := r.e.Asvc.AdminDecide(ctx, r.second, r.reqID, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "rejected" || r.status(t) != "rejected" {
			t.Fatalf("result = %+v, status = %s, want rejected", res, r.status(t))
		}
		if got := r.e.TxnStatus(t, r.ref); got != "completed" {
			t.Fatalf("original transaction = %s, want completed", got)
		}
		var reasonIsNull bool
		if err := r.e.Pool.QueryRow(ctx, `SELECT reason IS NULL FROM audit_logs WHERE action='approval.reject' AND resource LIKE '%approval_request '||$1::text||'%'`, r.reqID.String()).Scan(&reasonIsNull); err != nil {
			t.Fatal(err)
		}
		if !reasonIsNull {
			t.Fatal("an empty reason must be stored as NULL")
		}
		if n, actor, _ := r.audit(t, "approval.reject"); n != 1 || actor != "admin" {
			t.Fatalf("audit = (%d, %q), want (1, admin)", n, actor)
		}
	})

	t.Run("a second decision on a finalized request", func(t *testing.T) {
		r := newReversalRequest(t)
		if _, err := r.e.Asvc.AdminDecide(ctx, r.second, r.reqID, true, "ok"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.e.Asvc.AdminDecide(ctx, r.second, r.reqID, true, "again"); !errors.Is(err, approval.ErrAlreadyFinalized) {
			t.Fatalf("err = %v, want ErrAlreadyFinalized", err)
		}
		if r.actions(t) != 1 {
			t.Fatalf("%d actions, want 1", r.actions(t))
		}
	})
}

// A reversal that cannot be executed is parked, not failed: the approver's action row stays, the
// request becomes needs_manual and a separate audit row is written (ADR-0013).
func TestAdminDecide_AnUnexecutableReversalIsParkedKeepingTheAction(t *testing.T) {
	ctx := context.Background()
	e := testkit.NewEnv(t, "")
	senderID, senderWallet, _ := e.UserWithMoney(t, 0)
	testkit.Fund(t, e.Pool, senderID, senderWallet, 12_000)
	receiverID, receiverWallet, receiverPhone := e.UserWithMoney(t, 0)
	_, spendWallet, _ := e.UserWithMoney(t, 0)
	testkit.AgeUserTransactions(t, e, senderID, "1 hour")
	res, err := e.Svc.Transfer(ctx, senderID, receiverPhone, 4_000, "park", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	e.Drain(t)
	maker, second := e.SeedAdminID(t), e.SeedAdmin2ID(t)
	cr, err := e.Revsvc.CreateRequest(ctx, maker, res.RefCode, "park")
	if err != nil {
		t.Fatal(err)
	}
	// the receiver spends the money through the ledger (a real posting, so the books stay
	// consistent): the reversal can no longer claw it back
	if err := testkit.PostTransfer(ctx, e.Pool, receiverID, receiverWallet, spendWallet, testutil.WalletBalance(t, e.Pool, receiverWallet)); err != nil {
		t.Fatalf("receiver spends the money: %v", err)
	}
	dr, err := e.Asvc.AdminDecide(ctx, second, cr.RequestID, true, "try")
	if err != nil {
		t.Fatalf("AdminDecide: %v", err)
	}
	if dr.Status != "needs_manual" {
		t.Fatalf("result status = %q, want needs_manual", dr.Status)
	}
	if got := e.ApprovalStatus(t, cr.RequestID); got != "needs_manual" {
		t.Fatalf("stored status = %s, want needs_manual", got)
	}
	var actions int
	if err := e.Pool.QueryRow(ctx, `SELECT count(*) FROM approval_actions WHERE request_id=$1`, cr.RequestID).Scan(&actions); err != nil {
		t.Fatal(err)
	}
	if actions != 1 {
		t.Fatalf("%d action rows, want 1 (the approver's action survives the parking)", actions)
	}
	if got := e.TxnStatus(t, res.RefCode); got != "completed" {
		t.Fatalf("original transaction = %s, want completed (nothing was reversed)", got)
	}
	_ = reversal.ErrReversalPending
}
