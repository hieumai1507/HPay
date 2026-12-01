package idor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/approval"
	"github.com/hieumai1507/hpay-backend/internal/auth"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

const zeroUUID = "00000000-0000-0000-0000-000000000000"

// victim is A's user id, set by setup. The probes that post a body put it in every field a
// careless handler might read the acting user from, so a handler that trusted the body instead
// of the token would act as A and the probe would see 200 instead of 404.
var victim string

// world is the two-user fixture plus everything A owns that B must not reach.
type world struct {
	rig *testkit.AdminRig
	e   *testkit.Env

	aID, bID   uuid.UUID
	bWallet    uuid.UUID
	aTok, bTok string
	aPhone     string

	txnRef string    // a completed P2P transfer A sent
	txnID  uuid.UUID // its id
	heldID uuid.UUID // a transaction request A has not confirmed yet

	reqID     uuid.UUID // a money request A made to a third user
	reqPayer  uuid.UUID // that third user (not B)
	reqPayTok string

	vaultID uuid.UUID // A's vault

	orgID      uuid.UUID // an org B is NOT a member of
	approvalID uuid.UUID // a pending approval request in that org
	approvalRf string    // its transaction ref_code
	makerTok   string
	checkerTok string
	thirdTok   string // receiver of A's transfer and payer of A's money request
}

func userToken(t *testing.T, id uuid.UUID) string {
	t.Helper()
	tok, err := auth.NewJWTIssuer(testkit.RBACSecret, "user").Issue(id, "idor-device", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func setup(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	rig := testkit.NewAdminRig(t)
	e := rig.E
	w := &world{rig: rig, e: e}

	var aWallet uuid.UUID
	w.aID, aWallet, w.aPhone = e.UserWithMoney(t, 0)
	testkit.Fund(t, e.Pool, w.aID, aWallet, 4_000)
	w.bID, w.bWallet, _ = e.UserWithMoney(t, 0)
	w.aTok, w.bTok = userToken(t, w.aID), userToken(t, w.bID)
	victim = w.aID.String()

	// A sends a completed transfer to a third user.
	third, _, thirdPhone := e.UserWithMoney(t, 0)
	e.SetPIN(t, w.aID, testkit.ValidPIN)
	res, err := e.Svc.Transfer(ctx, w.aID, thirdPhone, 400, "idor", uuid.NewString())
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	e.Drain(t)
	if got := e.TxnStatus(t, res.RefCode); got != "completed" {
		t.Fatalf("setup transfer is %s, want completed", got)
	}
	w.txnRef = res.RefCode
	if err := e.Pool.QueryRow(ctx, `SELECT id FROM transactions WHERE ref_code=$1`, res.RefCode).Scan(&w.txnID); err != nil {
		t.Fatal(err)
	}

	// A has a transaction request waiting for confirmation.
	time.Sleep(3200 * time.Millisecond) // past the real 3 s P2P interval throttle of the offer
	held := e.RequestP2P(t, w.aID, thirdPhone, 400)
	w.heldID = held.TransactionID

	// A asks the third user for money.
	mr, err := e.Msvc.Create(ctx, w.aID, thirdPhone, 500, "idor request", uuid.NewString())
	if err != nil {
		t.Fatalf("money request: %v", err)
	}
	w.reqID, w.reqPayer = mr.ID, third
	w.reqPayTok = userToken(t, third)

	// A owns a vault.
	vault, err := newVault(t, e, w.aID)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}
	w.vaultID = vault

	// An org that B does not belong to, with a pending approval request.
	f := testkit.NewOrgFixture(t, e, 8_000, []int{1}, []approval.Tier{{Level: 1, RequiredApprovals: 1}})
	dis, err := e.Osvc.CreateDisbursement(ctx, f.MakerID, f.OrgID, f.ReceiverPhone, 4_000, "idor", uuid.NewString())
	if err != nil {
		t.Fatalf("disbursement: %v", err)
	}
	e.Drain(t)
	w.orgID, w.approvalRf = f.OrgID, dis.RefCode
	w.approvalID = testkit.ApprovalRequestFor(t, e, dis.RefCode)
	w.makerTok = userToken(t, f.MakerID)
	w.checkerTok = userToken(t, f.Checkers[0])
	w.thirdTok = userToken(t, third)
	return w
}

// ---------------------------------------------------------------------------------------

var (
	uuidRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	refRe  = regexp.MustCompile(`\b[A-Z0-9]{3,5}-?[A-Z0-9]{6,}\b`)
)

// answer is what a client can observe: the status, the error code and the message. Anything that
// differs between "exists but not yours" and "does not exist" is a leak, so the two are compared
// as a whole. Ids and ref codes inside the text are masked first (they are the request's own).
type answer struct {
	Status  int
	Code    string
	Message string
	Keys    []string
}

func observe(w *httptest.ResponseRecorder) answer {
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	a := answer{Status: w.Code}
	if s, ok := body["code"].(string); ok {
		a.Code = s
	}
	if s, ok := body["message"].(string); ok {
		a.Message = refRe.ReplaceAllString(uuidRe.ReplaceAllString(s, "<id>"), "<ref>")
	}
	for k := range body {
		a.Keys = append(a.Keys, k)
	}
	sortStrings(a.Keys)
	return a
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func call(w *world, method, path, token string, body any, headers map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// every call gets its own client address so the per-IP rate limiter never interferes
	callN++
	req.RemoteAddr = fmt.Sprintf("10.9.%d.%d:5000", callN/250, callN%250+1)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	w.rig.Router.ServeHTTP(rec, req)
	return rec
}

var callN int

// probe is one route under test: how to address A's resource, and how to address one that does
// not exist (same shape, so the two answers are comparable).
type probe struct {
	name    string
	method  string
	path    func(id string) string
	body    func(id string) any
	headers map[string]string
	real    func(w *world) string // A's resource
	// wantStatus is the status B must get for the real resource. For a route that does not leak,
	// the missing resource must get exactly the same answer.
	wantStatus int
	wantCode   string
	// leaks marks the routes that today DO tell someone else's resource from a missing one
	// (403 versus 404). They are pinned by their own test so a change in either direction shows.
	leaks bool
}

func probes() []probe {
	idem := map[string]string{"Idempotency-Key": "idor-probe"}
	_ = idem
	return []probe{
		{name: "transaction detail", method: "GET", path: func(id string) string { return "/v1/transactions/" + id },
			real: func(w *world) string { return w.txnRef }, wantStatus: 404, wantCode: "ERR_TXN_NOT_FOUND"},
		{name: "transaction timeline", method: "GET", path: func(id string) string { return "/v1/transactions/" + id + "/timeline" },
			real: func(w *world) string { return w.txnRef }, wantStatus: 404, wantCode: "ERR_TXN_NOT_FOUND"},
		{name: "confirm a held request", method: "POST", path: func(string) string { return "/v1/transactions/confirm" },
			body: func(id string) any {
				return map[string]any{"transaction_id": id, "pin": testkit.ValidPIN,
					"sender_id": victim, "sender_user_id": victim, "user_id": victim, "initiated_by": victim}
			},
			real:       func(w *world) string { return w.heldID.String() },
			wantStatus: 404, wantCode: "ERR_TXN_NOT_FOUND"},
		{name: "challenge a held request", method: "POST", path: func(string) string { return "/v1/transactions/challenge" },
			body: func(id string) any {
				return map[string]any{"transaction_id": id, "sender_id": victim, "user_id": victim, "initiated_by": victim}
			},
			real:       func(w *world) string { return w.heldID.String() },
			wantStatus: 404, wantCode: "ERR_TXN_NOT_FOUND"},
		{name: "verify a held request", method: "POST", path: func(string) string { return "/v1/transactions/verify" },
			body: func(id string) any {
				return map[string]any{"transaction_id": id, "two_fa_code": "123456",
					"sender_id": victim, "user_id": victim, "initiated_by": victim}
			},
			real:       func(w *world) string { return w.heldID.String() },
			wantStatus: 404, wantCode: "ERR_TXN_NOT_FOUND"},
		{name: "money request detail", method: "GET", path: func(id string) string { return "/v1/money-requests/" + id },
			real: func(w *world) string { return w.reqID.String() }, wantStatus: 404, wantCode: "ERR_REQUEST_NOT_FOUND"},
		{name: "money request decline", method: "POST", path: func(id string) string { return "/v1/money-requests/" + id + "/decline" },
			real: func(w *world) string { return w.reqID.String() }, wantStatus: 403, wantCode: "ERR_FORBIDDEN", leaks: true},
		{name: "money request cancel", method: "POST", path: func(id string) string { return "/v1/money-requests/" + id + "/cancel" },
			real: func(w *world) string { return w.reqID.String() }, wantStatus: 403, wantCode: "ERR_FORBIDDEN", leaks: true},
		{name: "money request remind", method: "POST", path: func(id string) string { return "/v1/money-requests/" + id + "/remind" },
			real: func(w *world) string { return w.reqID.String() }, wantStatus: 403, wantCode: "ERR_FORBIDDEN", leaks: true},
		{name: "vault round-up target", method: "PATCH", path: func(id string) string { return "/v1/vaults/" + id + "/round-up-target" },
			body:       func(string) any { return map[string]any{"enabled": true} },
			real:       func(w *world) string { return w.vaultID.String() },
			wantStatus: 404, wantCode: "ERR_VAULT_NOT_FOUND"},
		{name: "approval detail", method: "GET", path: func(id string) string { return "/v1/org/approvals/" + id },
			real: func(w *world) string { return w.approvalID.String() }, wantStatus: 404, wantCode: "ERR_APPROVAL_NOT_FOUND"},
		{name: "approval detail by ref code", method: "GET", path: func(id string) string { return "/v1/org/approvals/by-ref/" + id },
			real: func(w *world) string { return w.approvalRf }, wantStatus: 404, wantCode: "ERR_APPROVAL_NOT_FOUND"},
		{name: "approval challenge", method: "POST", path: func(id string) string { return "/v1/org/approvals/" + id + "/challenge" },
			real: func(w *world) string { return w.approvalID.String() }, wantStatus: 404, wantCode: "ERR_APPROVAL_NOT_FOUND"},
		{name: "approval decide", method: "POST", path: func(id string) string { return "/v1/org/approvals/" + id + "/decide" },
			body:       func(string) any { return map[string]any{"action": "approve", "otp": "123456"} },
			real:       func(w *world) string { return w.approvalID.String() },
			wantStatus: -1, wantCode: ""}, // the OTP is checked before the request is looked up: see the dedicated test
		{name: "approval cancel", method: "POST", path: func(id string) string { return "/v1/org/approvals/" + id + "/cancel" },
			real: func(w *world) string { return w.approvalID.String() }, wantStatus: 404, wantCode: "ERR_APPROVAL_NOT_FOUND"},
		{name: "org add member (not a member)", method: "POST", path: func(id string) string { return "/v1/org/" + id + "/members" },
			body:       func(string) any { return map[string]any{"phone": "0900000001", "role": "maker"} },
			real:       func(w *world) string { return w.orgID.String() },
			wantStatus: 403, wantCode: "ERR_NOT_ORG_MEMBER"},
		{name: "org create policy (not a member)", method: "POST", path: func(id string) string { return "/v1/org/" + id + "/policies" },
			body: func(string) any {
				return map[string]any{"name": "x", "tiers": []map[string]int{{"level": 1, "required_approvals": 1}}}
			},
			real:       func(w *world) string { return w.orgID.String() },
			wantStatus: 403, wantCode: "ERR_NOT_ORG_MEMBER"},
		{name: "org disburse (not a member)", method: "POST", path: func(id string) string { return "/v1/org/" + id + "/transactions" },
			body:       func(string) any { return map[string]any{"phone": "0900000001", "amount": 100} },
			headers:    map[string]string{"Idempotency-Key": "idor-disburse"},
			real:       func(w *world) string { return w.orgID.String() },
			wantStatus: 403, wantCode: "ERR_NOT_ORG_MEMBER"},
	}
}

// Every id-taking route: B asking for A's resource gets exactly the answer a missing id gets.
func TestIDOR_AnotherUsersResourceLooksLikeAMissingOne(t *testing.T) {
	w := setup(t)
	for _, p := range probes() {
		if p.wantStatus == -1 {
			continue
		}
		t.Run(p.name, func(t *testing.T) {
			do := func(id string) *httptest.ResponseRecorder {
				var body any
				if p.body != nil {
					body = p.body(id)
				}
				return call(w, p.method, p.path(id), w.bTok, body, p.headers)
			}
			missingID := uuid.NewString()
			if strings.Contains(p.name, "ref code") {
				missingID = "NOSUCHREF1234"
			}
			if p.name == "transaction detail" || p.name == "transaction timeline" {
				missingID = "NOSUCHREF1234"
			}
			got, missing := observe(do(p.real(w))), observe(do(missingID))
			if got.Status != p.wantStatus || got.Code != p.wantCode {
				t.Fatalf("B on A's resource: %d %s %q, want %d %s", got.Status, got.Code, got.Message, p.wantStatus, p.wantCode)
			}
			if !p.leaks && !reflect.DeepEqual(got, missing) {
				t.Fatalf("B can tell A's resource from a missing one:\n  A's:     %+v\n  missing: %+v", got, missing)
			}
		})
	}
}

// The money request routes answer 403 for someone else's request and 404 for a missing one, so
// they tell B that a request id exists. That is today's behaviour (ErrForbidden), recorded as
// a finding, not endorsed: the other routes answer identically. Pinned here so a change in
// either direction (fixing the leak, or widening it) is visible. The org routes are NOT here:
// they answer 403 ERR_NOT_ORG_MEMBER for any org id, real or not, which does not leak.
func TestIDOR_RoutesThatAnswer403ForSomeoneElsesResource(t *testing.T) {
	w := setup(t)
	for _, p := range probes() {
		if !p.leaks {
			continue
		}
		t.Run(p.name, func(t *testing.T) {
			var body any
			if p.body != nil {
				body = p.body(p.real(w))
			}
			real := observe(call(w, p.method, p.path(p.real(w)), w.bTok, body, p.headers))
			missingID := uuid.NewString()
			body = nil
			if p.body != nil {
				body = p.body(missingID)
			}
			missing := observe(call(w, p.method, p.path(missingID), w.bTok, body, p.headers))
			t.Logf("someone else's: %d %s | missing: %d %s", real.Status, real.Code, missing.Status, missing.Code)
			if real.Status == missing.Status && real.Code == missing.Code {
				t.Fatalf("this route used to tell the two apart (403 vs 404) and no longer does: update this test and the plan")
			}
			if missing.Status != http.StatusNotFound && missing.Status != http.StatusForbidden {
				t.Fatalf("missing resource answered %d %s", missing.Status, missing.Code)
			}
		})
	}
}

// Positive controls. Denying B proves nothing if the route also denies the people who are
// entitled to the resource (a deny-all bug, or a check narrowed to one party, passes the tests
// above). Every read route is also called by each party that may see the resource and must
// answer 200 with the resource in the body.
func TestIDOR_EntitledPartiesStillGetTheResource(t *testing.T) {
	w := setup(t)
	for _, c := range []struct {
		name, path, token string
		mustContain       func(w *world) string
	}{
		{"transaction detail: the sender", "/v1/transactions/" + "%REF%", "a", func(w *world) string { return w.txnRef }},
		{"transaction detail: the receiver", "/v1/transactions/" + "%REF%", "third", func(w *world) string { return w.txnRef }},
		{"transaction timeline: the sender", "/v1/transactions/%REF%/timeline", "a", func(w *world) string { return "instance_status" }},
		{"transaction timeline: the receiver", "/v1/transactions/%REF%/timeline", "third", func(w *world) string { return "instance_status" }},
		{"money request detail: the requester", "/v1/money-requests/%REQ%", "a", func(w *world) string { return w.reqID.String() }},
		{"money request detail: the payer", "/v1/money-requests/%REQ%", "third", func(w *world) string { return w.reqID.String() }},
		{"approval detail: the maker", "/v1/org/approvals/%APR%", "maker", func(w *world) string { return w.approvalID.String() }},
		{"approval detail: a checker of the org", "/v1/org/approvals/%APR%", "checker", func(w *world) string { return w.approvalID.String() }},
		{"approval detail by ref code: the maker", "/v1/org/approvals/by-ref/%RF%", "maker", func(w *world) string { return w.approvalID.String() }},
		{"approval detail by ref code: a checker", "/v1/org/approvals/by-ref/%RF%", "checker", func(w *world) string { return w.approvalID.String() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := strings.NewReplacer("%REF%", w.txnRef, "%REQ%", w.reqID.String(),
				"%APR%", w.approvalID.String(), "%RF%", w.approvalRf).Replace(c.path)
			token := map[string]string{"a": w.aTok, "third": w.thirdTok, "maker": w.makerTok, "checker": w.checkerTok}[c.token]
			rec := call(w, "GET", path, token, nil, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s as %s = %d %s, want 200", path, c.token, rec.Code, rec.Body.String())
			}
			if want := c.mustContain(w); !strings.Contains(rec.Body.String(), want) {
				t.Fatalf("GET %s as %s: the body does not contain %q: %s", path, c.token, want, rec.Body.String())
			}
		})
	}

	t.Run("vault round-up target: the owner", func(t *testing.T) {
		rec := call(w, "PATCH", "/v1/vaults/"+w.vaultID.String()+"/round-up-target", w.aTok, map[string]any{"enabled": true}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("owner PATCH = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})
	t.Run("money request decline: the payer", func(t *testing.T) {
		rec := call(w, "POST", "/v1/money-requests/"+w.reqID.String()+"/decline", w.thirdTok, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("payer decline = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})
}

// The decide route verifies the one-time code BEFORE it looks the request up, so for B (who
// never got a code) both a real and a missing request answer with the same OTP error.
func TestIDOR_ApprovalDecideAnswersTheSameForRealAndMissing(t *testing.T) {
	w := setup(t)
	do := func(id string) answer {
		return observe(call(w, "POST", "/v1/org/approvals/"+id+"/decide", w.bTok,
			map[string]any{"action": "approve", "otp": "123456"}, nil))
	}
	real, missing := do(w.approvalID.String()), do(uuid.NewString())
	if !reflect.DeepEqual(real, missing) {
		t.Fatalf("decide tells a real request from a missing one:\n  real:    %+v\n  missing: %+v", real, missing)
	}
	if real.Status == http.StatusOK {
		t.Fatalf("B decided an approval request in an org it does not belong to: %+v", real)
	}
	t.Logf("both answer %d %s", real.Status, real.Code)
}

// Lists show only the caller's own rows.
func TestIDOR_ListsAreScopedToTheCaller(t *testing.T) {
	w := setup(t)

	seen := func(token, path string) string {
		rec := call(w, "GET", path, token, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	for _, c := range []struct{ name, path, aOwns string }{
		{"transactions", "/v1/transactions", w.txnRef},
		{"vaults", "/v1/vaults", w.vaultID.String()},
		{"money requests sent", "/v1/money-requests/sent", w.reqID.String()},
	} {
		t.Run(c.name+": A sees its own row", func(t *testing.T) {
			if !strings.Contains(seen(w.aTok, c.path), c.aOwns) {
				t.Fatalf("A does not see %s in %s: the fixture is wrong", c.aOwns, c.path)
			}
		})
		t.Run(c.name+": B does not", func(t *testing.T) {
			if body := seen(w.bTok, c.path); strings.Contains(body, c.aOwns) {
				t.Fatalf("B sees A's row %s in %s: %s", c.aOwns, c.path, body)
			}
		})
	}

	t.Run("money request inbox: only the payer sees it", func(t *testing.T) {
		if !strings.Contains(seen(w.reqPayTok, "/v1/money-requests/inbox"), w.reqID.String()) {
			t.Fatal("the payer does not see the request in the inbox: the fixture is wrong")
		}
		if strings.Contains(seen(w.bTok, "/v1/money-requests/inbox"), w.reqID.String()) {
			t.Fatal("B sees A's request in its inbox")
		}
		if strings.Contains(seen(w.aTok, "/v1/money-requests/inbox"), w.reqID.String()) {
			t.Fatal("the requester sees its own request in its inbox (it is the payer's inbox)")
		}
	})

	t.Run("approvals inbox: B is no checker anywhere", func(t *testing.T) {
		if body := seen(w.bTok, "/v1/org/approvals"); strings.Contains(body, w.approvalID.String()) {
			t.Fatalf("B sees an approval request of an org it does not belong to: %s", body)
		}
	})

	t.Run("my organizations: B is in none", func(t *testing.T) {
		if body := seen(w.bTok, "/v1/org"); strings.Contains(body, w.orgID.String()) {
			t.Fatalf("B sees an organization it does not belong to: %s", body)
		}
	})

	t.Run("wallets: only the caller's own", func(t *testing.T) {
		var aw, bw struct {
			Wallets []struct {
				ID string `json:"id"`
			} `json:"wallets"`
		}
		_ = json.Unmarshal([]byte(seen(w.aTok, "/v1/wallets")), &aw)
		_ = json.Unmarshal([]byte(seen(w.bTok, "/v1/wallets")), &bw)
		if len(aw.Wallets) == 0 || len(bw.Wallets) == 0 {
			t.Fatalf("a wallet list is empty: A %d, B %d", len(aw.Wallets), len(bw.Wallets))
		}
		own := map[string]bool{}
		for _, x := range aw.Wallets {
			own[x.ID] = true
		}
		for _, x := range bw.Wallets {
			if own[x.ID] {
				t.Fatalf("B lists A's wallet %s", x.ID)
			}
		}
	})
}

// A user cannot act as someone else through a body field: the transfer is always debited from
// the authenticated user, never from a wallet or user named in the body.
func TestIDOR_NoBodyFieldNamesTheSender(t *testing.T) {
	w := setup(t)
	ctx := context.Background()
	balance := func(owner uuid.UUID) int64 {
		var b int64
		if err := w.e.Pool.QueryRow(ctx, `SELECT balance FROM wallets WHERE owner_id=$1 AND purpose='main' AND owner_type='user'`, owner).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	txnsBy := func(user uuid.UUID) int {
		var n int
		if err := w.e.Pool.QueryRow(ctx, `SELECT count(*) FROM transactions WHERE initiated_by=$1`, user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// B has some money of its own, so the request below is valid in every respect: it is created
	// for B. If B could choose the sender, the transaction would be created for A instead (A has
	// enough money too), or A's balance would be the one checked.
	testkit.Fund(t, w.e.Pool, w.bID, w.bWallet, 1_000)
	aBal, bBal, aTxns, bTxns := balance(w.aID), balance(w.bID), txnsBy(w.aID), txnsBy(w.bID)

	_, _, receiverPhone := w.e.UserWithMoney(t, 0)
	time.Sleep(3200 * time.Millisecond) // past the offer's real 3 s interval throttle
	rec := call(w, "POST", "/v1/transactions/request", w.bTok, map[string]any{
		"service_code": "P2P_TRANSFER", "amount": 100, "receiver_phone": receiverPhone,
		"sender_id": w.aID.String(), "sender_user_id": w.aID.String(), "user_id": w.aID.String(),
		"wallet_id": zeroUUID, "initiated_by": w.aID.String(),
	}, map[string]string{"Idempotency-Key": "idor-sender-" + uuid.NewString()})
	t.Logf("request as B naming A as sender: %d %s", rec.Code, strings.TrimSpace(rec.Body.String()))

	if got := txnsBy(w.aID); got != aTxns {
		t.Fatalf("A has %d transactions after B's request, had %d: a transaction was created in A's name", got, aTxns)
	}
	if got := txnsBy(w.bID); got != bTxns+1 {
		t.Fatalf("B has %d transactions, want %d: the request must belong to the authenticated user (status %d)", got, bTxns+1, rec.Code)
	}
	if got := balance(w.aID); got != aBal {
		t.Fatalf("A's balance moved: %d -> %d", aBal, got)
	}
	if got := balance(w.bID); got != bBal {
		t.Fatalf("B's balance moved before any confirmation: %d -> %d", bBal, got)
	}
	var initiator uuid.UUID
	if err := w.e.Pool.QueryRow(ctx, `SELECT initiated_by FROM transactions WHERE initiated_by=$1 ORDER BY created_at DESC LIMIT 1`, w.bID).Scan(&initiator); err != nil || initiator != w.bID {
		t.Fatalf("the new transaction is initiated by %s (err %v), want B %s", initiator, err, w.bID)
	}
}
