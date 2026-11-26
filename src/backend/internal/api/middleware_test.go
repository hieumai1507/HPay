package api

// Characterization tests for the HTTP middleware in middleware.go (refactor plan, phase 1,
// tests T-1, T-2, T-3). They pin what the code does TODAY, including behaviour that may look
// odd: a 429 still increments the counter, the limiters fail open when Redis is down, the
// Idempotency-Key limit counts bytes, and a missing bearer token has no request_id in its
// body while a bad token does. A refactor must keep them green WITHOUT editing them.
//
// The auth, idempotency-key and fail-open cases need no external service. The cases that
// count in a real Redis need TEST_REDIS_ADDR and skip without it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/hieumai1507/hpay-backend/internal/auth"
)

const (
	mwSecret   = "middleware-test-secret-0123456789abcdef"
	mwAudience = "hpay-user-test"
)

func jsonBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body is not a JSON object: %q (%v)", w.Body.String(), err)
	}
	return m
}

func wantBody(t *testing.T, w *httptest.ResponseRecorder, want map[string]any) {
	t.Helper()
	if got := jsonBody(t, w); !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v, want exactly %v", got, want)
	}
}

// ---------------------------------------------------------------------------------------
// RequireAuth (T-2)
// ---------------------------------------------------------------------------------------

func authRouter(issuer *auth.JWTIssuer) *gin.Engine {
	r := gin.New()
	r.GET("/protected", RequireAuth(issuer), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"user_id": c.GetString("user_id"), "device_id": c.GetString("device_id")})
	})
	return r
}

func getWithAuth(r *gin.Engine, authz string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func craftToken(t *testing.T, method jwt.SigningMethod, key any, subject, audience string, expires time.Time) string {
	t.Helper()
	claims := auth.Claims{
		DeviceID: "dev1",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   subject,
			Audience:  jwt.ClaimStrings{audience},
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
	}
	s, err := jwt.NewWithClaims(method, claims).SignedString(key)
	if err != nil {
		t.Fatalf("craft token: %v", err)
	}
	return s
}

func TestRequireAuth_MissingOrMalformedHeaderIs401WithoutRequestID(t *testing.T) {
	r := authRouter(auth.NewJWTIssuer(mwSecret, mwAudience))
	for _, tc := range []struct{ name, header string }{
		{"no header", ""},
		{"lower-case scheme", "bearer abc"},
		{"other scheme", "Token abc"},
		{"empty token after the scheme", "Bearer "},
		{"scheme with no space", "Bearer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := getWithAuth(r, tc.header)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", w.Code)
			}
			// Exact key set: this branch writes its own body, so there is NO request_id key.
			wantBody(t, w, map[string]any{"code": "ERR_INVALID_TOKEN", "message": "missing bearer token"})
		})
	}
}

func TestRequireAuth_BadTokensAre401TokenInvalidWithRequestIDKey(t *testing.T) {
	issuer := auth.NewJWTIssuer(mwSecret, mwAudience)
	r := authRouter(issuer)
	future := time.Now().Add(time.Hour)
	uid := uuid.NewString()

	otherSecret, err := auth.NewJWTIssuer("a-different-secret-0123456789abcdef", mwAudience).Issue(uuid.New(), "dev1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	adminAudience, err := auth.NewJWTIssuer(mwSecret, "hpay-admin-test").Issue(uuid.New(), "dev1", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, token string }{
		{"not a jwt", "not-a-jwt"},
		{"signed with another secret", otherSecret},
		{"audience of another surface (admin token on a user route)", adminAudience},
		{"HS512 instead of HS256", craftToken(t, jwt.SigningMethodHS512, []byte(mwSecret), uid, mwAudience, future)},
		{"alg none", craftToken(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, uid, mwAudience, future)},
		{"subject is not a uuid", craftToken(t, jwt.SigningMethodHS256, []byte(mwSecret), "not-a-uuid", mwAudience, future)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := getWithAuth(r, "Bearer "+tc.token)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", w.Code)
			}
			// Parse failures go through respondErr, so request_id is present (empty here:
			// the request-id middleware is not mounted in this test router).
			wantBody(t, w, map[string]any{"code": "ERR_INVALID_TOKEN", "message": "token invalid", "request_id": ""})
		})
	}
}

func TestRequireAuth_ExpiredTokenIs401TokenExpired(t *testing.T) {
	issuer := auth.NewJWTIssuer(mwSecret, mwAudience)
	r := authRouter(issuer)
	tok, err := issuer.Issue(uuid.New(), "dev1", time.Now().Add(-auth.AccessTokenTTL-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	w := getWithAuth(r, "Bearer "+tok)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	wantBody(t, w, map[string]any{"code": "ERR_TOKEN_EXPIRED", "message": "token expired", "request_id": ""})
}

func TestRequireAuth_ValidTokenReachesHandlerWithIdentity(t *testing.T) {
	issuer := auth.NewJWTIssuer(mwSecret, mwAudience)
	r := authRouter(issuer)
	uid := uuid.New()

	// One minute before it expires is still valid.
	tok, err := issuer.Issue(uid, "device-42", time.Now().Add(-auth.AccessTokenTTL+time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	w := getWithAuth(r, "Bearer "+tok)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	wantBody(t, w, map[string]any{"user_id": uid.String(), "device_id": "device-42"})
}

// ---------------------------------------------------------------------------------------
// RequireIdempotencyKey (T-3)
// ---------------------------------------------------------------------------------------

func TestRequireIdempotencyKey_LengthIsCountedInBytes(t *testing.T) {
	r := gin.New()
	r.POST("/pay", RequireIdempotencyKey(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"key": c.GetString("idempotency_key")})
	})
	for _, tc := range []struct {
		name string
		key  string
		want int
	}{
		{"missing", "", http.StatusBadRequest},
		{"one byte", "a", http.StatusOK},
		{"64 bytes", strings.Repeat("k", 64), http.StatusOK},
		{"65 bytes", strings.Repeat("k", 65), http.StatusBadRequest},
		{"32 two-byte characters = 64 bytes", strings.Repeat("é", 32), http.StatusOK},
		{"33 two-byte characters = 66 bytes", strings.Repeat("é", 33), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/pay", nil)
			if tc.key != "" {
				req.Header.Set("Idempotency-Key", tc.key)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, tc.want, w.Body.String())
			}
			if tc.want == http.StatusOK {
				wantBody(t, w, map[string]any{"key": tc.key})
				return
			}
			wantBody(t, w, map[string]any{
				"code":    "ERR_IDEMPOTENCY_KEY_REQUIRED",
				"message": "Idempotency-Key header (<=64 chars) is required",
			})
		})
	}
}

// ---------------------------------------------------------------------------------------
// RateLimit and RateLimitUser (T-1)
// ---------------------------------------------------------------------------------------

var rateLimitedBody = map[string]any{"code": "ERR_RATE_LIMITED", "message": "too many requests"}

// limiterRouter mounts mw in front of a handler counting how often it is reached. The tiny
// pre-middleware stands in for RequireAuth by copying X-Test-User into the context.
func limiterRouter(mw gin.HandlerFunc, path string, hits *int) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if u := c.GetHeader("X-Test-User"); u != "" {
			c.Set("user_id", u)
		}
	})
	r.GET(path, mw, func(c *gin.Context) {
		*hits++
		c.Status(http.StatusOK)
	})
	return r
}

func hitFrom(r *gin.Engine, path, remoteAddr, user string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = remoteAddr
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rdb.Close() })
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis at %s unreachable: %v", addr, err)
	}
	return rdb
}

func dropRateKeys(rdb *redis.Client, path string) {
	ctx := context.Background()
	iter := rdb.Scan(ctx, 0, "rl*:*"+path+":*", 100).Iterator()
	for iter.Next(ctx) {
		rdb.Del(ctx, iter.Val())
	}
}

func bucketOf(window time.Duration) int64 { return time.Now().Unix() / int64(window.Seconds()) }

// inStableWindow runs a scenario on a fresh route and only checks it if the fixed window did
// not roll over while it ran (the key embeds unix-time / window, so a roll-over would split
// the counter and make the test flaky). It retries with a new route up to three times.
func inStableWindow(t *testing.T, window time.Duration, run func(path string, bucket int64) (check func())) {
	t.Helper()
	for range 3 {
		path := "/rl-test/" + uuid.NewString()
		bucket := bucketOf(window)
		check := run(path, bucket)
		if bucketOf(window) == bucket {
			check()
			return
		}
	}
	t.Fatal("the rate-limit window rolled over on three attempts in a row")
}

func TestRateLimit_CountsPerClientIPAndRouteInAFixedWindow(t *testing.T) {
	rdb := testRedis(t)
	const window = time.Hour
	ctx := context.Background()

	inStableWindow(t, window, func(path string, bucket int64) func() {
		t.Cleanup(func() { dropRateKeys(rdb, path) })
		hits := 0
		r := limiterRouter(RateLimit(rdb, 2, window), path, &hits)

		var codes []int
		var last *httptest.ResponseRecorder
		for range 3 {
			last = hitFrom(r, path, "192.0.2.1:1111", "")
			codes = append(codes, last.Code)
		}
		other := hitFrom(r, path, "192.0.2.2:2222", "")

		return func() {
			if !reflect.DeepEqual(codes, []int{200, 200, 429}) {
				t.Fatalf("statuses for one IP = %v, want [200 200 429]", codes)
			}
			wantBody(t, last, rateLimitedBody)
			if ct := last.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("429 content type = %q", ct)
			}
			if other.Code != http.StatusOK {
				t.Fatalf("a second IP shares the first IP's counter: status %d", other.Code)
			}
			if hits != 3 {
				t.Fatalf("handler reached %d times, want 3 (2 from the first IP, 1 from the second)", hits)
			}

			key := fmt.Sprintf("rl:192.0.2.1:%s:%d", path, bucket)
			if got := rdb.Get(ctx, key).Val(); got != "3" {
				t.Fatalf("counter %s = %q, want \"3\" (the refused request still counts)", key, got)
			}
			if ttl := rdb.TTL(ctx, key).Val(); ttl <= 0 || ttl > window {
				t.Fatalf("ttl of %s = %v, want within (0, %v]", key, ttl, window)
			}
			if got := rdb.Get(ctx, fmt.Sprintf("rl:192.0.2.2:%s:%d", path, bucket)).Val(); got != "1" {
				t.Fatalf("second IP counter = %q, want \"1\"", got)
			}
		}
	})
}

func TestRateLimitUser_CountsPerUserAndFallsBackToTheIP(t *testing.T) {
	rdb := testRedis(t)
	const window = time.Hour
	ctx := context.Background()

	inStableWindow(t, window, func(path string, bucket int64) func() {
		t.Cleanup(func() { dropRateKeys(rdb, path) })
		hits := 0
		r := limiterRouter(RateLimitUser(rdb, 1, window), path, &hits)
		const ip = "192.0.2.1:1111"

		a1 := hitFrom(r, path, ip, "user-a")
		a2 := hitFrom(r, path, ip, "user-a")
		b1 := hitFrom(r, path, ip, "user-b") // same IP, other user: own counter
		n1 := hitFrom(r, path, ip, "")       // no user in the context: keyed by IP
		n2 := hitFrom(r, path, ip, "")

		return func() {
			if a1.Code != 200 || a2.Code != 429 || b1.Code != 200 || n1.Code != 200 || n2.Code != 429 {
				t.Fatalf("statuses = a1:%d a2:%d b1:%d n1:%d n2:%d, want 200 429 200 200 429",
					a1.Code, a2.Code, b1.Code, n1.Code, n2.Code)
			}
			wantBody(t, a2, rateLimitedBody)
			for key, want := range map[string]string{
				fmt.Sprintf("rlu:user-a:%s:%d", path, bucket):    "2",
				fmt.Sprintf("rlu:user-b:%s:%d", path, bucket):    "1",
				fmt.Sprintf("rlu:192.0.2.1:%s:%d", path, bucket): "2",
			} {
				if got := rdb.Get(ctx, key).Val(); got != want {
					t.Fatalf("counter %s = %q, want %q", key, got, want)
				}
			}
			if hits != 3 {
				t.Fatalf("handler reached %d times, want 3", hits)
			}
		}
	})
}

// Today both limiters let every request through when Redis cannot be reached. That is a
// deliberate availability choice (see the doc comment on RateLimit), pinned here so that a
// refactor cannot flip it to fail-closed by accident. It needs no running Redis.
func TestRateLimiters_FailOpenWhenRedisIsDown(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 300 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })

	for name, mw := range map[string]gin.HandlerFunc{
		"RateLimit":     RateLimit(rdb, 1, time.Hour),
		"RateLimitUser": RateLimitUser(rdb, 1, time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			path := "/rl-test/" + uuid.NewString()
			hits := 0
			r := limiterRouter(mw, path, &hits)
			for i := range 4 {
				if w := hitFrom(r, path, "192.0.2.1:1111", "user-a"); w.Code != http.StatusOK {
					t.Fatalf("request %d with Redis down: status %d, want 200 (fail-open)", i+1, w.Code)
				}
			}
			if hits != 4 {
				t.Fatalf("handler reached %d times, want 4", hits)
			}
		})
	}
}
