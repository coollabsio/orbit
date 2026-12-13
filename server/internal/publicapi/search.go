package publicapi

// The search over everything (GET /search): ⌘K's search for a token, in each section its read scopes cover.

import (
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/search"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/search", h.search)
	})
}

type everythingQuery struct {
	// Q is the words to find; up to 200 characters.
	Q string `json:"q"`
	// Section is one section: up to 30 results of that kind. Without it, up to 5 of each.
	Section *search.SectionParam `json:"section"`
	// UTCOffset is the caller's clock in minutes ahead of UTC (-840 to 840, default 0).
	UTCOffset *int32 `json:"utc_offset"`
}

func (h *routes) search(c *httpx.Ctx, p *apitokens.Principal) error {
	var q everythingQuery
	if c.DecodeQuery(&q) != nil {
		return invalidInput()
	}
	if utf8.RuneCountInString(q.Q) > 200 {
		return invalidRequest("`q` must be at most 200 characters.")
	}
	offset := int32(0)
	if q.UTCOffset != nil {
		offset = *q.UTCOffset
	}
	if offset < -840 || offset > 840 {
		return invalidRequest("`utc_offset` must be from -840 to 840.")
	}
	request := search.Request{Q: q.Q, UTCOffset: int(offset)}
	if q.Section != nil {
		request.Section = q.Section.Kind
	}
	results, err := h.api.Search(c.Context(), p, request)
	if err != nil {
		return err
	}
	return c.OK(results)
}
