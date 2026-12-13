package mcp

import (
	"context"
	"encoding/json"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// searchArgs are the arguments of `search`.
type searchArgs struct {
	// Query is the words to find, with filter words; up to 200 characters.
	Query string `json:"query"`
	// Section is one section: up to 30 results of that kind. Without it, up to 5 of each.
	Section *search.SectionParam `json:"section"`
	// UTCOffset is minutes ahead of UTC, for the days of before:, after: and due:. Default 0.
	UTCOffset *int32 `json:"utc_offset"`
}

// search is the search over everything: it needs one of tokenapi.SearchScopes, and searches what they cover.
func (c *calls) search(ctx context.Context, principal *apitokens.Principal,
	args map[string]json.RawMessage) (json.RawMessage, *RPCError) {
	var a searchArgs
	if rpcErr := arguments(args, &a); rpcErr != nil {
		return nil, rpcErr
	}
	offset := int32(0)
	if a.UTCOffset != nil {
		offset = *a.UTCOffset
	}
	if utf8.RuneCountInString(a.Query) > 200 || offset < -840 || offset > 840 {
		return toolError(&tokenapi.InvalidError{
			Message: "query must be at most 200 characters and utc_offset from -840 to 840"})
	}
	request := search.Request{Q: a.Query, UTCOffset: int(offset)}
	if a.Section != nil {
		request.Section = a.Section.Kind
	}
	found, err := c.api.Search(ctx, principal, request)
	return result(found, err)
}
