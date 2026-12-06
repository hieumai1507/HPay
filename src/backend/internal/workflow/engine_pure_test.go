package workflow

// Characterization of the engine's pure helpers (no database): the definition parser, the retry and
// backoff arithmetic, the compensation flag and the three context helpers. The instance state machine
// itself is covered by integration_test.go and compensation_failure_test.go.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseSteps_Refusals(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string // substring of the error
	}{
		{"not json", `{`, "parse steps"},
		{"not an array", `{"name":"a"}`, "parse steps"},
		{"no steps", `[]`, "definition has no steps"},
		{"empty name", `[{"name":"","type":"auto","handler":"h"}]`, "step 0: empty name"},
		{"duplicate name", `[{"name":"a","type":"auto","handler":"h"},{"name":"a","type":"auto","handler":"h"}]`, `duplicate step name "a"`},
		{"auto step without a handler", `[{"name":"a","type":"auto"}]`, `auto step needs a handler`},
		{"unknown type", `[{"name":"a","type":"magic","handler":"h"}]`, `unknown type "magic"`},
		{"unknown on_failure", `[{"name":"a","type":"auto","handler":"h","on_failure":"explode"}]`, `unknown on_failure "explode"`},
		{"first step is a human approval", `[{"name":"a","type":"human_approval"},{"name":"b","type":"auto","handler":"h"}]`, "first step must be type auto"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps, err := ParseSteps([]byte(tc.json))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if steps != nil {
				t.Fatalf("steps = %v on a refused definition, want nil", steps)
			}
		})
	}
}

func TestParseSteps_AcceptsEveryPolicyAndTheHumanGate(t *testing.T) {
	raw := `[
	  {"name":"validate","type":"auto","handler":"VALIDATE","retry":3,"timeout_ms":5000,"on_failure":"fail"},
	  {"name":"approve","type":"human_approval"},
	  {"name":"move","type":"auto","handler":"MOVE_FUNDS","on_failure":"compensate"},
	  {"name":"notify","type":"auto","handler":"NOTIFY","on_failure":"manual"},
	  {"name":"done","type":"auto","handler":"CONFIRM"}
	]`
	steps, err := ParseSteps([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 5 {
		t.Fatalf("%d steps, want 5", len(steps))
	}
	if steps[0].Retry != 3 || steps[0].TimeoutMs != 5000 || steps[0].Handler != "VALIDATE" {
		t.Fatalf("first step fields not kept: %+v", steps[0])
	}
	if steps[1].Type != StepHumanApproval || steps[1].Handler != "" {
		t.Fatalf("human step = %+v", steps[1])
	}
	if got := StepIndex(steps, "move"); got != 2 {
		t.Fatalf("StepIndex(move) = %d, want 2", got)
	}
	if got := StepIndex(steps, "nope"); got != -1 {
		t.Fatalf("StepIndex(nope) = %d, want -1", got)
	}
}

func TestMaxRetry_AtLeastOneAttempt(t *testing.T) {
	for _, tc := range []struct{ retry, want int }{{-5, 1}, {0, 1}, {1, 1}, {2, 2}, {7, 7}} {
		if got := maxRetry(StepDef{Retry: tc.retry}); got != tc.want {
			t.Errorf("maxRetry(retry=%d) = %d, want %d", tc.retry, got, tc.want)
		}
	}
}

// 2^attempt seconds, capped at one minute.
func TestBackoffFor_DoublesAndCapsAtOneMinute(t *testing.T) {
	for _, tc := range []struct {
		attempt int
		want    time.Duration
	}{
		{1, 2 * time.Second}, {2, 4 * time.Second}, {3, 8 * time.Second}, {4, 16 * time.Second},
		{5, 32 * time.Second}, {6, 60 * time.Second}, {7, 60 * time.Second}, {30, 60 * time.Second},
	} {
		if got := backoffFor(tc.attempt); got != tc.want {
			t.Errorf("backoffFor(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestIsCompensatable_OnlyAnExplicitTrueInTheStepConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   bool
	}{
		{"no config", ``, false},
		{"compensatable true", `{"compensatable":true}`, true},
		{"compensatable false", `{"compensatable":false}`, false},
		{"other keys only", `{"timeout":5}`, false},
		{"a string, not a bool", `{"compensatable":"true"}`, false},
		{"not json", `{`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := StepDef{Name: "s"}
			if tc.config != "" {
				s.Config = json.RawMessage(tc.config)
			}
			if got := isCompensatable(s); got != tc.want {
				t.Fatalf("isCompensatable(%q) = %v, want %v", tc.config, got, tc.want)
			}
		})
	}
}

func TestIsRetryable_SeesThroughWrapping(t *testing.T) {
	inner := RetryableError{Err: errString("boom")}
	if !IsRetryable(inner) {
		t.Fatal("a RetryableError is retryable")
	}
	if IsRetryable(errString("boom")) {
		t.Fatal("a plain error is terminal")
	}
	if inner.Error() != "boom" {
		t.Fatalf("Error() = %q, want the wrapped message", inner.Error())
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestSetContextKey(t *testing.T) {
	out, err := setContextKey(nil, "a", 1)
	if err != nil || string(out) != `{"a":1}` {
		t.Fatalf("on an empty context: %s, %v", out, err)
	}
	out, err = setContextKey([]byte(`{"a":1,"b":"x"}`), "a", "new")
	if err != nil || string(out) != `{"a":"new","b":"x"}` {
		t.Fatalf("overwrite keeps the other keys: %s, %v", out, err)
	}
	if _, err := setContextKey([]byte(`{`), "a", 1); err == nil {
		t.Fatal("a corrupt context must be an error, not silently replaced")
	}
}

func TestGetContextSlice_TolerantReader(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current string
		want    []string
	}{
		{"missing key", `{"x":1}`, []string{}},
		{"strings", `{"q":["a","b"]}`, []string{"a", "b"}},
		{"non-strings are skipped", `{"q":["a",1,null,"b"]}`, []string{"a", "b"}},
		{"not an array", `{"q":"a"}`, []string{}},
		{"corrupt context", `{`, []string{}},
		{"empty", ``, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := getContextSlice([]byte(tc.current), "q")
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("getContextSlice(%q) = %#v, want %#v (never nil)", tc.current, got, tc.want)
			}
		})
	}
}

func TestMergeContext(t *testing.T) {
	merged, err := mergeContext([]byte(`{"a":1,"b":2}`), json.RawMessage(`{"context":{"b":3,"c":4}}`))
	if err != nil || string(merged) != `{"a":1,"b":3,"c":4}` {
		t.Fatalf("output keys overwrite and add: %s, %v", merged, err)
	}
	merged, err = mergeContext(nil, nil)
	if err != nil || string(merged) != `{}` {
		t.Fatalf("nothing plus nothing: %s, %v", merged, err)
	}
	merged, err = mergeContext([]byte(`{"a":1}`), json.RawMessage(`{}`))
	if err != nil || string(merged) != `{"a":1}` {
		t.Fatalf("an output without context changes nothing: %s, %v", merged, err)
	}
	if _, err := mergeContext([]byte(`{`), nil); err == nil {
		t.Fatal("a corrupt current context must be an error")
	}
	if _, err := mergeContext([]byte(`{}`), json.RawMessage(`{`)); err == nil {
		t.Fatal("a corrupt step output must be an error")
	}
}

func TestOrEmptyAndTruncate(t *testing.T) {
	if got := orEmpty(nil); got == nil || len(got) != 0 {
		t.Fatalf("orEmpty(nil) = %#v, want an empty non-nil map", got)
	}
	m := map[string]any{"k": 1}
	if got := orEmpty(m); !reflect.DeepEqual(got, m) {
		t.Fatalf("orEmpty(m) = %#v, want m", got)
	}
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{{"abc", 5, "abc"}, {"abc", 3, "abc"}, {"abcdef", 3, "abc"}, {"", 0, ""}} {
		if got := truncate(tc.in, tc.n); got != tc.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}
