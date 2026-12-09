// Package mailintake is the only way a received message enters
// Orbit (spec §4.2, §4.3). The listener calls Accept and replies 250 only when it returns no error.
//
// The raw message is sealed with each recipient workspace's data key (associated data mail-raw:<receipt_id>)
// and installed as a blob before the write transaction; the blob row, the receipt with its recipients and the
// mail.ingest job are written in one immediate transaction for all workspaces. Any failure rolls back every
// workspace, so the reply is all or nothing. A health test recipient gets no receipt: its result is recorded in
// the same transaction. A bounce recipient gets no receipt either: the delivery status notification is applied
// to its sent recipient before anything else is stored, and the bytes are dropped.
//
// The development seed is in seed.go.
package mailintake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/smtp"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// SourceKind is how a message arrived.
type SourceKind int

const (
	// SourceSmtp is Orbit's SMTP listener.
	SourceSmtp SourceKind = iota
	// SourceProvider is a provider's webhook (provider intake).
	SourceProvider
	// SourceLocal is a message sent by a mailbox of this instance to one of its own domains (local delivery,
	// spec D11): no SMTP peer and no checks. The receipt's auth is {"local":true}.
	SourceLocal
)

// Source is how a message arrived; Provider is set for SourceProvider.
type Source struct {
	Kind     SourceKind
	Provider mailstore.ProviderKind
}

// AsStr is the stored name.
func (s Source) AsStr() string {
	switch s.Kind {
	case SourceSmtp:
		return "smtp"
	case SourceLocal:
		return "local"
	}
	return string(s.Provider)
}

// RecipientKind is the variant of Recipient.
type RecipientKind int

const (
	RecipientMailbox RecipientKind = iota
	RecipientHealthTest
	// RecipientBounce is a valid bounce address: the message is a delivery status notification for this sent
	// recipient (spec §5.7). It is applied and dropped, never stored.
	RecipientBounce
)

// Recipient is one accepted RCPT TO (from RecipientLookup). Rcpt is the address as sent, with its +tag.
type Recipient struct {
	Kind RecipientKind
	// Mailbox.
	WorkspaceID id.ID
	AddressID   id.ID
	// HealthTest.
	TestID id.ID
	// Bounce.
	RecipientID id.ID
	Rcpt        string
}

// InboundMessage is the adapter contract (spec §4.2).
type InboundMessage struct {
	Source Source
	// Raw is the message as received (dot-unstuffed, CRLF line ends), with Orbit's own trace headers.
	Raw []byte
	// TraceLen is the length of the trace headers Orbit put in front of Raw. The dedupe hash skips them.
	TraceLen int
	// MailFrom is nil for the null sender <>.
	MailFrom   *string
	Recipients []Recipient
	PeerIP     netip.Addr
	Helo       string
	TLS        *smtp.TlsInfo
	Auth       mail.AuthOutcome
}

// Errors of Accept. The listener replies 451 4.3.0, 452 4.2.2 and 552 5.3.4.
var (
	ErrQuotaExceeded = errors.New("a recipient workspace is over its storage quota")
	ErrTooLarge      = errors.New("the message is over the size limit")
)

// TemporaryError is IntakeError::Temporary: the blob store, the database or the commit failed; the sender
// retries.
type TemporaryError struct{ Text string }

func (e *TemporaryError) Error() string { return "the message could not be stored: " + e.Text }

// intakeError is From<MailError> etc. for IntakeError.
func intakeError(err error) error {
	var quota *files.StorageQuotaExceededError
	if errors.Is(err, mailstore.ErrQuotaExceeded) || errors.As(err, &quota) {
		return ErrQuotaExceeded
	}
	if errors.Is(err, ErrTooLarge) {
		return err
	}
	return &TemporaryError{Text: MailErrorText(err)}
}

// MailErrorText is the Display of a MailError: a database error is "mail repository is unavailable", a mail or
// upload error its own text.
func MailErrorText(err error) string {
	var mailErr *mailstore.Error
	if errors.As(err, &mailErr) || IsUploadError(err) {
		return err.Error()
	}
	return "mail repository is unavailable"
}

// IsUploadError reports whether err comes from the file store, as opposed to the database.
func IsUploadError(err error) bool {
	var ioErr *files.IOError
	var s3Err *files.S3Error
	var unsafeKey *files.UnsafeStorageKeyError
	var tooLarge *files.FileTooLargeError
	return errors.As(err, &ioErr) || errors.As(err, &s3Err) || errors.As(err, &unsafeKey) || errors.As(err, &tooLarge)
}

// MailIntake stores received messages.
type MailIntake struct {
	repo            *mailstore.Store
	maxMessageBytes uint64
}

// New: maxMessageBytes is MailConfig.MaxMessageBytes.
func New(repo *mailstore.Store, maxMessageBytes uint64) *MailIntake {
	return &MailIntake{repo: repo, maxMessageBytes: maxMessageBytes}
}

type workspaceRecipients struct {
	workspaceID id.ID
	addresses   []struct {
		addressID id.ID
		rcpt      string
	}
}

// group is the mailbox recipients by workspace (first-appearance order), the health test ids and the bounce
// recipients.
func group(recipients []Recipient) ([]workspaceRecipients, []id.ID, []id.ID) {
	var workspaces []workspaceRecipients
	var tests, bounces []id.ID
	contains := func(list []id.ID, v id.ID) bool {
		for _, x := range list {
			if x == v {
				return true
			}
		}
		return false
	}
	for _, r := range recipients {
		switch r.Kind {
		case RecipientMailbox:
			entry := struct {
				addressID id.ID
				rcpt      string
			}{r.AddressID, r.Rcpt}
			found := false
			for i := range workspaces {
				if workspaces[i].workspaceID == r.WorkspaceID {
					workspaces[i].addresses = append(workspaces[i].addresses, entry)
					found = true
					break
				}
			}
			if !found {
				workspaces = append(workspaces, workspaceRecipients{workspaceID: r.WorkspaceID,
					addresses: []struct {
						addressID id.ID
						rcpt      string
					}{entry}})
			}
		case RecipientHealthTest:
			if !contains(tests, r.TestID) {
				tests = append(tests, r.TestID)
			}
		case RecipientBounce:
			if !contains(bounces, r.RecipientID) {
				bounces = append(bounces, r.RecipientID)
			}
		}
	}
	return workspaces, tests, bounces
}

type sealedBlob struct {
	receiptID  id.ID
	keyVersion int64
	prepared   *files.PreparedBlob
}

// Accept stores the message durably: one receipt for each recipient workspace (in the order the workspaces first
// appear), each with its own sealed blob and mail.ingest job. It returns the receipt ids (empty when only health
// tests or bounces were addressed).
func (m *MailIntake) Accept(ctx context.Context, message InboundMessage) ([]id.ID, error) {
	if uint64(len(message.Raw)) > m.maxMessageBytes {
		return nil, ErrTooLarge
	}
	workspaces, tests, bounces := group(message.Recipients)
	if len(bounces) > 0 {
		// First, so a failure stores nothing and the sender retries; applying a DSN again changes nothing.
		now, err := m.repo.DatabaseNow(ctx)
		if err != nil {
			return nil, intakeError(err)
		}
		if reports, ok := mail.ParseDsn(message.Raw); ok {
			for _, recipientID := range bounces {
				if _, err := m.repo.ProcessDsn(ctx, recipientID, reports, now); err != nil {
					return nil, intakeError(err)
				}
			}
		}
	}
	if len(workspaces) == 0 && len(tests) == 0 {
		return []id.ID{}, nil
	}
	size := int64(len(message.Raw))
	received := message.Raw
	if message.TraceLen <= len(received) {
		received = received[message.TraceLen:]
	}
	sum := sha256.Sum256(received)
	rawSHA256 := hex.EncodeToString(sum[:])
	var tlsJSON *string
	if message.TLS != nil {
		text, _ := jsonx.Marshal(message.TLS)
		s := string(text)
		tlsJSON = &s
	}
	var auth string
	if message.Source.Kind == SourceLocal {
		auth = `{"local":true}`
	} else {
		text, _ := jsonx.Marshal(message.Auth)
		auth = string(text)
	}
	peerIP := message.PeerIP.String()

	database := m.repo.Database()
	finalization, err := m.repo.Uploads().BeginFinalization(ctx)
	if err != nil {
		return nil, intakeError(err)
	}
	defer finalization.Close()
	// Each workspace's sealed blob goes to the store before the write transaction: the store can be slow, and
	// nothing may wait for it under the write lock.
	type key struct {
		version int64
		key     [32]byte
	}
	keys := make([]key, 0, len(workspaces))
	if len(workspaces) > 0 {
		tx, err := database.ImmediateTransaction(ctx)
		if err != nil {
			return nil, intakeError(err)
		}
		for _, w := range workspaces {
			version, k, err := m.repo.Keys().Current(ctx, tx, w.workspaceID)
			if err != nil {
				_ = tx.Rollback()
				return nil, intakeError(err)
			}
			keys = append(keys, key{version, k})
		}
		if err := tx.Commit(); err != nil {
			return nil, intakeError(err)
		}
	}
	var sealed []sealedBlob
	receipts, err := func() ([]id.ID, error) {
		for i, w := range workspaces {
			receiptID := id.New()
			blob, err := mailstore.SealBlob(&keys[i].key, mailstore.ReceiptAAD(receiptID), message.Raw)
			if err != nil {
				return nil, err
			}
			prepared, err := finalization.PrepareBytes(ctx, w.workspaceID, blob)
			if err != nil {
				return nil, err
			}
			sealed = append(sealed, sealedBlob{receiptID, keys[i].version, prepared})
		}
		now, err := m.repo.DatabaseNow(ctx)
		if err != nil {
			return nil, err
		}
		tx, err := database.ImmediateTransaction(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		receipts := make([]id.ID, 0, len(workspaces))
		for i, w := range workspaces {
			s := sealed[i]
			blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, s.prepared)
			if err != nil {
				return nil, err
			}
			if err := mailstore.InsertReceipt(ctx, tx, &mailstore.NewReceipt{
				ID: s.receiptID, WorkspaceID: w.workspaceID, Source: message.Source.AsStr(), BlobID: blob.ID,
				KeyVersion: s.keyVersion, RawSha256: rawSHA256, Size: size, MailFrom: message.MailFrom,
				PeerIP: peerIP, Helo: message.Helo, TLS: tlsJSON, Auth: auth,
			}, now); err != nil {
				return nil, err
			}
			for _, a := range w.addresses {
				if err := mailstore.InsertReceiptRecipient(ctx, tx, s.receiptID, a.addressID, a.rcpt); err != nil {
					return nil, err
				}
			}
			payload, _ := jsonx.Marshal(map[string]string{"receipt_id": s.receiptID.String()})
			job := jobs.NewJob(mailstore.MailIngestKind(), payload, now).WithWorkspace(w.workspaceID.String())
			if _, err := jobs.EnqueueIn(ctx, tx, job); err != nil {
				return nil, err
			}
			receipts = append(receipts, s.receiptID)
		}
		if len(tests) > 0 {
			result := sortedJSON(healthResult{PeerIP: peerIP, Helo: message.Helo, MailFrom: message.MailFrom,
				Size: size, TLS: message.TLS, Auth: message.Auth})
			for _, testID := range tests {
				if err := mailstore.RecordHealthTest(ctx, tx, testID, result, now); err != nil {
					return nil, err
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return receipts, nil
	}()
	if err != nil {
		// The sender retries a refused message, and each try seals new bytes: without this, the blobs of the tries
		// would count toward the workspaces' storage for a day.
		for _, s := range sealed {
			finalization.Abandon(ctx, s.prepared)
		}
		return nil, intakeError(err)
	}
	return receipts, nil
}

// healthResult is the JSON of a health test result (keys sorted).
type healthResult struct {
	Auth     mail.AuthOutcome `json:"auth"`
	Helo     string           `json:"helo"`
	MailFrom *string          `json:"mail_from"`
	PeerIP   string           `json:"peer_ip"`
	Size     int64            `json:"size"`
	TLS      *smtp.TlsInfo    `json:"tls"`
}

// sortedJSON is a JSON value with the keys of every object sorted, nested structs included.
func sortedJSON(value any) string {
	text, _ := jsonx.Marshal(value)
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	var tree any
	_ = decoder.Decode(&tree)
	sorted, _ := jsonx.Marshal(tree)
	return string(sorted)
}
