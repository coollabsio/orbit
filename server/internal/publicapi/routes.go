// Package publicapi is the public REST API at /api/public/v1 for API tokens
// (`Authorization: Bearer orb_…`). Every rule lives in tokenapi; this package parses requests, picks the public
// fields of each record and writes problem+json errors. It takes no cookies or sessions.
//
// Each area registers its routes from an init() in its own file (areas), with h.handle: the handler runs after
// the bearer authentication and the workspace check, and returns tokenapi errors, which problem() maps.
package publicapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
	"github.com/coollabsio/orbit/server/internal/webhooks"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// BasePath is BASE_PATH.
const BasePath = "/api/public/v1"

// ws is the prefix of the workspace routes. Workspace paths leave room for tokens with more than one workspace;
// today the path must name the token's only workspace.
const ws = BasePath + "/workspaces/{workspace_id}"

// Deps are the services of PublicApiState.
type Deps struct {
	Tokens *apitokens.Store
	API    *tokenapi.TokenApi
	// Exports is the workspace export service; nil answers the export routes with a 500.
	Exports *workspaceexport.Service
	// Webhooks is the web app's webhook management, for webhooks:manage tokens; nil leaves those routes out.
	Webhooks *webhooks.Handlers
}

type routes struct {
	Deps
	api *tokenapi.TokenApi
}

// areas are the route groups of the area files; each adds its routes in an init().
var areas []func(h *routes, r *httpx.Router)

// Register mounts the public API (router).
func Register(r *httpx.Router, deps Deps) {
	h := &routes{Deps: deps, api: deps.API}
	for _, area := range areas {
		area(h, r)
	}
}

type principalKey struct{}

// handle registers an authenticated route.
func (h *routes) handle(r *httpx.Router, pattern string, fn func(c *httpx.Ctx, p *apitokens.Principal) error) {
	r.Handle(pattern, func(c *httpx.Ctx) error {
		p, err := h.authenticate(c)
		if err != nil {
			return err
		}
		return h.serve(c, p, fn)
	})
}

// serve runs fn after the Ctx extractor's check: a {workspace_id} that is not the token's workspace is not found.
func (h *routes) serve(c *httpx.Ctx, p *apitokens.Principal, fn func(*httpx.Ctx, *apitokens.Principal) error) error {
	if raw := c.Path("workspace_id"); raw != "" {
		if parsed, err := id.Parse(raw); err != nil || parsed != p.WorkspaceID {
			return problem(tokenapi.ErrNotAvailable)
		}
	}
	if err := fn(c, p); err != nil {
		return problem(err)
	}
	return nil
}

// authenticate is the `authenticate` middleware: one Authorization header with a Bearer token, else 401.
func (h *routes) authenticate(c *httpx.Ctx) (*apitokens.Principal, error) {
	values := c.R.Header.Values("Authorization")
	token, ok := "", false
	if len(values) == 1 && visibleHeader(values[0]) {
		if scheme, rest, found := strings.Cut(values[0], " "); found && strings.EqualFold(scheme, "bearer") &&
			rest != "" {
			token, ok = strings.TrimFunc(rest, unicode.IsSpace), true
		}
	}
	if !ok {
		return nil, unauthorized(c)
	}
	principal, err := h.Tokens.Authenticate(c.Context(), token, nil, timestamp.Now())
	switch {
	case errors.Is(err, apitokens.ErrNotFound):
		return nil, unauthorized(c)
	case errors.Is(err, apitokens.ErrForbidden):
		return nil, problem(tokenapi.ErrMissingScope)
	case err != nil:
		return nil, internal(err)
	}
	c.R = c.R.WithContext(context.WithValue(c.R.Context(), principalKey{}, principal))
	return principal, nil
}

// visibleHeader is HeaderValue::to_str: visible ASCII and spaces/tabs only.
func visibleHeader(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; (b < 0x20 && b != '\t') || b >= 0x7f {
			return false
		}
	}
	return true
}

func unauthorized(c *httpx.Ctx) error {
	c.W.Header().Set("WWW-Authenticate", `Bearer realm="orbit"`)
	return newProblem(http.StatusUnauthorized, "unauthorized", "Unauthorized",
		"Send a valid, unexpired API token as `Authorization: Bearer <token>`.")
}

// invalidInputDetail is the fixed text of a body or query that does not parse (the parser's text can quote the
// request).
const invalidInputDetail = "The query string or JSON body is invalid. Check the field names, types and required fields."

// invalidInput is the 400 of a body or query that does not parse.
func invalidInput() error { return invalidRequest(invalidInputDetail) }

func invalidRequest(detail string) error {
	return newProblem(http.StatusBadRequest, "invalid_request", "Invalid request", detail)
}

// body is the `input!` macro for a JSON body: the scope check comes first, so a token without the endpoint's
// scope gets 403 whatever it sends; then a body that does not parse is a 400 with a fixed text.
func (h *routes) body(c *httpx.Ctx, p *apitokens.Principal, scope apitokens.Scope, dst any) error {
	if !p.Allows(scope) {
		return problem(tokenapi.ErrMissingScope)
	}
	if c.DecodeJSON(dst) != nil {
		return invalidInput()
	}
	return nil
}

// query is the `input!` macro for a query string.
func (h *routes) query(c *httpx.Ctx, p *apitokens.Principal, scope apitokens.Scope, dst any) error {
	if !p.Allows(scope) {
		return problem(tokenapi.ErrMissingScope)
	}
	if c.DecodeQuery(dst) != nil {
		return invalidInput()
	}
	return nil
}

// pathID is the `path_id!` macro: a path id that does not parse names no resource.
func pathID(c *httpx.Ctx, name string) (id.ID, error) {
	parsed, err := id.Parse(c.Path(name))
	if err != nil {
		return id.ID{}, notFound()
	}
	return parsed, nil
}

// List is a page of a list (List<T>): next_cursor is null on the last page.
type List[T any] struct {
	Items []T `json:"items"`
	// Send it as `cursor` for the next page; null on the last page.
	NextCursor *string `json:"next_cursor"`
}

// list is list::<T, U>: the items mapped to their public form. Items is never nil.
func list[T, U any](items []T, next *string, out func(T) U) List[U] {
	mapped := make([]U, 0, len(items))
	for _, item := range items {
		mapped = append(mapped, out(item))
	}
	return List[U]{Items: mapped, NextCursor: next}
}

// written answers 201 for a new item, 200 for the item that an earlier write with its
// external_id made.
func written[T any](c *httpx.Ctx, w tokenapi.Written[T], err error) error {
	if err != nil {
		return err
	}
	if w.Created {
		return c.Created(w.Value)
	}
	return c.OK(w.Value)
}

// pageQuery is PageQuery.
type pageQuery struct {
	// The next_cursor of the previous page.
	Cursor *string `json:"cursor"`
	// 1 to 100; 50 when unset. A negative value does not parse.
	Limit *uint64 `json:"limit"`
}

// limitOf is the Option<usize> limit as the token API takes it.
func limitOf(limit *uint64) *int {
	if limit == nil {
		return nil
	}
	n := int(min(*limit, uint64(1<<31)))
	return &n
}

// expectedVersionQuery is ExpectedVersionQuery.
type expectedVersionQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

// principalOf is the principal that the bearer authentication put on the request.
func principalOf(c *httpx.Ctx) *apitokens.Principal {
	p, _ := c.R.Context().Value(principalKey{}).(*apitokens.Principal)
	return p
}
