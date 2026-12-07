package hooks

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Hooks of billing that identity calls (D1). Each one is free on a self-hosted server.

// RememberTrial records, inside tx, that the account's email used a trial before its email changes or the
// account is deleted. Set by the billing package (D1).
var RememberTrial = func(ctx context.Context, tx *sql.Tx, userID id.ID) error { return nil }

// EnqueueCustomerEmails queues, inside tx, the Stripe customer email change of each workspace the account owns
// (the billing part of apply_email_change). Set by the billing package (D1).
var EnqueueCustomerEmails = func(ctx context.Context, tx *sql.Tx, userID id.ID, email string, now timestamp.Millis) error {
	return nil
}
