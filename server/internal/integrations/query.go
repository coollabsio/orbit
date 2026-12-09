package integrations

// The query strings of these routes as the routes read them: unknown parameters are ignored, a repeated one or a bad value is a plain-text 400.

import (
	"strings"

	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/httpx"
)

const queryRejection = "Failed to deserialize query string: "

// queryPairs are the decoded name/value pairs of a query string, in order (form_urlencoded::parse).
func queryPairs(raw string) [][2]string {
	var pairs [][2]string
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		pairs = append(pairs, [2]string{httpx.FormDecode(name), httpx.FormDecode(value)})
	}
	return pairs
}

// stringFields reads the string fields of a query: the rejection text of a repeated field, else "".
func stringFields(raw string, fields map[string]**string) string {
	for _, pair := range queryPairs(raw) {
		target, known := fields[pair[0]]
		if !known {
			continue
		}
		if *target != nil {
			return queryRejection + "duplicate field `" + pair[0] + "`"
		}
		value := pair[1]
		*target = &value
	}
	return ""
}

// callbackQuery is CallbackQuery (and GithubManifestCallbackQuery, whose fields are required).
type callbackQuery struct {
	code, state *string
}

func parseCallbackQuery(raw string) (callbackQuery, string) {
	var q callbackQuery
	rejection := stringFields(raw, map[string]**string{"code": &q.code, "state": &q.state})
	return q, rejection
}

// contentsQuery is ContentsQuery.
type contentsQuery struct {
	path string
	sha  string
}

func parseContentsQuery(raw string) (contentsQuery, string) {
	var path, sha *string
	if rejection := stringFields(raw, map[string]**string{"path": &path, "ref": &sha}); rejection != "" {
		return contentsQuery{}, rejection
	}
	if path == nil {
		return contentsQuery{}, queryRejection + "missing field `path`"
	}
	if sha == nil {
		return contentsQuery{}, queryRejection + "missing field `ref`"
	}
	return contentsQuery{path: *path, sha: *sha}, ""
}

// listQuery is ListQuery.
type listQuery struct {
	filter    *github.PullFilter
	q, cursor *string
}

func parseListQuery(raw string) (listQuery, string) {
	var q listQuery
	for _, pair := range queryPairs(raw) {
		switch pair[0] {
		case "filter":
			if q.filter != nil {
				return q, queryRejection + "duplicate field `filter`"
			}
			filter := github.PullFilter(pair[1])
			switch filter {
			case github.FilterOpen, github.FilterReview, github.FilterMine, github.FilterMerged, github.FilterClosed:
			default:
				return q, queryRejection + "filter: unknown variant `" + pair[1] +
					"`, expected one of `open`, `review`, `mine`, `merged`, `closed`"
			}
			q.filter = &filter
		case "q", "cursor":
			target := &q.q
			if pair[0] == "cursor" {
				target = &q.cursor
			}
			if *target != nil {
				return q, queryRejection + "duplicate field `" + pair[0] + "`"
			}
			value := pair[1]
			*target = &value
		}
	}
	return q, ""
}
