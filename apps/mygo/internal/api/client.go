// Package api is the MyGo app's client of the Orbit HTTP API (`/api/v1`). It has no UI, so views, tests and
// the push code share it. The contract is packages/api/src/generated/openapi.json; openapi_test.go checks that
// every route the client calls is in it.
//
// Native builds send no Origin header, so the server treats them as a native client: sign-in returns the session
// token in the body, and every later request sends it as `Authorization: Bearer <token>`. In a browser (the web
// build, served from the Orbit origin) the server sets its session cookie instead, which the browser sends on
// every same-origin request; Token is then empty.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls one Orbit server. Its zero value is not usable: make it with New.
type Client struct {
	base  string
	http  *http.Client
	token func() string
	// OnUnauthorized runs after a 401 on a request that sent a session: the session was revoked or expired.
	OnUnauthorized func()
}

// New returns a client of server (`https://orbit.example.com`). token gives the session token to send, or ""
// for none (sign-in, or the browser's cookie).
func New(server string, token func() string) *Client {
	if token == nil {
		token = func() string { return "" }
	}
	return &Client{base: strings.TrimRight(server, "/"), http: &http.Client{Timeout: 30 * time.Second}, token: token}
}

// Server is the origin the client calls.
func (c *Client) Server() string { return c.base }

// NormalizeServer turns what a user typed into an origin: `orbit.example.com` becomes `https://orbit.example.com`,
// and an explicit `http://` stays for local servers.
func NormalizeServer(input string) (string, error) {
	in := strings.TrimRight(strings.TrimSpace(input), "/")
	if in == "" {
		return "", errors.New("Enter the address of your Orbit server.")
	}
	if !strings.HasPrefix(strings.ToLower(in), "http://") && !strings.HasPrefix(strings.ToLower(in), "https://") {
		in = "https://" + in
	}
	u, err := url.Parse(in)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is not a server address.", input)
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host, nil
}

// Problem is an error answer of the server (RFC 9457 problem details).
type Problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

func (p *Problem) Error() string {
	switch {
	case p.Detail != "":
		return p.Detail
	case p.Title != "":
		return p.Title
	}
	return fmt.Sprintf("The server answered %d.", p.Status)
}

// IsCode reports whether err is a Problem with the code.
func IsCode(err error, code string) bool {
	var p *Problem
	return errors.As(err, &p) && p.Code == code
}

// IsStatus reports whether err is a Problem with the HTTP status.
func IsStatus(err error, status int) bool {
	var p *Problem
	return errors.As(err, &p) && p.Status == status
}

// ErrOffline wraps an error of the transport: the server could not be reached.
var ErrOffline = errors.New("The Orbit server could not be reached.")

// EndsSession reports whether err means the saved session is gone (401), as opposed to a network error or a 5xx,
// after which the session is kept and checked again.
func EndsSession(err error) bool { return IsStatus(err, http.StatusUnauthorized) }

// do sends a request and decodes a JSON answer into out (nil: ignore the body).
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	token := c.token()
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w (%v)", ErrOffline, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("%w (%v)", ErrOffline, err)
	}
	if resp.StatusCode >= 400 {
		p := &Problem{Status: resp.StatusCode}
		_ = json.Unmarshal(data, p)
		p.Status = resp.StatusCode
		if resp.StatusCode == http.StatusUnauthorized && token != "" && c.OnUnauthorized != nil {
			c.OnUnauthorized()
		}
		return p
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("The server sent an answer the app does not understand: %w", err)
	}
	return nil
}

func (c *Client) get(ctx context.Context, path string, query url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, query, nil, out)
}

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	if body == nil {
		body = struct{}{}
	}
	return c.do(ctx, http.MethodPost, path, nil, body, out)
}

func (c *Client) patch(ctx context.Context, path string, body, out any) error {
	return c.do(ctx, http.MethodPatch, path, nil, body, out)
}

func (c *Client) delete(ctx context.Context, path string, query url.Values) error {
	return c.do(ctx, http.MethodDelete, path, query, nil, nil)
}

// pageOf is a cursor page of the API (`{items, next_cursor}`).
type pageOf[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// all follows next_cursor until the server has no more, at most 50 pages.
func all[T any](ctx context.Context, c *Client, path string, query url.Values) ([]T, error) {
	var items []T
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	if q.Get("limit") == "" {
		q.Set("limit", "100")
	}
	for range 50 {
		var page pageOf[T]
		if err := c.get(ctx, path, q, &page); err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			return items, nil
		}
		q.Set("cursor", *page.NextCursor)
	}
	return items, nil
}

func ws(workspaceID string) string { return "/api/v1/workspaces/" + url.PathEscape(workspaceID) }
