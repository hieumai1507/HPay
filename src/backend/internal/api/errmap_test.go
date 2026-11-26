package api

// Characterization of the error contract in errmap.go (refactor plan, phase 1, test T-4).
//
// errTable is an ORDERED list: respondErr uses the first entry whose sentinel matches with
// errors.Is. The HTTP snapshot only reaches the errors an empty request can trigger; this
// test pins every row of the table (position, sentinel text, code, message, status) and
// the way respondErr resolves it, so a refactor that reorders rows, renames a code or
// changes a status fails here even if no endpoint test happens to reach that error.
//
// Refresh after an intended change:
//
//	scripts\test-backend.ps1 -GoArgs "./internal/api -run TestErrTable -count=1 -v -update-errtable"
//
// and review the diff of testdata/errtable.golden.json.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

var updateErrTable = flag.Bool("update-errtable", false, "rewrite testdata/errtable.golden.json")

type errRow struct {
	Index    int    `json:"index"`
	Sentinel string `json:"sentinel"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Status   int    `json:"status"`
	// ResolvedAs is what respondErr actually answers for this sentinel. It differs from
	// Code/Status only when an earlier row also matches the same error (a shadowed row).
	ResolvedAs string `json:"resolved_as"`
}

func respond(err error) (int, map[string]any) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	respondErr(c, err)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func TestErrTable_EveryRowIsPinned(t *testing.T) {
	rows := make([]errRow, 0, len(errTable))
	for i, e := range errTable {
		status, body := respond(e.match)
		rows = append(rows, errRow{
			Index: i, Sentinel: e.match.Error(),
			Code: e.out.Code, Message: e.out.Message, Status: e.out.Status,
			ResolvedAs: fmt.Sprintf("%d %v", status, body["code"]),
		})
	}
	got, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "errtable.golden.json")

	if *updateErrTable {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("updated %s (%d rows)", path, len(rows))
		return
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s is missing (%v): generate it with -update-errtable and review it", path, err)
	}
	var want []errRow
	if err := json.Unmarshal(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")), &want); err != nil {
		t.Fatalf("%s is not valid JSON: %v", path, err)
	}
	if reflect.DeepEqual(want, rows) {
		return
	}
	var diff []string
	n := max(len(want), len(rows))
	for i := 0; i < n && len(diff) < 20; i++ {
		switch {
		case i >= len(rows):
			diff = append(diff, fmt.Sprintf("  row %d REMOVED: %+v", i, want[i]))
		case i >= len(want):
			diff = append(diff, fmt.Sprintf("  row %d ADDED:   %+v", i, rows[i]))
		case want[i] != rows[i]:
			diff = append(diff, fmt.Sprintf("  row %d CHANGED\n      was: %+v\n      now: %+v", i, want[i], rows[i]))
		}
	}
	t.Fatalf("errTable changed (%d rows before, %d now). If intended, re-run with -update-errtable and review:\n%s",
		len(want), len(rows), strings.Join(diff, "\n"))
}

// A wrapped sentinel must resolve exactly like the bare one: callers wrap with %w.
func TestRespondErr_WrappedSentinelResolvesLikeTheBareOne(t *testing.T) {
	for i, e := range errTable {
		wantStatus, wantBody := respond(e.match)
		wrapped := fmt.Errorf("context from the service: %w", e.match)
		doubly := fmt.Errorf("outer: %w", wrapped)
		for _, err := range []error{wrapped, doubly} {
			status, body := respond(err)
			if status != wantStatus || !reflect.DeepEqual(body, wantBody) {
				t.Fatalf("row %d (%q): wrapped error answered %d %v, bare answered %d %v",
					i, e.match.Error(), status, body, wantStatus, wantBody)
			}
		}
	}
}

// An error that is not in the table is a 500 with a fixed body (no error text leaks).
func TestRespondErr_UnknownErrorIsAnOpaque500(t *testing.T) {
	status, body := respond(errors.New("connection to 10.0.0.5:5432 refused, password=hunter2"))
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", status)
	}
	want := map[string]any{"code": "ERR_INTERNAL", "message": "internal error", "request_id": ""}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("body = %v, want exactly %v (no error text may reach the client)", body, want)
	}
	if status2, _ := respond(nil); status2 != http.StatusInternalServerError {
		t.Fatalf("respondErr(nil) status = %d; pinned as 500 (nil matches no row)", status2)
	}
}

// respondValidation is the second error writer; pin its shape too.
func TestRespondValidation_Shape(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set("request_id", "rid-1")
	respondValidation(c, "bad input")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	want := map[string]any{"code": "ERR_VALIDATION", "message": "bad input", "request_id": "rid-1"}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("body = %v, want exactly %v", body, want)
	}
}
