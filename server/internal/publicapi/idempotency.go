package publicapi

// The Idempotency-Key header of the task, comment and time entry create routes.
// The first successful response is kept per token for 24 hours; a retry with
// the same key and request gets it again.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	idempotencyHeader = "Idempotency-Key"
	maxKeyLen         = 255
	// The size of the JSON body that the API accepts, and of a response that Orbit keeps.
	maxIdempotentBodyBytes = 2 * 1024 * 1024
	// How long a key keeps its response.
	keepMillis = 24 * 60 * 60 * 1000
	// How long a claim without a response blocks a retry; a server that died while it ran leaves one.
	runningMillis = 5 * 60 * 1000
)

// handleIdempotent is handle with the idempotency layer (it sits on routes that also have a GET; only a POST
// with the header is affected).
func (h *routes) handleIdempotent(r *httpx.Router, pattern string,
	fn func(c *httpx.Ctx, p *apitokens.Principal) error) {
	r.Handle(pattern, func(c *httpx.Ctx) error {
		p, err := h.authenticate(c)
		if err != nil {
			return err
		}
		keys := c.R.Header.Values(idempotencyHeader)
		if len(keys) == 0 || c.R.Method != http.MethodPost {
			return h.serve(c, p, fn)
		}
		return h.idempotent(c, p, keys, fn)
	})
}

func validKey(key string) bool {
	if len(key) < 1 || len(key) > maxKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] <= ' ' || key[i] > '~' {
			return false
		}
	}
	return true
}

func (h *routes) idempotent(c *httpx.Ctx, p *apitokens.Principal, keys []string,
	fn func(*httpx.Ctx, *apitokens.Principal) error) error {
	if len(keys) != 1 || !validKey(keys[0]) {
		return invalidRequest("Send one `Idempotency-Key` of 1 to 255 visible ASCII characters, such as a UUID.")
	}
	key := keys[0]
	// The handler answers 403 and reads no body.
	if !p.Allows(apitokens.TasksWrite) {
		return h.serve(c, p, fn)
	}
	body, err := io.ReadAll(io.LimitReader(c.R.Body, maxIdempotentBodyBytes+1))
	if err != nil || len(body) > maxIdempotentBodyBytes {
		return newProblem(http.StatusRequestEntityTooLarge, "payload_too_large", "Payload too large",
			"The request body is too large.")
	}
	ctx := c.Context()
	database := h.Tokens.Database()
	claim, err := claimKey(ctx, database, p.TokenID, key, requestHash(nestedPath(c.R.URL.Path), body),
		timestamp.Now())
	if err != nil {
		return internal(errors.New("public API idempotency claim failed: " + err.Error()))
	}
	switch claim.kind {
	case claimReplay:
		c.W.Header().Set("Content-Type", "application/json")
		c.W.Header().Set("Idempotent-Replayed", "true")
		c.W.WriteHeader(claim.status)
		_, _ = c.W.Write([]byte(claim.response))
		return nil
	case claimMismatch:
		return newProblem(http.StatusUnprocessableEntity, "idempotency_key_reused", "Idempotency key reused",
			"This `Idempotency-Key` was used for another request. Send a new key for a different request.")
	case claimRunning:
		c.W.Header().Set("Retry-After", "1")
		return newProblem(http.StatusConflict, "idempotency_request_running", "Request still running",
			"The first request with this `Idempotency-Key` has not finished. Retry in a moment.")
	}

	c.R.Body = io.NopCloser(bytes.NewReader(body))
	out := c.W
	recorder := &recorder{header: out.Header(), status: http.StatusOK}
	inner := &httpx.Ctx{W: recorder, R: c.R, Info: c.Info}
	if err := h.serve(inner, p, fn); err != nil {
		inner.Fail(err)
	}
	// Only a success is kept: after an error nothing was made, so a retry may run again.
	if recorder.status >= 200 && recorder.status < 300 && utf8.Valid(recorder.body.Bytes()) {
		if _, err := database.Pool().ExecContext(context.WithoutCancel(ctx),
			"UPDATE api_idempotency_keys SET status = $1, response = $2 WHERE token_id = $3 AND idempotency_key = $4",
			int64(recorder.status), recorder.body.String(), p.TokenID, key); err != nil {
			slog.Error("public API idempotency response was not kept", "error", err)
		}
	} else if _, err := database.Pool().ExecContext(context.WithoutCancel(ctx),
		"DELETE FROM api_idempotency_keys WHERE token_id = $1 AND idempotency_key = $2 AND response IS NULL",
		p.TokenID, key); err != nil {
		slog.Error("public API idempotency key was not released", "error", err)
	}
	out.WriteHeader(recorder.status)
	_, _ = out.Write(recorder.body.Bytes())
	return nil
}

// nestedPath is the path that the nested workspace router sees (the router strips the /api/public/v1/workspaces/{id}
// prefix), which the stored idempotency hashes use.
func nestedPath(path string) string {
	rest, ok := strings.CutPrefix(path, BasePath+"/workspaces/")
	if !ok {
		return path
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[i:]
	}
	return "/"
}

// requestHash is request_hash: the path and the JSON value of the body, so the order of fields and the spaces do
// not matter.
func requestHash(path string, body []byte) string {
	digest := sha256.New()
	digest.Write([]byte(path))
	digest.Write([]byte{0})
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) == nil && !decoder.More() {
		if canonical, err := jsonx.Marshal(value); err == nil {
			digest.Write(canonical)
			return hex.EncodeToString(digest.Sum(nil))
		}
	}
	digest.Write(body)
	return hex.EncodeToString(digest.Sum(nil))
}

type claimKind int

const (
	claimClaimed claimKind = iota
	claimReplay
	claimMismatch
	claimRunning
)

type claim struct {
	kind     claimKind
	status   int
	response string
}

// claimKey is claim_idempotency_key.
func claimKey(ctx context.Context, database *db.Database, tokenID id.ID, key, hash string, now timestamp.Millis) (
	claim, error) {
	ms := now.Int64()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return claim{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM api_idempotency_keys WHERE created_at < $1 "+
		"OR (response IS NULL AND created_at < $2 AND token_id = $3 AND idempotency_key = $4)",
		ms-keepMillis, ms-runningMillis, tokenID, key); err != nil {
		return claim{}, err
	}
	result, err := tx.ExecContext(ctx, "INSERT INTO api_idempotency_keys (token_id, idempotency_key, request_hash, "+
		"created_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING", tokenID, key, hash, ms)
	if err != nil {
		return claim{}, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return claim{}, err
	}
	out := claim{kind: claimClaimed}
	if inserted != 1 {
		var (
			stored   string
			status   sql.NullInt64
			response sql.NullString
		)
		if err := tx.QueryRowContext(ctx, "SELECT request_hash, status, response FROM api_idempotency_keys "+
			"WHERE token_id = $1 AND idempotency_key = $2", tokenID, key).Scan(&stored, &status, &response); err != nil {
			return claim{}, err
		}
		switch {
		case stored != hash:
			out.kind = claimMismatch
		case response.Valid && status.Valid:
			out = claim{kind: claimReplay, status: int(status.Int64), response: response.String}
			if out.status < 100 || out.status > 999 {
				out.status = http.StatusOK
			}
		default:
			out.kind = claimRunning
		}
	}
	return out, tx.Commit()
}

// recorder keeps the handler's response, so a success can be stored before it is sent.
type recorder struct {
	header      http.Header
	status      int
	wroteHeader bool
	body        bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status, r.wroteHeader = status, true
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	r.wroteHeader = true
	return r.body.Write(b)
}
