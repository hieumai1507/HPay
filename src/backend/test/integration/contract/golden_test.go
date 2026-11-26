package contract

// Normalisation and golden-file helpers for the HTTP contract snapshot.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// update rewrites the golden files instead of comparing against them:
//
//	scripts\test-backend.ps1 -Db <name> -GoArgs "./test/integration/contract -count=1 -v -update"
//
// Review the diff of testdata/ like any other change: every line that moves is a change in
// what the API returns.
var update = flag.Bool("update", false, "rewrite the contract golden files")

const zeroUUID = "00000000-0000-0000-0000-000000000000"

var (
	uuidRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	tsRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)
	jwtRe  = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
)

// opaqueKeys are fields whose value changes on every call (signatures, tokens, one-time
// codes). Their presence and type are part of the contract, their value is not.
//
// payload and signature belong to GET /v1/users/me/qr: the payload embeds the user id and
// an expiry derived from the clock, so both change on every run.
var opaqueKeys = map[string]bool{"payload": true, "signature": true}

// normalizer replaces everything that differs between runs with a stable placeholder:
// uuids become <uuid:N> numbered by first appearance in ONE response, timestamps become
// <timestamp>, JWTs become <jwt>.
type normalizer struct{ uuids map[string]int }

func newNormalizer() *normalizer { return &normalizer{uuids: map[string]int{}} }

func (n *normalizer) str(s string) string {
	if tsRe.MatchString(s) {
		return "<timestamp>"
	}
	s = jwtRe.ReplaceAllString(s, "<jwt>")
	return uuidRe.ReplaceAllStringFunc(s, func(u string) string {
		u = strings.ToLower(u)
		if u == zeroUUID {
			return "<zero-uuid>"
		}
		id, ok := n.uuids[u]
		if !ok {
			id = len(n.uuids) + 1
			n.uuids[u] = id
		}
		return fmt.Sprintf("<uuid:%d>", id)
	})
}

func (n *normalizer) walk(v any) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys) // numbering of uuids must not depend on map order
		out := make(map[string]any, len(x))
		for _, k := range keys {
			switch s := x[k].(type) {
			case string:
				switch {
				case k == "request_id" && s != "":
					out[k] = "<request-id>"
				case opaqueKeys[k] && s != "":
					out[k] = "<opaque>"
				default:
					out[k] = n.str(s)
				}
			default:
				out[k] = n.walk(x[k])
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = n.walk(x[i])
		}
		return out
	case string:
		return n.str(x)
	default:
		return v // numbers (json.Number), bool, nil
	}
}

// normalizeBody turns a raw response body into a comparable value.
func normalizeBody(raw []byte) any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "<empty>"
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		text := string(raw)
		if len(text) > 160 {
			text = text[:160] + "..."
		}
		return map[string]any{"_raw": newNormalizer().str(text)}
	}
	return newNormalizer().walk(v)
}

func marshalGolden(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep <uuid:1> readable
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// roundTrip makes got comparable with a decoded golden file (same Go types).
func roundTrip(t *testing.T, v any) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(marshalGolden(v)))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	return out
}

// checkGolden compares got with testdata/<name>.golden.json (or rewrites it with -update).
func checkGolden(t *testing.T, name string, got any) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden.json")
	data := marshalGolden(got)

	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("updated %s", path)
		return
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s is missing (%v). Generate it with -update and review it.", path, err)
	}
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")) // a Windows checkout may have CRLF
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var wantAny any
	if err := dec.Decode(&wantAny); err != nil {
		t.Fatalf("%s is not valid JSON: %v", path, err)
	}
	if reflect.DeepEqual(wantAny, roundTripAny(t, got)) {
		return
	}

	// Report WHICH entries changed instead of dumping both files.
	want, _ := wantAny.(map[string]any)
	gotMap := roundTrip(t, got)
	var lines []string
	keys := map[string]bool{}
	for k := range want {
		keys[k] = true
	}
	for k := range gotMap {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		w, inWant := want[k]
		g, inGot := gotMap[k]
		switch {
		case !inGot:
			lines = append(lines, fmt.Sprintf("  REMOVED  %s", k))
		case !inWant:
			lines = append(lines, fmt.Sprintf("  ADDED    %s  -> %s", k, compact(g)))
		case !reflect.DeepEqual(w, g):
			lines = append(lines, fmt.Sprintf("  CHANGED  %s\n      was: %s\n      now: %s", k, compact(w), compact(g)))
		}
	}
	const maxShown = 25
	shown := lines
	if len(shown) > maxShown {
		shown = append(append([]string{}, lines[:maxShown]...), fmt.Sprintf("  ... and %d more", len(lines)-maxShown))
	}
	t.Fatalf("HTTP contract changed in %s (%d entries differ). If this is intended, re-run with -update and review the diff:\n%s",
		path, len(lines), strings.Join(shown, "\n"))
}

func roundTripAny(t *testing.T, v any) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(marshalGolden(v)))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	return out
}

func compact(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	s := strings.TrimSpace(buf.String())
	if len(s) > 500 {
		s = s[:500] + "..."
	}
	return s
}
