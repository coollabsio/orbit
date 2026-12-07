package mailstore

// Received messages (mail_receipts, mail_receipt_recipients) and health test results, as written by
// the intake inside its transaction, and the list of receipts that need Retry.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// StuckReceiptMs: a `pending` receipt untouched this long without a waiting or running ingest job is stuck: the
// server stopped during its last attempt, so no job will finish it.
const StuckReceiptMs int64 = 60 * 60 * 1000

// failedListMax is the most receipts FailedReceipts lists.
const failedListMax int64 = 100

// stuckSQL is true for a stuck receipt r; $2 is the stuck cutoff. The ingest job's payload is
// {"receipt_id":"<id>"} (as written by the intake and by retry).
const stuckSQL = "(r.status = 'pending' AND r.updated_at <= $2 AND NOT EXISTS " +
	"(SELECT 1 FROM jobs j WHERE j.kind = 'mail.ingest' AND j.workspace_id = r.workspace_id " +
	"AND j.state IN ('queued', 'running') " +
	"AND j.payload_json = '{\"receipt_id\":\"' || r.id || '\"}'))"

// ReceiptProblem is why a receipt needs Retry.
type ReceiptProblem string

const (
	// Every ingest attempt failed.
	ReceiptProblemFailed ReceiptProblem = "failed"
	// Pending without an ingest job (see StuckReceiptMs).
	ReceiptProblemStuck ReceiptProblem = "stuck"
)

// FailedReceipt is a receipt that needs Retry.
type FailedReceipt struct {
	ID         id.ID
	Problem    ReceiptProblem
	MailFrom   *string
	Size       int64
	Error      *string
	Attempts   int64
	ReceivedAt timestamp.Millis
	UpdatedAt  timestamp.Millis
}

type FailedReceipts struct {
	// Count is all of them; Receipts holds the newest 100.
	Count    int64
	Receipts []FailedReceipt
	// Rejected is mail a provider accepted that Orbit could not deliver, newest 100 (no body was kept).
	Rejected []RejectedDelivery
}

// RejectedDelivery is one rejected delivery of a provider.
type RejectedDelivery struct {
	ProviderName string
	MailFrom     *string
	Recipient    string
	Reason       RejectReason
	ReceivedAt   timestamp.Millis
}

// IngestJob is the job that parses a receipt into messages and threads.
const IngestJob = "mail.ingest"

// MailIngestKind is mail.ingest: four at a time on the cluster, two of them for one workspace while another one
// waits; default retries.
func MailIngestKind() jobs.JobKind {
	return jobs.NewJobKind(IngestJob).WithConcurrencyLimit(4).WithWorkspaceLimit(2)
}

// NewReceipt is a receipt row: the sealed raw message is blob blobID, sealed with data key keyVersion.
type NewReceipt struct {
	ID          id.ID
	WorkspaceID id.ID
	Source      string
	BlobID      id.ID
	KeyVersion  int64
	RawSha256   string
	Size        int64
	MailFrom    *string
	PeerIP      string
	Helo        string
	TLS         *string
	Auth        string
}

// InsertReceipt is insert_receipt: a new pending receipt (the intake and the release write them).
func InsertReceipt(ctx context.Context, tx *sql.Tx, receipt *NewReceipt, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx,
		"INSERT INTO mail_receipts (id, workspace_id, source, blob_id, key_version, raw_sha256, size, "+
			"mail_from, peer_ip, helo, tls, auth, status, received_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 'pending', $13, $14)",
		receipt.ID.String(), receipt.WorkspaceID.String(), receipt.Source, receipt.BlobID.String(),
		receipt.KeyVersion, receipt.RawSha256, receipt.Size, receipt.MailFrom, receipt.PeerIP, receipt.Helo,
		receipt.TLS, receipt.Auth, int64(now), int64(now))
	return err
}

// InsertReceiptRecipient is one RCPT TO of a receipt; the same forward-path twice is stored once.
func InsertReceiptRecipient(ctx context.Context, tx *sql.Tx, receiptID, addressID id.ID, rcpt string) error {
	_, err := tx.ExecContext(ctx,
		"INSERT INTO mail_receipt_recipients (receipt_id, address_id, rcpt) VALUES ($1, $2, $3) "+
			"ON CONFLICT (receipt_id, rcpt) DO NOTHING",
		receiptID.String(), addressID.String(), rcpt)
	return err
}

// RecordHealthTest stores what a health test message showed (result is JSON). A test that is gone (its domain
// removed) is skipped.
func RecordHealthTest(ctx context.Context, tx *sql.Tx, testID id.ID, result string, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "UPDATE mail_health_tests SET result = $1, received_at = $2 WHERE id = $3",
		result, int64(now), testID.String())
	return err
}

// FailedReceipts is, for owners and admins, the failed and stuck receipts of the workspace, newest first.
func (s *Store) FailedReceipts(ctx context.Context, workspaceID, actorID id.ID) (FailedReceipts, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return FailedReceipts{}, err
	}
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return FailedReceipts{}, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return FailedReceipts{}, err
	}
	filter := "r.workspace_id = $1 AND (r.status = 'failed' OR " + stuckSQL + ")"
	cutoff := int64(now) - StuckReceiptMs
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_receipts r WHERE "+filter,
		workspaceID.String(), cutoff).Scan(&count); err != nil {
		return FailedReceipts{}, err
	}
	receipts, err := failedReceiptRows(ctx, tx,
		"SELECT r.id, r.status, r.mail_from, r.size, r.error, r.attempts, r.received_at, "+
			"r.updated_at FROM mail_receipts r WHERE "+filter+
			" ORDER BY r.received_at DESC, r.id DESC LIMIT $3",
		workspaceID.String(), cutoff, failedListMax)
	if err != nil {
		return FailedReceipts{}, err
	}
	rejected, err := rejectedDeliveryRows(ctx, tx, workspaceID)
	if err != nil {
		return FailedReceipts{}, err
	}
	if err := tx.Commit(); err != nil {
		return FailedReceipts{}, err
	}
	return FailedReceipts{Count: count, Receipts: receipts, Rejected: rejected}, nil
}

func failedReceiptRows(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]FailedReceipt, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	receipts := []FailedReceipt{}
	for rows.Next() {
		var receiptID, status string
		var receipt FailedReceipt
		var receivedAt, updatedAt int64
		if err := rows.Scan(&receiptID, &status, &receipt.MailFrom, &receipt.Size, &receipt.Error,
			&receipt.Attempts, &receivedAt, &updatedAt); err != nil {
			return nil, err
		}
		if receipt.ID, err = parseID(receiptID); err != nil {
			return nil, err
		}
		receipt.Problem = ReceiptProblemStuck
		if status == "failed" {
			receipt.Problem = ReceiptProblemFailed
		}
		receipt.ReceivedAt = timestamp.Millis(receivedAt)
		receipt.UpdatedAt = timestamp.Millis(updatedAt)
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

func rejectedDeliveryRows(ctx context.Context, tx *sql.Tx, workspaceID id.ID) ([]RejectedDelivery, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT p.name, r.mail_from, r.recipient, r.reason, r.received_at "+
			"FROM mail_rejected_deliveries r JOIN mail_providers p ON p.id = r.provider_id "+
			"WHERE r.workspace_id = $1 ORDER BY r.received_at DESC, r.id DESC LIMIT $2",
		workspaceID.String(), failedListMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rejected := []RejectedDelivery{}
	for rows.Next() {
		var delivery RejectedDelivery
		var reason string
		var receivedAt int64
		if err := rows.Scan(&delivery.ProviderName, &delivery.MailFrom, &delivery.Recipient, &reason,
			&receivedAt); err != nil {
			return nil, err
		}
		// an unknown reason is Invalid("reason").
		switch RejectReason(reason) {
		case RejectReasonUnknownAddress, RejectReasonWrongRoute, RejectReasonDomainUnavailable,
			RejectReasonMailboxSuspended:
			delivery.Reason = RejectReason(reason)
		default:
			return nil, Invalid("reason")
		}
		delivery.ReceivedAt = timestamp.Millis(receivedAt)
		rejected = append(rejected, delivery)
	}
	return rejected, rows.Err()
}
