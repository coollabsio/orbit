package mailstore

// Large files sent as links (spec §5.9, U14). At release a draft file marked as_link gets one
// mail_file_links row in the release transaction. The token is 32 random bytes (URL-safe base64); only its
// SHA-256 is stored, so the database cannot tell anyone the URL. The message gets a block with the file's name,
// size, expiry date and URL.
//
// The download (GET {content origin}/mail/f/{token}) is public. OpenLink answers ErrNotFound for an unknown,
// expired or revoked token alike, counts every try per client address and every download per link (the
// rate_limit_windows table, so every server of a database shares the counts), and counts the download once the
// file is open. The bytes are the uploaded file's: upload blobs are stored as they came (only mail's raw messages
// are sealed), so the route streams the blob's reader as it is. The Sent copy of the message keeps no token in
// its text or search row (the release masks the URLs): the stored hash is the only trace of a token outside the
// sealed raw message.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// LinkDayLimit is the downloads of one link in a day.
const LinkDayLimit int64 = 1000

// LinkIPMinuteLimit is the tries from one client address in a minute (known or unknown tokens).
const LinkIPMinuteLimit int64 = 60

const (
	linksDayMinutes int64 = 24 * 60
	linksDayMS            = linksDayMinutes * 60_000
	// linksTokenMax is the longest token looked up (a real one has 43 characters).
	linksTokenMax = 64
)

// FileLink is a file link of a sent message.
type FileLink struct {
	ID        id.ID
	Filename  string
	Size      int64
	ExpiresAt timestamp.Millis
	// URL is {origin}/mail/f/{token}; empty when the link was opened by its token.
	URL string
}

// MailFileLinkView is a link as the sender of the message sees it.
type MailFileLinkView struct {
	ID        id.ID            `json:"id"`
	Filename  string           `json:"filename"`
	Size      int64            `json:"size"`
	ExpiresAt timestamp.Millis `json:"expires_at"`
	Revoked   bool             `json:"revoked"`
	Downloads int64            `json:"downloads"`
}

// plannedLink is a link made before the release transaction, so that its URL is in the signed message.
type plannedLink struct {
	id        id.ID
	blobID    string
	filename  string
	size      int64
	token     string
	expiresAt timestamp.Millis
	url       string
}

func newPlannedLink(origin, blobID, filename string, size int64, expiresAt timestamp.Millis) plannedLink {
	token := identity.GenerateOpaqueToken()
	return plannedLink{
		id:        id.New(),
		url:       strings.TrimRight(origin, "/") + "/mail/f/" + token,
		blobID:    blobID,
		filename:  filename,
		size:      size,
		token:     token,
		expiresAt: expiresAt,
	}
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// linkExpiry is the expiry of a link made at now under a policy of days.
func linkExpiry(now timestamp.Millis, days int64) timestamp.Millis {
	return timestamp.Millis(int64(now) + min(max(days, 1), 365)*linksDayMS)
}

// humanSize is `1.5 MB`, `300 KB`, `12 B` (decimal units).
func humanSize(bytes int64) string {
	bytes = max(bytes, 0)
	value := float64(bytes)
	switch {
	case bytes >= 1_000_000_000:
		return strconv.FormatFloat(value/1e9, 'f', 1, 64) + " GB"
	case bytes >= 1_000_000:
		return strconv.FormatFloat(value/1e6, 'f', 1, 64) + " MB"
	case bytes >= 1000:
		return strconv.FormatFloat(value/1e3, 'f', 0, 64) + " KB"
	}
	return strconv.FormatInt(bytes, 10) + " B"
}

// createLinksFor inserts the links of released message outboundID.
func createLinksFor(ctx context.Context, tx *sql.Tx, workspaceID, outboundID id.ID, links []plannedLink,
	now timestamp.Millis) ([]FileLink, error) {
	made := make([]FileLink, 0, len(links))
	for _, link := range links {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO mail_file_links (id, workspace_id, outbound_id, blob_id, filename, size, "+
				"token_sha256, expires_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
			link.id.String(), workspaceID.String(), outboundID.String(), link.blobID, link.filename, link.size,
			tokenHash(link.token), int64(link.expiresAt), int64(now)); err != nil {
			return nil, err
		}
		made = append(made, FileLink{ID: link.id, Filename: link.filename, Size: link.size,
			ExpiresAt: link.expiresAt, URL: link.url})
	}
	return made, nil
}

// senderLink is one link of senderLinks with the message (mail_messages.id) it belongs to.
type senderLink struct {
	messageID string
	view      MailFileLinkView
}

// senderLinks is the links of the messages of threadID that membershipID sent, by message.
func senderLinks(ctx context.Context, tx *sql.Tx, membershipID, threadID id.ID) ([]senderLink, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT o.message_id, l.id, l.filename, l.size, l.expires_at, l.revoked_at, l.downloads "+
			"FROM mail_file_links l JOIN mail_outbound o ON o.id = l.outbound_id "+
			"JOIN mail_thread_messages tm ON tm.message_id = o.message_id "+
			"WHERE tm.thread_id = $1 AND o.membership_id = $2 ORDER BY l.created_at, l.id",
		threadID.String(), membershipID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := []senderLink{}
	for rows.Next() {
		var link senderLink
		var linkID string
		var expiresAt int64
		var revokedAt *int64
		if err := rows.Scan(&link.messageID, &linkID, &link.view.Filename, &link.view.Size, &expiresAt,
			&revokedAt, &link.view.Downloads); err != nil {
			return nil, err
		}
		if link.view.ID, err = parseID(linkID); err != nil {
			return nil, err
		}
		link.view.ExpiresAt = timestamp.Millis(expiresAt)
		link.view.Revoked = revokedAt != nil
		links = append(links, link)
	}
	return links, rows.Err()
}

// linkHit counts one hit on bucket in the window ending at windowMinute; false over limit.
func (s *Store) linkHit(ctx context.Context, bucket string, windowMinute, limit int64) (bool, error) {
	var hits int64
	err := s.database.Pool().QueryRowContext(ctx,
		"INSERT INTO rate_limit_windows (bucket, window_minute, hits) VALUES ($1, $2, 1) "+
			"ON CONFLICT (bucket, window_minute) DO UPDATE SET hits = rate_limit_windows.hits + 1 "+
			"RETURNING hits",
		bucket, windowMinute).Scan(&hits)
	if err != nil {
		return false, err
	}
	return hits <= limit, nil
}

// linksFloorDiv is i64::div_euclid for a positive divisor.
func linksFloorDiv(value, divisor int64) int64 {
	quotient := value / divisor
	if value%divisor < 0 {
		quotient--
	}
	return quotient
}

// OpenLink opens a link for a download: the link and the file's bytes. ErrNotFound for an unknown, expired or
// revoked token (the same answer for all), ErrRateLimited over the limits. client is the requester's address;
// its rate bucket is its IPv4 address or IPv6 /64. The download is counted once the file is open. The caller
// closes the reader.
func (s *Store) OpenLink(ctx context.Context, token string, client *netip.Addr,
	now timestamp.Millis) (FileLink, io.ReadCloser, error) {
	bucketIP := "unknown"
	if client != nil {
		bucketIP = httpx.RateLimitIP(*client).String()
	}
	minute := linksFloorDiv(int64(now), 60_000)
	if ok, err := s.linkHit(ctx, "mailfile:ip:"+bucketIP, minute, LinkIPMinuteLimit); err != nil {
		return FileLink{}, nil, err
	} else if !ok {
		return FileLink{}, nil, ErrRateLimited
	}
	if token == "" || len(token) > linksTokenMax {
		return FileLink{}, nil, ErrNotFound
	}
	// The unique index finds the row by the hash of the token: nothing compares the token itself, so the lookup
	// does not leak it by timing.
	var linkID, filename, storageKey string
	var size, expiresAt int64
	var revokedAt *int64
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT l.id, l.filename, l.size, l.expires_at, l.revoked_at, b.storage_key "+
			"FROM mail_file_links l JOIN attachment_blobs b ON b.id = l.blob_id "+
			"WHERE l.token_sha256 = $1 AND b.deleted_at IS NULL",
		tokenHash(token)).Scan(&linkID, &filename, &size, &expiresAt, &revokedAt, &storageKey)
	if errors.Is(err, sql.ErrNoRows) {
		return FileLink{}, nil, ErrNotFound
	}
	if err != nil {
		return FileLink{}, nil, err
	}
	if revokedAt != nil || expiresAt <= int64(now) {
		return FileLink{}, nil, ErrNotFound
	}
	linkUUID, err := parseID(linkID)
	if err != nil {
		return FileLink{}, nil, err
	}
	day := linksFloorDiv(int64(now), linksDayMS)
	// The window row outlives the minute sweep of the limiter: it ends when the day does.
	if ok, err := s.linkHit(ctx, fmt.Sprintf("mailfile:link:%s:%d", linkUUID, day), (day+1)*linksDayMinutes,
		LinkDayLimit); err != nil {
		return FileLink{}, nil, err
	} else if !ok {
		return FileLink{}, nil, ErrRateLimited
	}
	blob, err := s.uploads.OpenBlob(ctx, storageKey)
	if err != nil {
		if blobMissing(err) {
			return FileLink{}, nil, ErrNotFound
		}
		return FileLink{}, nil, uploadError(err)
	}
	result, err := s.database.Pool().ExecContext(ctx,
		"UPDATE mail_file_links SET downloads = downloads + 1 "+
			"WHERE id = $1 AND revoked_at IS NULL AND expires_at > $2",
		linkUUID.String(), int64(now))
	if err != nil {
		blob.Close()
		return FileLink{}, nil, err
	}
	if counted, err := result.RowsAffected(); err != nil || counted != 1 {
		blob.Close()
		if err != nil {
			return FileLink{}, nil, err
		}
		return FileLink{}, nil, ErrNotFound
	}
	return FileLink{ID: linkUUID, Filename: filename, Size: size, ExpiresAt: timestamp.Millis(expiresAt)}, blob, nil
}

// RevokeLink revokes a link of a message the member sent (ErrNotFound for anyone else, and for a link that is not
// of this message and thread). Revoking twice keeps the first time.
func (s *Store) RevokeLink(ctx context.Context, membershipID, threadID, messageID,
	linkID id.ID) (MailFileLinkView, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return MailFileLinkView{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return MailFileLinkView{}, err
	}
	defer tx.Rollback()
	var found string
	err = tx.QueryRowContext(ctx,
		"SELECT l.id FROM mail_file_links l JOIN mail_outbound o ON o.id = l.outbound_id "+
			"JOIN mail_thread_messages tm ON tm.message_id = o.message_id "+
			"WHERE l.id = $1 AND o.membership_id = $2 AND o.message_id = $3 AND tm.thread_id = $4",
		linkID.String(), membershipID.String(), messageID.String(), threadID.String()).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return MailFileLinkView{}, ErrNotFound
	}
	if err != nil {
		return MailFileLinkView{}, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE mail_file_links SET revoked_at = $1 WHERE id = $2 AND revoked_at IS NULL",
		int64(now), linkID.String()); err != nil {
		return MailFileLinkView{}, err
	}
	view := MailFileLinkView{ID: linkID}
	var rowID string
	var expiresAt int64
	var revokedAt *int64
	if err := tx.QueryRowContext(ctx,
		"SELECT id, filename, size, expires_at, revoked_at, downloads FROM mail_file_links "+
			"WHERE id = $1",
		linkID.String()).Scan(&rowID, &view.Filename, &view.Size, &expiresAt, &revokedAt,
		&view.Downloads); err != nil {
		return MailFileLinkView{}, err
	}
	if err := tx.Commit(); err != nil {
		return MailFileLinkView{}, err
	}
	view.ExpiresAt = timestamp.Millis(expiresAt)
	view.Revoked = revokedAt != nil
	return view, nil
}
