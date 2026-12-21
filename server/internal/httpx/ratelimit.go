package httpx

// Request limits for each endpoint class. A request counts against its client IP address, then its
// credential (the session cookie or the Authorization header) and, when it has a credential, the workspace in its
// path. The first of these over its limit refuses the request, so refused requests do not use up the budget of the
// subjects after it. The workspace is charged only once the response shows the credential was accepted (a status
// below 400): anyone can send a made-up cookie or token, and it must not use up the budget of the workspace's
// members.
//
// The sensitive classes (sign-in, recovery and registration, invitations) are counted in the database
// (rate_limit_windows), so their limits hold for every server of the database. The other classes are counted in
// this server's memory: with N servers their limit is N times the setting.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

type endpointClass uint8

const (
	classAuthentication endpointClass = iota + 1
	classRecovery
	classInvitation
	classUpload
	// Chat has its own budget, so a busy conversation cannot use up the requests of the other apps.
	classChat
	// Incoming chat webhooks: the general limit per client address, and webhookPerMinute for each webhook.
	classWebhook
	classGeneral
	// The public REST API and MCP: their own budget, with the general limit.
	classTokenAPI
)

func (c endpointClass) name() string {
	return [...]string{classAuthentication: "authentication", classRecovery: "recovery",
		classInvitation: "invitation", classUpload: "upload", classChat: "chat", classWebhook: "webhook",
		classGeneral: "general", classTokenAPI: "token_api"}[c]
}

// shared: the class is counted in the database, for every server.
func (c endpointClass) shared() bool {
	return c == classAuthentication || c == classRecovery || c == classInvitation
}

const (
	// Chat makes more small requests than the other apps, so its budget is this many times the general one.
	chatRateFactor = 3
	// Accepted messages of one incoming webhook in a minute.
	webhookPerMinute = 60
	maxLocalEntries  = 16_384
)

type subjectKind uint8

const (
	subjectIP subjectKind = iota
	subjectCredential
	subjectWorkspace
	subjectWebhook
)

// subject is who a request is counted against. Credentials and workspaces are kept as digests, so no token is kept.
type subject struct {
	kind   subjectKind
	ip     netip.Addr
	digest [16]byte
}

func (s subject) bucket(class endpointClass) string {
	switch s.kind {
	case subjectIP:
		return class.name() + ":ip:" + s.ip.String()
	case subjectCredential:
		return class.name() + ":credential:" + hex.EncodeToString(s.digest[:])
	case subjectWorkspace:
		return class.name() + ":workspace:" + hex.EncodeToString(s.digest[:])
	default:
		return class.name() + ":webhook:" + hex.EncodeToString(s.digest[:])
	}
}

type limitKey struct {
	subject subject
	class   endpointClass
}

// window is a minute and the requests counted in it.
type window struct {
	minute int64
	hits   uint32
}

type rateLimiter struct {
	config        config.RateLimitConfig
	sessionCookie string
	shared        *db.Database
	now           func() time.Time

	mu    sync.Mutex
	local map[limitKey]window
	// The minute in which this server last deleted the past windows from the database.
	sweptMinute atomic.Int64
}

func newRateLimiter(limits config.RateLimitConfig, sessionCookie string, shared *db.Database) *rateLimiter {
	return &rateLimiter{config: limits, sessionCookie: sessionCookie, shared: shared, now: time.Now,
		local: make(map[limitKey]window)}
}

// workspaceCharge is the workspace (or webhook) a request is charged to once its response is known.
type workspaceCharge struct {
	subject subject
	class   endpointClass
	minute  int64
}

// chargeApplies: only a response below 400 shows the credential of the workspace was accepted.
func chargeApplies(status int) bool { return status < 400 }

// check counts the request. refused is true when a subject is over its limit; retryAfter is then the seconds
// until the next minute.
func (l *rateLimiter) check(ctx context.Context, ip netip.Addr, method, path string, header http.Header) (
	charge *workspaceCharge, retryAfter int64, refused bool) {
	class, ok := endpointClassOf(method, path)
	if !ok {
		return nil, 0, false
	}
	limit := l.limit(class)
	seconds := max(l.now().Unix(), 0)
	minute := seconds / 60
	retryAfter = 60 - seconds%60
	subjects := []subject{{kind: subjectIP, ip: RateLimitIP(ip)}}
	credential, hasCredential := l.credential(header)
	if hasCredential {
		subjects = append(subjects, subject{kind: subjectCredential, digest: credential})
	}
	for _, s := range subjects {
		if !l.count(ctx, s, class, limit, minute) {
			return nil, retryAfter, true
		}
	}
	// Like a workspace, a webhook is charged only once its secret was accepted.
	if class == classWebhook {
		webhook, ok := firstSegmentAfter(path, "/api/v1/hooks/chat/")
		if !ok {
			webhook, ok = firstSegmentAfter(path, "/api/v1/hooks/apps/")
		}
		if !ok {
			return nil, 0, false
		}
		s := subject{kind: subjectWebhook, digest: digest(webhook)}
		if l.hits(ctx, s, class, minute) >= webhookPerMinute {
			return nil, retryAfter, true
		}
		return &workspaceCharge{subject: s, class: class, minute: minute}, 0, false
	}
	workspace, ok := workspaceIn(path)
	if !ok || !hasCredential {
		return nil, 0, false
	}
	s := subject{kind: subjectWorkspace, digest: digest(workspace)}
	if l.hits(ctx, s, class, minute) >= saturatingMul(limit, l.config.WorkspaceMultiplier) {
		return nil, retryAfter, true
	}
	return &workspaceCharge{subject: s, class: class, minute: minute}, 0, false
}

// charge counts a request whose credential the workspace accepted.
func (l *rateLimiter) charge(ctx context.Context, charge *workspaceCharge) {
	l.count(ctx, charge.subject, charge.class, math.MaxUint32, charge.minute)
}

// hits is the requests counted for s in minute, without counting one.
func (l *rateLimiter) hits(ctx context.Context, s subject, class endpointClass, minute int64) uint32 {
	if class.shared() && l.shared != nil {
		var hits int64
		err := l.shared.Pool().QueryRowContext(ctx,
			"SELECT hits FROM rate_limit_windows WHERE bucket = $1 AND window_minute = $2",
			s.bucket(class), minute).Scan(&hits)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return 0
		case err == nil:
			if hits < 0 || hits > math.MaxUint32 {
				return math.MaxUint32
			}
			return uint32(hits)
		default:
			slog.Warn("shared rate limit; counting on this server", "error", err)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry, ok := l.local[limitKey{s, class}]; ok && entry.minute == minute {
		return entry.hits
	}
	return 0
}

func (l *rateLimiter) limit(class endpointClass) uint32 {
	switch class {
	case classAuthentication:
		return l.config.AuthenticationPerMinute
	case classRecovery:
		return l.config.RecoveryPerMinute
	case classInvitation:
		return l.config.InvitationPerMinute
	case classUpload:
		return l.config.UploadPerMinute
	case classChat:
		return saturatingMul(l.config.GeneralPerMinute, chatRateFactor)
	default:
		return l.config.GeneralPerMinute
	}
}

func (l *rateLimiter) credential(header http.Header) ([16]byte, bool) {
	if authorization := header.Values("Authorization"); len(authorization) > 0 {
		return digest(authorization[0]), true
	}
	if l.sessionCookie == "" {
		return [16]byte{}, false
	}
	for _, value := range header.Values("Cookie") {
		if !visibleASCII(value) {
			continue
		}
		for pair := range strings.SplitSeq(value, ";") {
			rest, ok := strings.CutPrefix(strings.TrimSpace(pair), l.sessionCookie)
			if !ok {
				continue
			}
			token, ok := strings.CutPrefix(rest, "=")
			if !ok {
				continue
			}
			// The first cookie of the name decides, also when it is empty.
			if token == "" {
				return [16]byte{}, false
			}
			return digest(token), true
		}
	}
	return [16]byte{}, false
}

// count counts the request; false when it is over limit.
func (l *rateLimiter) count(ctx context.Context, s subject, class endpointClass, limit uint32, minute int64) bool {
	if class.shared() && l.shared != nil {
		hits, err := l.countShared(ctx, s.bucket(class), minute)
		if err == nil {
			return hits <= int64(limit)
		}
		slog.Warn("shared rate limit; counting on this server", "error", err)
	}
	return l.countLocal(limitKey{s, class}, limit, minute)
}

func (l *rateLimiter) countShared(ctx context.Context, bucket string, minute int64) (int64, error) {
	pool := l.shared.Pool()
	if l.sweptMinute.Swap(minute) != minute {
		if _, err := pool.ExecContext(ctx, "DELETE FROM rate_limit_windows WHERE window_minute < $1", minute); err != nil {
			return 0, err
		}
	}
	var hits int64
	err := pool.QueryRowContext(ctx,
		"INSERT INTO rate_limit_windows (bucket, window_minute, hits) VALUES ($1, $2, 1) "+
			"ON CONFLICT (bucket, window_minute) DO UPDATE SET hits = rate_limit_windows.hits + 1 "+
			"RETURNING hits", bucket, minute).Scan(&hits)
	return hits, err
}

func (l *rateLimiter) countLocal(key limitKey, limit uint32, minute int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.local[key]; !ok && len(l.local) >= maxLocalEntries {
		for k, entry := range l.local {
			if entry.minute != minute {
				delete(l.local, k)
			}
		}
		// Still at least half full: forget the quieter half at once, so the next new subjects need no scan. A
		// flood of new subjects then replaces itself, while the subjects near their limit stay counted. A new
		// subject is never refused because the table is full.
		if len(l.local) >= maxLocalEntries/2 {
			quiet := make([]limitKey, 0, len(l.local))
			for k := range l.local {
				quiet = append(quiet, k)
			}
			sort.Slice(quiet, func(i, j int) bool { return l.local[quiet[i]].hits < l.local[quiet[j]].hits })
			for _, k := range quiet[:len(quiet)/2] {
				delete(l.local, k)
			}
		}
	}
	entry, ok := l.local[key]
	if !ok || entry.minute != minute {
		entry = window{minute: minute}
	}
	if entry.hits >= limit {
		l.local[key] = entry
		return false
	}
	entry.hits++
	l.local[key] = entry
	return true
}

func digest(value string) [16]byte {
	sum := sha256.Sum256([]byte(value))
	return [16]byte(sum[:16])
}

func saturatingMul(a, b uint32) uint32 {
	return uint32(min(uint64(a)*uint64(b), math.MaxUint32))
}

// RateLimitIP is the address a rate limit counts for ip: IPv4 as is, IPv6 by its /64 network.
func RateLimitIP(ip netip.Addr) netip.Addr {
	if !ip.Is6() {
		return ip
	}
	return netip.PrefixFrom(ip.WithZone(""), 64).Masked().Addr()
}

// workspaceIn is the workspace ID of a /api/v1/workspaces/{id}/… or /api/public/v1/workspaces/{id}/… path.
func workspaceIn(path string) (string, bool) {
	if strings.HasPrefix(path, "/api/v1/workspaces/") {
		return firstSegmentAfter(path, "/api/v1/workspaces/")
	}
	return firstSegmentAfter(path, "/api/public/v1/workspaces/")
}

func firstSegmentAfter(path, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return "", false
	}
	segment, _, _ := strings.Cut(rest, "/")
	return segment, segment != ""
}

func endpointClassOf(method, path string) (endpointClass, bool) {
	switch path {
	case "/oauth/register", "/oauth/authorize", "/oauth/token", "/oauth/revoke":
		return classAuthentication, true
	}
	// Before the rules below: their words (/session, /attachments, …) can be in any path that a client makes up.
	if path == "/mcp" || path == "/api/public" || strings.HasPrefix(path, "/api/public/") {
		return classTokenAPI, true
	}
	if strings.HasPrefix(path, "/.well-known/oauth-") {
		return classGeneral, true
	}
	if path != "/api" && !strings.HasPrefix(path, "/api/") {
		return 0, false
	}
	if strings.HasPrefix(path, "/api/v1/hooks/") {
		return classWebhook, true
	}
	// The provider callback is a GET that calls out to Google or GitHub; the generic rules below miss it.
	if strings.HasPrefix(path, "/api/v1/auth/providers/") {
		return classAuthentication, true
	}
	switch {
	// Both send email to an address anyone can type, so they share the strict recovery limit.
	case strings.Contains(path, "/recovery") || strings.Contains(path, "/auth/register"):
		return classRecovery, true
	case strings.Contains(path, "/invitations"):
		return classInvitation, true
	case strings.Contains(path, "/attachments"):
		return classUpload, true
	case method == http.MethodPost && strings.HasSuffix(path, "/chat/files"):
		// A chat file upload. The downloads (GET …/chat/files/{id}) are chat requests.
		return classUpload, true
	case strings.HasSuffix(path, "/login") || strings.HasPrefix(path, "/api/v1/auth/login/") ||
		strings.HasPrefix(path, "/api/v1/auth/passkey/") || path == "/api/v1/auth/password" ||
		strings.Contains(path, "/session") || strings.Contains(path, "/setup"):
		return classAuthentication, true
	case strings.Contains(path, "/chat/"):
		return classChat, true
	}
	return classGeneral, true
}
