package apitokens

import (
	"slices"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Principal is ApiTokenPrincipal: an authenticated credential.
type Principal struct {
	TokenID     id.ID
	WorkspaceID id.ID
	// ProjectIDs are the approved projects, read again on each request, so an all-projects credential also
	// covers projects created after it. Never nil.
	ProjectIDs []id.ID
	// AllProjects: the credential covers every live project, including projects created later.
	AllProjects bool
	CreatorID   id.ID
	// ActorID is the member whose access a request is checked with: the creator of a personal token, the
	// workspace owner for a service account.
	ActorID        id.ID
	ServiceAccount *ServiceAccount
	Scopes         []Scope
	// Via names the in-process credential that writes for the member, such as "Orbit assistant": the activity
	// shows "Alice via Orbit assistant". Empty for API tokens and OAuth connections.
	Via string
}

// ServiceAccount is the non-login identity a token acts as; reads still use the creator's membership.
type ServiceAccount struct {
	ID   id.ID
	Name string
}

// Allows is ApiTokenPrincipal::allows: the scope, or the write scope that includes it.
func (p *Principal) Allows(scope Scope) bool {
	var write Scope
	switch scope {
	case TasksRead:
		write = TasksWrite
	case DocsRead:
		write = DocsWrite
	case MailRead:
		write = MailWrite
	}
	return slices.Contains(p.Scopes, scope) || (write != "" && slices.Contains(p.Scopes, write))
}

// Has reports whether the principal holds exactly scope (principal.scopes.contains).
func (p *Principal) Has(scope Scope) bool { return slices.Contains(p.Scopes, scope) }
