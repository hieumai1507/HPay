package idor

import (
	"context"

	"testing"

	"github.com/google/uuid"

	"github.com/hieumai1507/hpay-backend/internal/vault"
	"github.com/hieumai1507/hpay-backend/test/testkit"
)

// newVault creates a vault for the user through the vault service and returns its id.
func newVault(t *testing.T, e *testkit.Env, userID uuid.UUID) (uuid.UUID, error) {
	t.Helper()
	v, err := vault.New(e.Pool).Create(context.Background(), userID, "idor vault", 0)
	if err != nil {
		return uuid.Nil, err
	}
	return v.ID, nil
}
