// Package session finds the signed-in user of a request: the session cookie or bearer token (CookieMode)
// and the session row behind it. Every
// session-authenticated route calls Require; sign-in and sign-out (D1) issue and clear the cookie.
package session

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	secureCookie = "__Host-orbit_session"
	devCookie    = "orbit_session_dev"
	// The idle expiry moves at most this often, so a busy session does not write on every request.
	activityWriteInterval = 5 * 60 * 1000
	idleLifetime          = 30 * 24 * 60 * 60 * 1000
)

// CookieMode is how the session cookie is named and flagged: Secure (__Host-, Secure) in production, plain in
// development on a loopback listener.
type CookieMode struct{ secure bool }

func SecureCookies() CookieMode { return CookieMode{secure: true} }

// LoopbackDevelopment is the insecure cookie mode; only a loopback listener may use it.
func LoopbackDevelopment(listener netip.AddrPort) (CookieMode, error) {
	if !listener.Addr().Unmap().IsLoopback() {
		return CookieMode{}, errors.New("insecure authentication mode requires an explicit loopback listener")
	}
	slog.Warn("insecure loopback authentication cookie mode enabled", "listener", listener.String())
	return CookieMode{secure: false}, nil
}

func (m CookieMode) Secure() bool { return m.secure }

// CookieName is the session cookie's name.
func (m CookieMode) CookieName() string {
	if m.secure {
		return secureCookie
	}
	return devCookie
}

// Credential is the session token a request carries. The cookie wins over `Authorization: Bearer`, so a browser
// request is always judged by its cookie.
func (m CookieMode) Credential(header http.Header) (token string, fromCookie bool, ok bool) {
	if token := cookieValue(header, m.CookieName()); token != "" {
		return token, true, true
	}
	token, ok = httpx.BearerToken(header)
	return token, false, ok
}

// cookieValue is the value of the first pair named name in the first Cookie header.
func cookieValue(header http.Header, name string) string {
	line := header.Get("Cookie")
	for _, pair := range strings.Split(line, ";") {
		if value, found := strings.CutPrefix(strings.TrimSpace(pair), name+"="); found {
			return value
		}
	}
	return ""
}

// Cookie is the Set-Cookie value of a new session that lasts maxAgeSeconds.
func (m CookieMode) Cookie(token string, maxAgeSeconds uint64) string {
	cookie := m.CookieName() + "=" + token + "; Path=/"
	if m.secure {
		cookie += "; Secure"
	}
	return cookie + fmt.Sprintf("; HttpOnly; SameSite=Lax; Max-Age=%d", maxAgeSeconds)
}

// ClearCookie is the Set-Cookie value that ends the browser's session.
func (m CookieMode) ClearCookie() string { return m.Cookie("", 0) }

// User is the signed-in user (AuthenticatedUser).
type User struct {
	ID          id.ID
	Email       string
	DisplayName string
}

// Session is a live session (AuthenticatedSession).
type Session struct {
	ID                id.ID
	User              User
	AbsoluteExpiresAt timestamp.Millis
}

// ErrInvalidCredential: the token is unknown, revoked or expired, or the user is suspended.
var ErrInvalidCredential = errors.New("session or token is invalid or expired")

// Authenticator finds the sessions of requests.
type Authenticator struct {
	db   *db.Database
	mode CookieMode
}

func NewAuthenticator(database *db.Database, mode CookieMode) *Authenticator {
	return &Authenticator{db: database, mode: mode}
}

func (a *Authenticator) Mode() CookieMode { return a.mode }

// Request is the session a request carries (request_session); nil when there is none or it is not live. A
// database error also counts as no session.
func (a *Authenticator) Request(r *http.Request) *Session {
	token, _, ok := a.mode.Credential(r.Header)
	if !ok {
		return nil
	}
	s, err := a.Authenticate(r.Context(), token, timestamp.Now())
	if err != nil {
		return nil
	}
	return s
}

// Require is the session of a session-authenticated route (authenticate_session): 401
// authentication_required without one.
func (a *Authenticator) Require(c *httpx.Ctx) (*Session, error) {
	if s := a.Request(c.R); s != nil {
		return s, nil
	}
	return nil, httpx.NewError(http.StatusUnauthorized, "authentication_required", "Authentication required",
		"A valid session is required.")
}

const sessionSelect = "SELECT sessions.id AS session_id, sessions.token_hash, sessions.created_at, " +
	"sessions.last_activity_at, sessions.idle_expires_at, sessions.absolute_expires_at, " +
	"users.id AS user_id, users.email, users.display_name, users.suspended_at, users.agent " +
	"FROM sessions JOIN users ON users.id = sessions.user_id WHERE "

// TokenHash is how a session token is stored: its SHA-256.
func TokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Authenticate is the live session whose token is token.
func (a *Authenticator) Authenticate(ctx context.Context, token string, now timestamp.Millis) (*Session, error) {
	supplied := TokenHash(token)
	row := a.db.Pool().QueryRowContext(ctx, sessionSelect+"sessions.token_hash = $1 AND sessions.revoked_at IS NULL", supplied)
	return a.live(ctx, row, supplied, now)
}

// AuthenticateID is the live session with the ID sessionID: a session the server vouched for (a socket
// ticket).
func (a *Authenticator) AuthenticateID(ctx context.Context, sessionID id.ID, now timestamp.Millis) (*Session, error) {
	row := a.db.Pool().QueryRowContext(ctx, sessionSelect+"sessions.id = $1 AND sessions.revoked_at IS NULL", sessionID)
	return a.live(ctx, row, nil, now)
}

// live is the session of an unrevoked row unless it expired or its user is suspended or an agent, which can
// never sign in (then the row is deleted).
// It extends the idle expiry at most every five minutes.
func (a *Authenticator) live(ctx context.Context, row *sql.Row, supplied []byte, now timestamp.Millis) (*Session, error) {
	var (
		s                                                     Session
		tokenHash                                             []byte
		createdAt, lastActivity, idleExpires, absoluteExpires int64
		suspendedAt                                           sql.NullInt64
		agent                                                 db.Flag
	)
	err := row.Scan(&s.ID, &tokenHash, &createdAt, &lastActivity, &idleExpires, &absoluteExpires,
		&s.User.ID, &s.User.Email, &s.User.DisplayName, &suspendedAt, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidCredential
	}
	if err != nil {
		return nil, err
	}
	if supplied != nil && subtle.ConstantTimeCompare(tokenHash, supplied) != 1 {
		return nil, ErrInvalidCredential
	}
	nowMs := now.Int64()
	if nowMs >= idleExpires || nowMs >= absoluteExpires || suspendedAt.Valid || bool(agent) {
		if _, err := a.db.Pool().ExecContext(ctx, "DELETE FROM sessions WHERE id = $1", s.ID); err != nil {
			return nil, err
		}
		return nil, ErrInvalidCredential
	}
	if nowMs-lastActivity >= activityWriteInterval {
		idle := min(nowMs+idleLifetime, absoluteExpires)
		if _, err := a.db.Pool().ExecContext(ctx,
			"UPDATE sessions SET last_activity_at = $1, idle_expires_at = $2 "+
				"WHERE id = $3 AND last_activity_at = $4 AND revoked_at IS NULL",
			nowMs, idle, s.ID, lastActivity); err != nil {
			return nil, err
		}
	}
	s.AbsoluteExpiresAt = timestamp.FromMillis(absoluteExpires)
	return &s, nil
}
