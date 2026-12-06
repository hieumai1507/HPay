package transfer

// Golden values for the engine's request hash (refactor plan, phase 1, "engineRequestHash golden").
//
// The hash is STORED in transactions.request_hash and compared on every replay of an
// Idempotency-Key. A change to how it is computed makes every retry of a request that is already
// in the database look like "same key, different payload" (ERR_IDEMPOTENCY_KEY_REUSED), so the
// literal values below must not change in a refactor, not even for a "harmless" cleanup such as
// reordering fields or normalising the service code in a new place.
//
// No database, no Redis.

import (
	"testing"

	"github.com/google/uuid"
)

func TestEngineRequestHash_GoldenValues(t *testing.T) {
	rid := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	for _, tc := range []struct {
		name string
		in   EngineRequestInput
		want string
	}{
		{"basic p2p", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400},
			"fb4b1ea362323f5010337fd3e763501dadfca4ca459f48cdd73c6663e6ec4708"},
		{"with a note", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400, Note: "lunch"},
			"073d91c024047ad49a8daa90314dc4cf2fb991ff92b74642099be1bef9fb2d8d"},
		{"receiver by id instead of phone", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverID: &rid, Amount: 400},
			"97cd70ac90131a0ee82e675eddc685cd058b27642104aca47b92aa6c5e87ecd0"},
		{"extra_params absent", EngineRequestInput{ServiceCode: "VAULT_SAVINGS", Amount: 100},
			"05cc2be658657f7dccb75eab2c3afa0028fbec5a8249c12731d0e6c4e583156c"},
		{"extra_params present but empty", EngineRequestInput{ServiceCode: "VAULT_SAVINGS", Amount: 100, ExtraParams: map[string]any{}},
			"d18ea16731cd46e05c289882570f1f1eeff581ec513cd6c1e3c45a78cf1facec"},
		{"extra_params with values", EngineRequestInput{ServiceCode: "VAULT_SAVINGS", Amount: 100, ExtraParams: map[string]any{"vault_id": "abc", "direction": "deposit"}},
			"8ed5a4d9c44311946754353bb43333a10dc322a8bdd3e9f5cd8ba8bd0075c042"},
		{"non-ASCII note", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400, Note: "cảm ơn"},
			"949c6ba74001e1e083fe7ce033b3aeb6640b3cfb9d052aa5a6ca2420dc53ad92"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := engineRequestHash(tc.in); got != tc.want {
				t.Fatalf("engineRequestHash = %s\n               want %s\nstored hashes would no longer match a retry", got, tc.want)
			}
		})
	}
}

// What the hash ignores or normalises: these inputs must hash identically, because a client may
// retry with a differently written but equivalent request.
func TestEngineRequestHash_EquivalentInputsShareAHash(t *testing.T) {
	base := EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400}
	want := engineRequestHash(base)
	for _, tc := range []struct {
		name string
		in   EngineRequestInput
	}{
		{"lower-case service code", EngineRequestInput{ServiceCode: "p2p_transfer", ReceiverPhone: "0911111111", Amount: 400}},
		{"padded service code", EngineRequestInput{ServiceCode: "  P2P_TRANSFER ", ReceiverPhone: "0911111111", Amount: 400}},
		{"empty service code means P2P_TRANSFER", EngineRequestInput{ServiceCode: "", ReceiverPhone: "0911111111", Amount: 400}},
		{"the idempotency key itself is not part of the hash", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400, Idempotency: "some-key"}},
		{"the sender is not part of the hash (the key is scoped per user instead)", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400, SenderUserID: uuid.New()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := engineRequestHash(tc.in); got != want {
				t.Fatalf("hash %s differs from the base %s", got, want)
			}
		})
	}

	a := engineRequestHash(EngineRequestInput{ServiceCode: "VAULT_SAVINGS", Amount: 100, ExtraParams: map[string]any{"vault_id": "abc", "direction": "deposit"}})
	b := engineRequestHash(EngineRequestInput{ServiceCode: "VAULT_SAVINGS", Amount: 100, ExtraParams: map[string]any{"direction": "deposit", "vault_id": "abc"}})
	if a != b {
		t.Fatal("extra_params must hash the same whatever the map order (json.Marshal sorts keys)")
	}
}

// What the hash MUST tell apart: each of these is a different request under the same key.
func TestEngineRequestHash_DifferentRequestsHashDifferently(t *testing.T) {
	rid := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	base := EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400, Note: "n"}
	seen := map[string]string{engineRequestHash(base): "base"}
	for _, tc := range []struct {
		name string
		in   EngineRequestInput
	}{
		{"another amount", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 401, Note: "n"}},
		{"another receiver phone", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0922222222", Amount: 400, Note: "n"}},
		{"another note", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400, Note: "m"}},
		{"another service", EngineRequestInput{ServiceCode: "MONEY_REQUEST", ReceiverPhone: "0911111111", Amount: 400, Note: "n"}},
		{"a receiver id as well", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", ReceiverID: &rid, Amount: 400, Note: "n"}},
		{"extra params", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "0911111111", Amount: 400, Note: "n", ExtraParams: map[string]any{"k": "v"}}},
		// the field boundary is length-prefixed: moving text from one field to the next changes the hash
		{"phone digits moved into the note", EngineRequestInput{ServiceCode: "P2P_TRANSFER", ReceiverPhone: "091111111", Amount: 400, Note: "1n"}},
	} {
		h := engineRequestHash(tc.in)
		if other, dup := seen[h]; dup {
			t.Fatalf("%q hashes like %q", tc.name, other)
		}
		seen[h] = tc.name
	}
}

// A missing extra_params and an empty one are different to the hash today (json null versus {}):
// a client that first sent no extra_params and retries with {} is told its key was reused.
// Recorded as-is: this is a quirk, not a rule anyone chose.
func TestEngineRequestHash_AbsentAndEmptyExtraParamsDiffer(t *testing.T) {
	absent := engineRequestHash(EngineRequestInput{ServiceCode: "VAULT_SAVINGS", Amount: 100})
	empty := engineRequestHash(EngineRequestInput{ServiceCode: "VAULT_SAVINGS", Amount: 100, ExtraParams: map[string]any{}})
	if absent == empty {
		t.Fatal("absent and empty extra_params used to hash differently; if this is intended, update the plan's quirk list")
	}
}
