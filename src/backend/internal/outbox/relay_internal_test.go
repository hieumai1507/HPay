package outbox

// Characterization of the outbox wire contract (refactor plan, phase 1, outbox group).
// destinationStream and relayBatch are unexported, so this part lives inside the package.
// It needs no database and no Redis.

import (
	"testing"

	"github.com/hieumai1507/hpay-backend/internal/workflow"
)

// The names below are a contract with every consumer and with the Redis data that already
// exists on a running system: renaming one orphans events that are already in a stream.
func TestWireNamesAreFrozen(t *testing.T) {
	if workflow.EventStepStart != "workflow.step.start" {
		t.Fatalf("EventStepStart = %q", workflow.EventStepStart)
	}
	if workflow.EventStepResult != "workflow.step.result" {
		t.Fatalf("EventStepResult = %q", workflow.EventStepResult)
	}
	if workflow.EventsStream != "wf:events" {
		t.Fatalf("EventsStream = %q", workflow.EventsStream)
	}
	if got := workflow.StepStream("wallet"); got != "wf:steps:wallet" {
		t.Fatalf("StepStream(wallet) = %q", got)
	}
	if relayBatch != 100 {
		t.Fatalf("relayBatch = %d, want 100 (a full batch makes Run drain again at once)", relayBatch)
	}
}

func TestDestinationStream(t *testing.T) {
	for _, tc := range []struct {
		name      string
		eventType string
		payload   string
		want      string
	}{
		{"step start goes to the handler's own stream", workflow.EventStepStart, `{"handler":"wallet"}`, "wf:steps:wallet"},
		{"other payload fields are ignored", workflow.EventStepStart, `{"instance_id":"x","step":"MOVE_FUNDS","handler":"kyc_scorer","attempt":3}`, "wf:steps:kyc_scorer"},
		{"a handler name is not validated or normalised", workflow.EventStepStart, `{"handler":"Weird Name:1"}`, "wf:steps:Weird Name:1"},
		{"step start with an empty handler falls back to wf:events", workflow.EventStepStart, `{"handler":""}`, "wf:events"},
		{"step start without a handler falls back to wf:events", workflow.EventStepStart, `{}`, "wf:events"},
		{"step start with invalid json falls back to wf:events", workflow.EventStepStart, `not json`, "wf:events"},
		{"step start with a non-string handler falls back to wf:events", workflow.EventStepStart, `{"handler":5}`, "wf:events"},
		{"step start with a json array falls back to wf:events", workflow.EventStepStart, `[]`, "wf:events"},
		{"step start with a json string falls back to wf:events", workflow.EventStepStart, `"wallet"`, "wf:events"},
		{"results always go to wf:events, even with a handler field", workflow.EventStepResult, `{"handler":"wallet"}`, "wf:events"},
		{"any other event type goes to wf:events", "approval.finalized", `{"handler":"wallet"}`, "wf:events"},
		{"an empty event type goes to wf:events", "", `{"handler":"wallet"}`, "wf:events"},
		{"the event type match is exact (case matters)", "Workflow.Step.Start", `{"handler":"wallet"}`, "wf:events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := destinationStream(tc.eventType, []byte(tc.payload)); got != tc.want {
				t.Fatalf("destinationStream(%q, %s) = %q, want %q", tc.eventType, tc.payload, got, tc.want)
			}
		})
	}
	if got := destinationStream(workflow.EventStepStart, nil); got != "wf:events" {
		t.Fatalf("a nil payload must fall back to wf:events, got %q", got)
	}
}
