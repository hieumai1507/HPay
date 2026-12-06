package admin

// BUG-0025: an admin asking for (or changing) a service, offer, workflow instance or AI key that does not exist got
// 500 ERR_INTERNAL, while api/openapi.yaml promises 404 with ERR_SERVICE_NOT_FOUND, ERR_OFFER_NOT_FOUND,
// ERR_WORKFLOW_NOT_FOUND and ERR_NOT_FOUND. The sql no-rows error was returned as it was and, being in no error table,
// became a 500.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/test/testkit"
)

func TestAdminUnknownIDIs404WithTheDocumentedCode(t *testing.T) {
	rig := testkit.NewAdminRig(t)
	_, tok := rig.NewAdmin("superadmin", "active")
	unknown := uuid.NewString()

	for _, tc := range []struct {
		name, method, path, code string
		body                     any
	}{
		{"service detail", "GET", "/v1/admin/services/" + unknown, "ERR_SERVICE_NOT_FOUND", nil},
		{"service status change", "PUT", "/v1/admin/services/" + unknown, "ERR_SERVICE_NOT_FOUND", map[string]any{"status": "active"}},
		{"offer detail", "GET", "/v1/admin/offers/" + unknown, "ERR_OFFER_NOT_FOUND", nil},
		{"workflow detail", "GET", "/v1/admin/workflows/" + unknown, "ERR_WORKFLOW_NOT_FOUND", nil},
		{"AI key update", "PUT", "/v1/admin/ai/keys/" + unknown, "ERR_NOT_FOUND", map[string]any{"name": "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := rig.Call(tc.method, tc.path, tok, tc.body)
			if w.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404: %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.code) {
				t.Fatalf("body %s does not carry %s", w.Body.String(), tc.code)
			}
			if strings.Contains(w.Body.String(), "no rows") {
				t.Fatalf("the driver error text reached the client: %s", w.Body.String())
			}
		})
	}
}

// A malformed id stays a validation error (400), and an id that exists still answers 200.
func TestAdminKnownAndMalformedIDsAreUnchanged(t *testing.T) {
	rig := testkit.NewAdminRig(t)
	_, tok := rig.NewAdmin("superadmin", "active")

	var serviceID string
	if err := rig.E.Pool.QueryRow(t.Context(), `SELECT id FROM services ORDER BY code LIMIT 1`).Scan(&serviceID); err != nil {
		t.Fatal(err)
	}
	if w := rig.Call("GET", "/v1/admin/services/"+serviceID, tok, nil); w.Code != http.StatusOK {
		t.Fatalf("existing service: status %d: %s", w.Code, w.Body.String())
	}
	var offerID string
	if err := rig.E.Pool.QueryRow(t.Context(), `SELECT id FROM offers ORDER BY code LIMIT 1`).Scan(&offerID); err != nil {
		t.Fatal(err)
	}
	if w := rig.Call("GET", "/v1/admin/offers/"+offerID, tok, nil); w.Code != http.StatusOK {
		t.Fatalf("existing offer: status %d: %s", w.Code, w.Body.String())
	}
	for _, p := range []string{"/v1/admin/services/not-a-uuid", "/v1/admin/offers/not-a-uuid", "/v1/admin/workflows/not-a-uuid"} {
		if w := rig.Call("GET", p, tok, nil); w.Code != http.StatusBadRequest {
			t.Fatalf("GET %s: status %d, want 400: %s", p, w.Code, w.Body.String())
		}
	}
}
