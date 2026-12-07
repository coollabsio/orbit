package mailstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// Store is MailRepository: every read and write of mail data.
type Store struct {
	database *db.Database
	uploads  *files.UploadService
	keys     *MailKeys
	// Seals DKIM private keys (associated data dkimAAD).
	appKey [32]byte
	// Orbit Cloud (ORBIT_CLOUD=true): a workspace starts on the `new` tier.
	cloud bool
	// Where file links point ({origin}/mail/f/{token}): the content origin, else the public origin. Empty: a
	// message with a link file is held (link_origin_missing).
	linkOrigin string
}

// NewStore makes the Store.
func NewStore(database *db.Database, uploads *files.UploadService, appKey [32]byte) *Store {
	return &Store{database: database, uploads: uploads, keys: NewMailKeys(database, appKey), appKey: appKey}
}

// WithLinkOrigin sets the origin of file links.
func (s *Store) WithLinkOrigin(origin string) *Store {
	s.linkOrigin = strings.TrimRight(origin, "/")
	return s
}

// WithCloud sets whether this is Orbit Cloud: a workspace without a send policy is then `new`, else `unlimited`,
// and no route sends directly from the server.
func (s *Store) WithCloud(cloud bool) *Store {
	s.cloud = cloud
	return s
}

func (s *Store) Cloud() bool                   { return s.cloud }
func (s *Store) Database() *db.Database        { return s.database }
func (s *Store) Uploads() *files.UploadService { return s.uploads }
func (s *Store) Keys() *MailKeys               { return s.keys }

// databaseNow reads the database time: the clock every server of the database shares.
func (s *Store) databaseNow(ctx context.Context) (timestamp.Millis, error) {
	return jobs.NewJobStore(s.database).DatabaseNow(ctx)
}

// DatabaseNow is database().database_now() for the routes.
func (s *Store) DatabaseNow(ctx context.Context) (timestamp.Millis, error) { return s.databaseNow(ctx) }

// AppKey is the app key, for keys derived from it (mail view URLs).
func (s *Store) AppKey() *[32]byte { return &s.appKey }

// BounceKey is the key of the bounce tokens in envelope senders (bounce+{token}@domain): HMAC-SHA256 of the label
// orbit-bounce-token-v1 with the app key.
func (s *Store) BounceKey() [32]byte {
	mac := hmac.New(sha256.New, s.appKey[:])
	mac.Write([]byte("orbit-bounce-token-v1"))
	var key [32]byte
	copy(key[:], mac.Sum(nil))
	return key
}

// ErrorKind is the variant of MailError.
type ErrorKind int

const (
	KindNotFound ErrorKind = iota
	KindForbidden
	KindConflict
	KindInvalid
	KindUnprocessable
	KindMessageTooLarge
	KindNotReady
	KindDraftSending
	KindQuotaExceeded
	KindRateLimited
	KindCrypto
)

// Error is a mail error. Database and upload errors are returned as they are:
// the routes answer them with the generic 500.
type Error struct {
	Kind ErrorKind
	// Code is the stable error code of Forbidden, Conflict and Unprocessable.
	Code string
	// Field is the field of Invalid.
	Field string
	// Limit and Size are the bytes of MessageTooLarge.
	Limit, Size int64
	// Reason is the reason of NotReady.
	Reason NotReadyReason
	// OutboundID is the send of DraftSending.
	OutboundID id.ID
}

func (e *Error) Error() string {
	switch e.Kind {
	case KindNotFound:
		return "mail resource was not found"
	case KindForbidden, KindConflict, KindUnprocessable:
		return e.Code
	case KindInvalid:
		return "mail input is invalid: " + e.Field
	case KindMessageTooLarge:
		return "the message is over the size limit"
	case KindNotReady:
		return "the domain cannot send yet"
	case KindDraftSending:
		return "the draft is being sent"
	case KindQuotaExceeded:
		return "the workspace is over its storage quota"
	case KindRateLimited:
		return "too many requests"
	case KindCrypto:
		return "mail data could not be decrypted"
	}
	return fmt.Sprintf("mail error %d", e.Kind)
}

// Is matches an error of the same kind and code, so errors.Is(err, ErrNotFound) and
// errors.Is(err, Conflict("label_exists")) work.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Kind == e.Kind && t.Code == e.Code && t.Field == e.Field
}

var (
	ErrNotFound      = &Error{Kind: KindNotFound}
	ErrQuotaExceeded = &Error{Kind: KindQuotaExceeded}
	// ErrRateLimited is too many downloads of a file link (a 429).
	ErrRateLimited = &Error{Kind: KindRateLimited}
	// ErrCrypto is a sealed value that did not open: another app key, other associated data or altered bytes.
	ErrCrypto = &Error{Kind: KindCrypto}
)

func Forbidden(code string) *Error { return &Error{Kind: KindForbidden, Code: code} }
func Conflict(code string) *Error  { return &Error{Kind: KindConflict, Code: code} }
func Invalid(field string) *Error  { return &Error{Kind: KindInvalid, Field: field} }

// Unprocessable is valid input that Orbit refuses, with a stable code (a 422).
func Unprocessable(code string) *Error { return &Error{Kind: KindUnprocessable, Code: code} }

// MessageTooLarge is a message over the send route's size limit (a 422 message_too_large).
func MessageTooLarge(limit, size int64) *Error {
	return &Error{Kind: KindMessageTooLarge, Limit: limit, Size: size}
}

// NotReady is a domain or mailbox that cannot send yet (a 409 send_not_ready).
func NotReady(reason NotReadyReason) *Error { return &Error{Kind: KindNotReady, Reason: reason} }

// DraftSending is the member's draft of the thread being sent (a 409 draft_sending); Undo opens it.
func DraftSending(outboundID id.ID) *Error {
	return &Error{Kind: KindDraftSending, OutboundID: outboundID}
}

// uploadError is From<UploadError> for MailError: the storage quota is QuotaExceeded, the rest stays.
func uploadError(err error) error {
	var quota *files.StorageQuotaExceededError
	if errors.As(err, &quota) {
		return ErrQuotaExceeded
	}
	return err
}

// NotReadyReason is why a domain cannot send yet (snake_case in JSON and in hold_reason).
type NotReadyReason string

const (
	// The domain is not verified.
	NotReadyDomainUnverified NotReadyReason = "domain_unverified"
	// The MX record of the last DNS check is not right, so replies could not arrive.
	NotReadyInboundNotLive NotReadyReason = "inbound_not_live"
	// No DKIM key is active: the record of the first key is not published yet.
	NotReadyDkimInactive NotReadyReason = "dkim_inactive"
	// Neither the domain nor the instance has a send route.
	NotReadyNoRoute NotReadyReason = "no_route"
	// The mailbox is suspended.
	NotReadyMailboxSuspended NotReadyReason = "mailbox_suspended"
)

// AsStr is the reason's code, also the hold_reason of a held message that is not ready at its release.
func (r NotReadyReason) AsStr() string { return string(r) }

// parseID reads an id: a stored or given id that does not parse names nothing.
func parseID(value string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, ErrNotFound
	}
	return parsed, nil
}

// millisPtr turns a nullable BIGINT column into an optional time.
func millisPtr(value sql.NullInt64) *timestamp.Millis {
	if !value.Valid {
		return nil
	}
	m := timestamp.Millis(value.Int64)
	return &m
}

// recordMailAudit is record_mail_audit: a successful mail change in the audit log.
func recordMailAudit(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, action, resourceType string,
	resourceID id.ID, requestID string, metadata any, now timestamp.Millis) error {
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: action, Outcome: audit.Success,
		ResourceType: resourceType, ResourceID: &resourceID, RequestID: requestID, Metadata: metadata, Now: now})
}

// manager returns the acting member when it may manage mail; ErrNotFound for an outsider,
// Forbidden("mail_forbidden") without mail.manage.
func manager(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID) (*policy.Actor, error) {
	actor, err := access.Actor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	if !actor.Can(policy.MailManage) {
		return nil, Forbidden("mail_forbidden")
	}
	return actor, nil
}
