package api

// BUG-0024: an unmapped error became a bare 500 "internal error" and its cause was written nowhere, so a 5xx
// in production could not be traced (the matrix-read failure of BUG-0022 now surfaces exactly this way).
// The cause must reach the server log, tied to the request id, and must NEVER reach the client.

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/hieumai1507/hpay-backend/internal/wallet"
)

func errorLogRouter(buf *bytes.Buffer, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(requestID(), accessLog(slog.New(slog.NewJSONHandler(buf, nil))))
	r.GET("/x", handler)
	return r
}

func TestAccessLog_AnUnmappedErrorIsLoggedWithTheRequestIDAndNotSentToTheClient(t *testing.T) {
	const secretish = "pq: connection to 10.1.2.3:5432 refused (user=hpay)"
	var buf bytes.Buffer
	r := errorLogRouter(&buf, func(c *gin.Context) { respondErr(c, errors.New(secretish)) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Request-Id", "req-123")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if strings.Contains(w.Body.String(), "10.1.2.3") || strings.Contains(w.Body.String(), "refused") {
		t.Fatalf("the client body leaks the cause: %s", w.Body)
	}
	log := buf.String()
	if !strings.Contains(log, `"request_id":"req-123"`) || !strings.Contains(log, secretish) {
		t.Fatalf("the log line must carry the request id and the cause, got: %s", log)
	}
	if !strings.Contains(log, `"error":`) {
		t.Fatalf("the cause must be in an error field, got: %s", log)
	}
}

// A mapped domain error is an expected answer (4xx): it must not add an error field or noise.
func TestAccessLog_AMappedErrorAddsNoErrorField(t *testing.T) {
	var buf bytes.Buffer
	r := errorLogRouter(&buf, func(c *gin.Context) { respondErr(c, wallet.ErrAmountInvalid) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Code == http.StatusInternalServerError {
		t.Fatalf("a mapped error answered 500: %s", w.Body)
	}
	if strings.Contains(buf.String(), `"error"`) {
		t.Fatalf("a mapped error was logged as an error: %s", buf.String())
	}
}

func TestAccessLog_ASuccessfulRequestHasNoErrorField(t *testing.T) {
	var buf bytes.Buffer
	r := errorLogRouter(&buf, func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	if strings.Contains(buf.String(), `"error"`) || !strings.Contains(buf.String(), `"status":204`) {
		t.Fatalf("unexpected log line: %s", buf.String())
	}
}
