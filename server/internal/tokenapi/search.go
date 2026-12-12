package tokenapi

// The search over everything (`search`): ⌘K's search for a credential, in each section its read scopes cover.

import (
	"context"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/search"
)

// SearchScopes are the read scopes `search` covers: it needs one of them.
var SearchScopes = []apitokens.Scope{apitokens.TasksRead, apitokens.DocsRead, apitokens.ChatRead,
	apitokens.MailRead}

// WithSearch gives the API the server's search over everything (with_search).
func (api *TokenApi) WithSearch(service *search.Service) *TokenApi {
	api.search = service
	return api
}

// Search is the search over everything for a credential: each section it has the read scope for (tasks and
// people with tasks:read, docs with docs:read, chat with chat:read, mail with mail:read; no docs, chat or mail
// for a service account), tasks of its approved projects only, as its creator sees them. It needs one of those
// scopes.
func (api *TokenApi) Search(ctx context.Context, principal *apitokens.Principal, request search.Request) (search.Results, error) {
	person := principal.ServiceAccount == nil
	var sections []search.SectionKind
	if principal.Allows(apitokens.TasksRead) {
		sections = append(sections, search.SectionTasks, search.SectionPeople)
	}
	if person && principal.Allows(apitokens.DocsRead) {
		sections = append(sections, search.SectionDocs)
	}
	if person && principal.Allows(apitokens.ChatRead) {
		sections = append(sections, search.SectionChat)
	}
	if person && api.mail != nil && principal.Allows(apitokens.MailRead) {
		sections = append(sections, search.SectionMail)
	}
	if len(sections) == 0 {
		if !slices.ContainsFunc(SearchScopes, principal.Allows) {
			return search.Results{}, ErrMissingScope
		}
		// A read scope whose section is not there (mail without an app key, docs or chat for a service account):
		// nothing to find, as the tool list offers search for any of SearchScopes.
		return search.Results{Top: []search.Item{}, Sections: []search.Section{}, Suggestions: []search.Suggestion{}}, nil
	}
	if api.search == nil {
		return search.Results{}, errors.New("search is not configured")
	}
	restriction := search.Restriction{Sections: sections}
	if !principal.AllProjects {
		restriction.Projects = append(make([]id.ID, 0, len(principal.ProjectIDs)), principal.ProjectIDs...)
	}
	results, err := api.search.SearchRestricted(ctx, principal.WorkspaceID, principal.ActorID, request, restriction)
	if errors.Is(err, search.ErrNotFound) || errors.Is(err, access.ErrNotFound) {
		return search.Results{}, ErrNotAvailable
	}
	return results, err
}
