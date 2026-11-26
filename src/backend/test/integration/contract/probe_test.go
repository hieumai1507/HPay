package contract

// HTTP contract snapshot. For every route the real router exposes (gin Engine.Routes()):
//
//	routes  the sorted "METHOD /path" inventory, so a removed or added route is a diff
//	anon    the response with no credentials and an empty JSON body
//	user    the response with a valid user token, an Idempotency-Key and an empty JSON body
//	admin   the response with a superadmin token and an empty JSON body (admin routes only)
//
// An empty body fails request validation, so these probes record the status code, the error
// code and message, the response headers that matter and the JSON shape without moving any
// money. List endpoints run against the scratch database (see main_test.go), so their data
// is deterministic. Path parameters are replaced by values that match nothing.
//
// Happy-path responses with seeded data are a separate layer, not in this file.

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/hieumai1507/hpay-backend/internal/auth"
	"github.com/hieumai1507/hpay-backend/internal/testutil"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

// recordedHeaders are the response headers that are part of the contract.
var recordedHeaders = []string{
	"Content-Type", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy",
	"Strict-Transport-Security", "Cache-Control", "Content-Disposition",
}

type probeClient struct {
	t      *testing.T
	router http.Handler
	pass   int // 1..n: part of the client IP so every pass has its own rate-limit counters
	n      int
}

func paramValue(name string) string {
	switch name {
	case "refCode", "ref_code":
		return "NO-SUCH-REF"
	case "date":
		return "2000-01-01"
	default:
		return zeroUUID
	}
}

func fillPath(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		switch {
		case strings.HasPrefix(p, "*"):
			parts[i] = "missing.bin"
		case strings.HasPrefix(p, ":"):
			parts[i] = paramValue(p[1:])
		}
	}
	return strings.Join(parts, "/")
}

func hasBody(method string) bool {
	return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete
}

// do sends one request from a client IP never used before, so the per-IP rate limiter of
// the real router never sees more than one request per route and pass.
func (c *probeClient) do(method, path, token string, extra map[string]string) map[string]any {
	c.t.Helper()
	c.n++
	var body *bytes.Reader
	if hasBody(method) {
		body = bytes.NewReader([]byte(`{}`))
	} else {
		body = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, fillPath(path), body)
	req.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:4000", c.pass, c.n/250, c.n%250+1)
	if hasBody(method) {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	c.router.ServeHTTP(w, req)

	headers := map[string]any{}
	for _, h := range recordedHeaders {
		if v := w.Header().Get(h); v != "" {
			headers[h] = v
		}
	}
	if w.Header().Get("X-Request-Id") != "" {
		headers["X-Request-Id"] = "<set>"
	}
	return map[string]any{"status": w.Code, "headers": headers, "body": normalizeBody(w.Body.Bytes())}
}

func routeKey(ri gin.RouteInfo) string { return ri.Method + " " + ri.Path }

func TestContract_HTTPProbes(t *testing.T) {
	rig := testkit.NewAdminRig(t)
	ctx := context.Background()

	// One user with fixed identity and one superadmin; the database is brand new, so fixed
	// values cannot collide with anything.
	userID, _ := testutil.NewUserWithWallet(t, rig.E.Pool)
	if _, err := rig.E.Pool.Exec(ctx, `UPDATE users SET phone = '0911111111', full_name = 'Contract Probe' WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	userTok, err := auth.NewJWTIssuer(testkit.RBACSecret, "user").Issue(userID, "contract-device", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, adminTok := rig.NewAdmin("superadmin", "active")

	routes := append(gin.RoutesInfo(nil), rig.Engine.Routes()...)
	sort.Slice(routes, func(i, j int) bool { return routeKey(routes[i]) < routeKey(routes[j]) })

	t.Run("routes", func(t *testing.T) {
		inv := make(map[string]any, len(routes))
		for _, ri := range routes {
			inv[routeKey(ri)] = true
		}
		checkGolden(t, "routes", inv)
	})

	isAdmin := func(p string) bool { return strings.HasPrefix(p, "/v1/admin/") && p != "/v1/admin/auth/login" }
	isUserArea := func(p string) bool {
		return strings.HasPrefix(p, "/v1/") && !strings.HasPrefix(p, "/v1/admin/") &&
			!strings.HasPrefix(p, "/v1/auth/") && !strings.HasPrefix(p, "/v1/files/")
	}

	t.Run("anon", func(t *testing.T) {
		c := &probeClient{t: t, router: rig.Router, pass: 1}
		got := map[string]any{}
		for _, ri := range routes {
			got[routeKey(ri)] = c.do(ri.Method, ri.Path, "", nil)
		}
		checkGolden(t, "probe_anon", got)
	})

	t.Run("user", func(t *testing.T) {
		c := &probeClient{t: t, router: rig.Router, pass: 2}
		got := map[string]any{}
		for _, ri := range routes {
			if !isUserArea(ri.Path) {
				continue
			}
			got[routeKey(ri)] = c.do(ri.Method, ri.Path, userTok, map[string]string{"Idempotency-Key": "contract-probe-key"})
		}
		checkGolden(t, "probe_user", got)
	})

	// The same user routes WITHOUT the Idempotency-Key header. The routes guarded by
	// RequireIdempotencyKey answer 400 ERR_IDEMPOTENCY_KEY_REQUIRED before their handler runs;
	// the "user" probe above always sends the header, so it can never show that response.
	t.Run("user_no_idempotency_key", func(t *testing.T) {
		c := &probeClient{t: t, router: rig.Router, pass: 6}
		got := map[string]any{}
		for _, ri := range routes {
			if !isUserArea(ri.Path) || !hasBody(ri.Method) {
				continue
			}
			got[routeKey(ri)] = c.do(ri.Method, ri.Path, userTok, nil)
		}
		checkGolden(t, "probe_user_no_idempotency_key", got)
	})

	t.Run("admin", func(t *testing.T) {
		c := &probeClient{t: t, router: rig.Router, pass: 3}
		got := map[string]any{}
		for _, ri := range routes {
			if !isAdmin(ri.Path) {
				continue
			}
			got[routeKey(ri)] = c.do(ri.Method, ri.Path, adminTok, nil)
		}
		checkGolden(t, "probe_admin", got)
	})

	// Pagination edge cases. The struct tag supplies limit=10 and page=1 when the parameter is
	// absent, but when binding FAILS (limit=0, limit=1000, page=0, limit=abc) the handlers call
	// Normalize() and fall back to DefaultLimit/DefaultPage/MaxLimit. Those fallbacks are only
	// reachable this way, so probes without a query string never see them.
	t.Run("admin_pagination_edges", func(t *testing.T) {
		c := &probeClient{t: t, router: rig.Router, pass: 5}
		got := map[string]any{}
		for _, q := range []string{
			"limit=0", "limit=1", "limit=100", "limit=101", "limit=1000", "limit=-5", "limit=abc",
			"page=0", "page=-1", "page=999", "page=abc", "order=sideways", "order=asc",
			"limit=0&page=0",
		} {
			for _, route := range []string{"/v1/admin/audit", "/v1/admin/services"} {
				got["GET "+route+"?"+q] = c.do(http.MethodGet, route+"?"+q, adminTok, nil)
			}
		}
		checkGolden(t, "probe_admin_pagination", got)
	})

	// A superadmin holds every permission, so it cannot show that a route is protected. A
	// viewer holds none: every admin route must refuse it. A route that loses its permission
	// middleware answers something else here and the snapshot shows it.
	_, viewerTok := rig.NewAdmin("viewer", "active")
	t.Run("admin_viewer", func(t *testing.T) {
		c := &probeClient{t: t, router: rig.Router, pass: 4}
		got := map[string]any{}
		for _, ri := range routes {
			if !isAdmin(ri.Path) {
				continue
			}
			got[routeKey(ri)] = c.do(ri.Method, ri.Path, viewerTok, nil)
		}
		checkGolden(t, "probe_admin_viewer", got)
	})
}
