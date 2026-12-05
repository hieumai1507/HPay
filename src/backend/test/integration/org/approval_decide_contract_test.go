package org

// Characterization of approval.Decide (the org checker path) before its block shared with AdminDecide
// is extracted (refactor plan, phase 1 and step C1; report 05 section 5 item 2). Existing tests cover
// the happy paths and a few errors; these pin the ORDER in which Decide refuses, the audit row it
// writes, and the exact state of the rows after each outcome.
//
// What Decide does, in order: verify the one-time code (outside the transaction), then lock the request
// row, then check eligibility (finalized, expired, membership, role, level, already acted), then record the
// action, evaluate the frozen snapshot, finalize or move to the next level, write the audit row, commit.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/approval"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

type pendingRequest struct {
	e     *testkit.Env
	f     *testkit.OrgFixture
	reqID uuid.UUID
	ref   string
}

func newPendingRequest(t *testing.T, checkerLevels []int, tiers []approval.Tier) *pendingRequest {
	t.Helper()
	e := testkit.NewEnv(t, "")
	f := testkit.NewOrgFixture(t, e, 40_000, checkerLevels, tiers)
	res, err := e.Osvc.CreateDisbursement(context.Background(), f.MakerID, f.OrgID, f.ReceiverPhone, 4_000, "decide contract", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	e.Drain(t)
	return &pendingRequest{e: e, f: f, reqID: testkit.ApprovalRequestFor(t, e, res.RefCode), ref: res.RefCode}
}

type reqRow struct {
	Status string
	Level  int16
	Final  bool // finalized_at is set
}

func (p *pendingRequest) row(t *testing.T) reqRow {
	t.Helper()
	var r reqRow
	if err := p.e.Pool.QueryRow(context.Background(),
		`SELECT status::text, current_level, finalized_at IS NOT NULL FROM approval_requests WHERE id=$1`, p.reqID).Scan(&r.Status, &r.Level, &r.Final); err != nil {
		t.Fatal(err)
	}
	return r
}

func (p *pendingRequest) actions(t *testing.T) int {
	t.Helper()
	var n int
	if err := p.e.Pool.QueryRow(context.Background(), `SELECT count(*) FROM approval_actions WHERE request_id=$1`, p.reqID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (p *pendingRequest) audit(t *testing.T, action string) (count int, actorType, reason string) {
	t.Helper()
	rows, err := p.e.Pool.Query(context.Background(),
		`SELECT actor_type, coalesce(reason,'') FROM audit_logs WHERE action=$1 AND resource='approval_request '||$2::text`, action, p.reqID.String())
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

var twoTiers = []approval.Tier{{Level: 1, RequiredApprovals: 1}, {Level: 2, RequiredApprovals: 1}}

// The code is checked before the request is even looked up, so a wrong code is the answer for a real
// request and for a missing one alike, and nothing is recorded.
func TestDecide_OTPIsCheckedBeforeTheRequestIsLoaded(t *testing.T) {
	p := newPendingRequest(t, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
	ctx := context.Background()

	_, realErr := p.e.Asvc.Decide(ctx, p.f.Checkers[0], p.reqID, true, "000000")
	_, missingErr := p.e.Asvc.Decide(ctx, p.f.Checkers[0], uuid.New(), true, "000000")
	if realErr == nil || missingErr == nil {
		t.Fatalf("a wrong code was accepted: real=%v missing=%v", realErr, missingErr)
	}
	if errors.Is(realErr, approval.ErrNotFound) || errors.Is(missingErr, approval.ErrNotFound) {
		t.Fatalf("the request was looked up before the code was checked: real=%v missing=%v", realErr, missingErr)
	}
	if realErr.Error() != missingErr.Error() {
		t.Fatalf("a real and a missing request answer differently: %q vs %q", realErr, missingErr)
	}
	if got := p.row(t); got.Status != "pending" || got.Level != 1 || got.Final || p.actions(t) != 0 {
		t.Fatalf("a refused decision changed state: %+v, %d actions", got, p.actions(t))
	}
}

// With a VALID code the next checks run in a fixed order. Each case is the first check to fail.
func TestDecide_EligibilityOrder(t *testing.T) {
	ctx := context.Background()

	t.Run("a non-member with a valid code is told the request does not exist", func(t *testing.T) {
		p := newPendingRequest(t, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
		outsider, _, _ := p.e.UserWithMoney(t, 0)
		if _, err := p.e.Decide(t, outsider, p.reqID, true); !errors.Is(err, approval.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("the maker is a member but not a checker", func(t *testing.T) {
		p := newPendingRequest(t, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
		if _, err := p.e.Decide(t, p.f.MakerID, p.reqID, true); !errors.Is(err, approval.ErrNotChecker) {
			t.Fatalf("err = %v, want ErrNotChecker", err)
		}
	})

	t.Run("a level-2 checker while the request is at level 1", func(t *testing.T) {
		p := newPendingRequest(t, []int{1, 2}, twoTiers)
		if _, err := p.e.Decide(t, p.f.Checkers[1], p.reqID, true); !errors.Is(err, approval.ErrWrongLevel) {
			t.Fatalf("err = %v, want ErrWrongLevel", err)
		}
	})

	t.Run("a checker who already acted", func(t *testing.T) {
		p := newPendingRequest(t, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 2}})
		if _, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, true); err != nil {
			t.Fatal(err)
		}
		if _, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, true); !errors.Is(err, approval.ErrAlreadyActed) {
			t.Fatalf("err = %v, want ErrAlreadyActed", err)
		}
		if p.actions(t) != 1 {
			t.Fatalf("%d actions recorded, want 1", p.actions(t))
		}
	})

	t.Run("a finalized request beats every membership and level check", func(t *testing.T) {
		p := newPendingRequest(t, []int{1, 2}, twoTiers)
		if _, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, false); err != nil { // L1 rejects: final
			t.Fatal(err)
		}
		outsider, _, _ := p.e.UserWithMoney(t, 0)
		for name, who := range map[string]uuid.UUID{"outsider": outsider, "maker": p.f.MakerID, "wrong level": p.f.Checkers[1]} {
			code, err := p.e.Asvc.Challenge(ctx, who, p.reqID)
			if err == nil {
				if _, derr := p.e.Asvc.Decide(ctx, who, p.reqID, true, code); !errors.Is(derr, approval.ErrAlreadyFinalized) {
					t.Fatalf("%s: err = %v, want ErrAlreadyFinalized", name, derr)
				}
			} else if !errors.Is(err, approval.ErrAlreadyFinalized) {
				t.Fatalf("%s challenge: err = %v, want ErrAlreadyFinalized", name, err)
			}
		}
	})

	t.Run("an expired request is refused before membership is looked at", func(t *testing.T) {
		p := newPendingRequest(t, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
		if _, err := p.e.Pool.Exec(ctx, `UPDATE approval_requests SET expires_at = now() - interval '1 hour' WHERE id=$1`, p.reqID); err != nil {
			t.Fatal(err)
		}
		outsider, _, _ := p.e.UserWithMoney(t, 0)
		code, err := p.e.Asvc.Challenge(ctx, outsider, p.reqID)
		if err == nil {
			t.Fatalf("a challenge was issued for an expired request (code %q)", code)
		}
		if !errors.Is(err, approval.ErrExpired) {
			t.Fatalf("challenge err = %v, want ErrExpired", err)
		}
		if _, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, true); !errors.Is(err, approval.ErrExpired) {
			t.Fatalf("decide err = %v, want ErrExpired", err)
		}
	})
}

// The state left behind by each outcome, and the audit row.
func TestDecide_OutcomesAndAuditRow(t *testing.T) {
	t.Run("an approval below the last tier keeps the request pending and moves it up", func(t *testing.T) {
		p := newPendingRequest(t, []int{1, 2}, twoTiers)
		res, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "pending" || res.CurrentLevel != 2 {
			t.Fatalf("result = %+v, want pending at level 2", res)
		}
		if got := p.row(t); got.Status != "pending" || got.Level != 2 || got.Final {
			t.Fatalf("row = %+v, want pending, level 2, not finalized", got)
		}
		n, actor, reason := p.audit(t, "approval.approve")
		if n != 1 || actor != "user" || reason != "level 1 -> pending" {
			t.Fatalf("audit = (%d, %q, %q), want (1, user, \"level 1 -> pending\")", n, actor, reason)
		}
	})

	t.Run("the last approval finalizes as approved", func(t *testing.T) {
		p := newPendingRequest(t, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
		res, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "approved" || res.CurrentLevel != 0 {
			t.Fatalf("result = %+v, want approved (current_level omitted)", res)
		}
		if got := p.row(t); got.Status != "approved" || !got.Final {
			t.Fatalf("row = %+v, want approved and finalized", got)
		}
		if n, actor, reason := p.audit(t, "approval.approve"); n != 1 || actor != "user" || reason != "level 1 -> approved" {
			t.Fatalf("audit = (%d, %q, %q)", n, actor, reason)
		}
	})

	t.Run("any rejection is final and the audit reason says so", func(t *testing.T) {
		p := newPendingRequest(t, []int{1, 2}, twoTiers)
		res, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, false)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "rejected" {
			t.Fatalf("result = %+v, want rejected", res)
		}
		if got := p.row(t); got.Status != "rejected" || !got.Final {
			t.Fatalf("row = %+v, want rejected and finalized", got)
		}
		if n, actor, reason := p.audit(t, "approval.reject"); n != 1 || actor != "user" || reason != "level 1 -> rejected" {
			t.Fatalf("audit = (%d, %q, %q)", n, actor, reason)
		}
		p.e.Drain(t)
		if got := p.e.TxnStatus(t, p.ref); got != "failed" {
			t.Fatalf("transaction after a rejection = %s, want failed", got)
		}
		// the reason given to finalize reaches the workflow timeline as the error of the human step
		var stepErr string
		if err := p.e.Pool.QueryRow(context.Background(), `
			SELECT coalesce(se.error, '') FROM step_executions se
			JOIN workflow_instances wi ON wi.id = se.instance_id
			JOIN transactions t ON t.id = wi.transaction_id
			WHERE t.ref_code = $1 AND se.status = 'failed' ORDER BY se.id LIMIT 1`, p.ref).Scan(&stepErr); err != nil {
			t.Fatal(err)
		}
		if stepErr != "rejected by checker" {
			t.Fatalf("failed step error = %q, want \"rejected by checker\"", stepErr)
		}
	})

	t.Run("two approvals needed at one level: the first leaves it pending at the same level", func(t *testing.T) {
		p := newPendingRequest(t, []int{1, 1}, []approval.Tier{{Level: 1, RequiredApprovals: 2}})
		res, err := p.e.Decide(t, p.f.Checkers[0], p.reqID, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "pending" || res.CurrentLevel != 1 {
			t.Fatalf("result = %+v, want pending at level 1", res)
		}
		res, err = p.e.Decide(t, p.f.Checkers[1], p.reqID, true)
		if err != nil || res.Status != "approved" {
			t.Fatalf("second approval: %+v, %v", res, err)
		}
	})
}

// Not testable, recorded so nobody adds a test that cannot work: AdminDecide's free-text reason is only
// passed to finalize on a REJECT, and finalize only uses it in the org-transaction executor (the failed
// step's error) while AdminDecide refuses org transactions and the reversal executor ignores the reason
// of a rejection. So dropping that argument cannot be observed today (an equivalent mutant).
//
// A refused decision leaves no trace: no action row, no audit row, no change of level.
func TestDecide_RefusalsLeaveNoAuditRowOrAction(t *testing.T) {
	p := newPendingRequest(t, []int{1, 2}, twoTiers)
	if _, err := p.e.Decide(t, p.f.Checkers[1], p.reqID, true); !errors.Is(err, approval.ErrWrongLevel) {
		t.Fatalf("err = %v, want ErrWrongLevel", err)
	}
	if n, _, _ := p.audit(t, "approval.approve"); n != 0 {
		t.Fatalf("%d approve audit rows after a refusal, want 0", n)
	}
	if got := p.row(t); got.Status != "pending" || got.Level != 1 || p.actions(t) != 0 {
		t.Fatalf("a refusal changed state: %+v, %d actions", got, p.actions(t))
	}
}
