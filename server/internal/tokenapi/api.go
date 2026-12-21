// Package tokenapi holds what a scoped credential (an API token or an OAuth grant) may read and change.
// MCP tools and the public REST API are thin layers over it, so the credential's limits live in one place: its
// workspace, its approved projects, its scopes, the billing write guard, and no docs or chat for service
// accounts.
package tokenapi

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// The errors of TokenApiError without data. A domain error comes wrapped (TaskError, …); any other error is
// TokenApiError::Internal (logged, never shown).
var (
	// ErrMissingScope: the credential lacks the scope of the operation.
	ErrMissingScope = errors.New("the credential lacks the scope of the operation")
	// ErrReadOnly: a write in a workspace without an active subscription.
	ErrReadOnly           = errors.New("the workspace is read-only")
	ErrBillingUnavailable = errors.New("billing is unavailable")
	// ErrNotAvailable: outside the grant, hidden, or missing; callers must not tell these apart.
	ErrNotAvailable = errors.New("resource is not available")
	// ErrPurgeForbidden: deleting a task forever takes a workspace owner or admin.
	ErrPurgeForbidden = errors.New("only owners and admins may delete tasks forever")
	// ErrAllProjectsRequired: creating a project takes a credential for all projects.
	ErrAllProjectsRequired = errors.New("creating a project needs an all-projects credential")
	// ErrImportForbidden: a tasks:import credential whose creator is no longer an owner or admin.
	ErrImportForbidden = errors.New("import writes need an owner or admin")
)

// InvalidError is TokenApiError::Invalid: a bad argument, with the text the caller sees.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(message string) error { return &InvalidError{Message: message} }

// ConflictError is TokenApiError::Conflict (409): what to change first.
type ConflictError struct{ Message string }

func (e *ConflictError) Error() string { return e.Message }

// ForbiddenError is TokenApiError::Forbidden (403): the creator lacks the role or permission, and why.
type ForbiddenError struct{ Message string }

func (e *ForbiddenError) Error() string { return e.Message }

// TooLargeError is TokenApiError::TooLarge (413): a problem code and what to do.
type TooLargeError struct{ Code, Detail string }

func (e *TooLargeError) Error() string { return e.Detail }

// TaskError is TokenApiError::Task: an error of the tasks store (tasks.Err*, *tasks.InvalidError, a database
// error, …). TaskError never holds a *tasks.RefusedError: that one becomes an InvalidError.
type TaskError struct{ Err error }

func (e *TaskError) Error() string { return e.Err.Error() }
func (e *TaskError) Unwrap() error { return e.Err }

// taskErr is From<TaskError> for TokenApiError.
func taskErr(err error) error {
	if err == nil {
		return nil
	}
	var refused *tasks.RefusedError
	if errors.As(err, &refused) {
		return invalid(refused.Message)
	}
	var already *TaskError
	if errors.As(err, &already) {
		return err
	}
	return &TaskError{Err: err}
}

// Priorities are the task priorities.
var Priorities = []string{"none", "low", "medium", "high", "urgent"}

// defaultProjectColor is the web app's second project color, indigo.
const defaultProjectColor = "#6366f1"

// TokenApi is the shared state of every credential's calls.
type TokenApi struct {
	db    *db.Database
	tasks *tasks.Store
	// webOrigin is the origin of the web app, for the url of each task; no trailing slash.
	webOrigin string
	// uploads stores files (attachments, doc files, chat files); nil in tests that need none.
	uploads *files.UploadService
	// mail is the server's mail store; nil without mail (no app key).
	mail *mailstore.Store
	// search is the search over everything (`search`); nil without it.
	search *search.Service
}

func New(database *db.Database, webOrigin string) *TokenApi {
	return &TokenApi{db: database, tasks: tasks.NewStore(database), webOrigin: strings.TrimRight(webOrigin, "/")}
}

// WithUploads gives the API the server's upload service (with_uploads).
func (api *TokenApi) WithUploads(uploads *files.UploadService) *TokenApi {
	api.uploads = uploads
	return api
}

// Database is the database the API reads and writes.
func (api *TokenApi) Database() *db.Database { return api.db }

// Authorized is a credential's calls with one scope checked (Authorized<'a>).
type Authorized struct {
	api       *TokenApi
	principal *apitokens.Principal
	scope     apitokens.Scope
	requestID string
}

// Authorize checks scope (and, for writes, that the workspace is writable) once per request. Every operation of
// the result checks that it was authorized for its own scope.
func (api *TokenApi) Authorize(ctx context.Context, principal *apitokens.Principal, scope apitokens.Scope,
	requestID string) (*Authorized, error) {
	if !principal.Allows(scope) {
		return nil, ErrMissingScope
	}
	if scope == apitokens.TasksWrite || scope == apitokens.DocsWrite {
		access, err := hooks.WriteAccess(ctx, principal.WorkspaceID)
		if err != nil {
			return nil, ErrBillingUnavailable
		}
		if access == hooks.AccessReadOnly {
			return nil, ErrReadOnly
		}
	}
	// Import writes can backdate work and name other members as its authors, so they stay with owners and
	// admins: checked on each write, as the creator's role can change.
	if scope == apitokens.TasksWrite && principal.Has(apitokens.TasksImport) {
		actor, err := access.Actor(ctx, api.db.Pool(), principal.WorkspaceID, principal.ActorID)
		if err != nil {
			return nil, err
		}
		if actor == nil || !actor.Can(policy.APITokensManage) {
			return nil, ErrImportForbidden
		}
	}
	return &Authorized{api: api, principal: principal, scope: scope, requestID: requestID}, nil
}

// Principal is the credential the calls act for.
func (a *Authorized) Principal() *apitokens.Principal { return a.principal }

func (a *Authorized) need(scope apitokens.Scope) error {
	if a.scope != scope {
		return ErrMissingScope
	}
	return nil
}

func (a *Authorized) approved(projectID id.ID) bool {
	return slices.Contains(a.principal.ProjectIDs, projectID)
}

// importing: a tasks:import credential; its writes notify nobody and run no automation, and may keep the source
// tool's dates, numbers, authors and IDs.
func (a *Authorized) importing() bool { return a.principal.Has(apitokens.TasksImport) }

// granted is the task store limited to the credential's projects, attributing writes to it.
func (a *Authorized) granted() *tasks.Store {
	store := a.api.tasks
	if a.importing() {
		store = store.WithImport()
	}
	return store.WithProjectGrant(a.principal.ProjectIDs).WithToken(a.tokenActor()).WithRevisions()
}

// tokenActor is the credential that task writes are attributed to.
func (a *Authorized) tokenActor() tasks.TokenActor {
	token := tasks.TokenActor{TokenID: a.principal.TokenID, Via: a.principal.Via}
	if account := a.principal.ServiceAccount; account != nil {
		token.ServiceAccount = &tasks.ServiceAccount{ID: account.ID, Name: account.Name}
	}
	return token
}

// Me is the credential, its workspace and its identity.
type Me struct {
	Token     TokenInfo `json:"token"`
	Workspace Named     `json:"workspace"`
	// Every workspace the credential may use, with its access there. An API token has one; an OAuth connection
	// can have several.
	Workspaces []WorkspaceGrant `json:"workspaces"`
	// The token's creator; null for a service-account token.
	User *UserInfo `json:"user"`
	// Set for a service-account token.
	ServiceAccount *Named `json:"service_account"`
}

type WorkspaceGrant struct {
	ID         id.ID             `json:"id"`
	Name       string            `json:"name"`
	Scopes     []apitokens.Scope `json:"scopes"`
	ProjectIDs []id.ID           `json:"project_ids"`
}

type TokenInfo struct {
	ID         id.ID             `json:"id"`
	Name       string            `json:"name"`
	Scopes     []apitokens.Scope `json:"scopes"`
	ProjectIDs []id.ID           `json:"project_ids"`
	ExpiresAt  *timestamp.Millis `json:"expires_at"`
}

type UserInfo struct {
	ID          id.ID  `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

// MemberView is a workspace member as the public API shows it: no email or role.
type MemberView struct {
	UserID      id.ID  `json:"user_id"`
	DisplayName string `json:"display_name"`
}

// Me needs no scope. all is every workspace of the connection (an API token has one); principal is the one that
// workspace and token describe.
func (api *TokenApi) Me(ctx context.Context, principal *apitokens.Principal, all []*apitokens.Principal) (*Me, error) {
	// An OAuth connection has no api_tokens row: its grant ID stands in for the token ID.
	var workspaceName string
	var tokenName, email, displayName sql.NullString
	var expiresAt sql.NullInt64
	err := api.db.Pool().QueryRowContext(ctx, "SELECT workspaces.name AS workspace_name, api_tokens.name, "+
		"api_tokens.expires_at, users.email, users.display_name FROM workspaces "+
		"LEFT JOIN api_tokens ON api_tokens.id = $1 AND api_tokens.workspace_id = workspaces.id "+
		"LEFT JOIN users ON users.id = $3 WHERE workspaces.id = $2",
		principal.TokenID, principal.WorkspaceID, principal.CreatorID).
		Scan(&workspaceName, &tokenName, &expiresAt, &email, &displayName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotAvailable
	}
	if err != nil {
		return nil, err
	}
	me := &Me{Workspace: Named{ID: principal.WorkspaceID, Name: workspaceName}, Workspaces: []WorkspaceGrant{}}
	if account := principal.ServiceAccount; account != nil {
		me.ServiceAccount = &Named{ID: account.ID, Name: account.Name}
	} else {
		me.User = &UserInfo{ID: principal.CreatorID, Email: email.String, DisplayName: displayName.String}
	}
	for _, other := range all {
		var name string
		if err := api.db.Pool().QueryRowContext(ctx, "SELECT name FROM workspaces WHERE id = $1",
			other.WorkspaceID).Scan(&name); err != nil {
			return nil, err
		}
		me.Workspaces = append(me.Workspaces, WorkspaceGrant{ID: other.WorkspaceID, Name: name,
			Scopes: other.Scopes, ProjectIDs: other.ProjectIDs})
	}
	name := "OAuth connection"
	if tokenName.Valid {
		name = tokenName.String
	} else if principal.Via != "" {
		name = principal.Via
	}
	me.Token = TokenInfo{ID: principal.TokenID, Name: name, Scopes: principal.Scopes, ProjectIDs: principal.ProjectIDs}
	if expiresAt.Valid {
		at := timestamp.Millis(expiresAt.Int64)
		me.Token.ExpiresAt = &at
	}
	return me, nil
}
