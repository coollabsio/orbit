package tokenapi

// Databases (Notion-style tables of pages) as the token user sees them: schema, rows by
// property name, properties, views and linked views. Docs scopes, and no service accounts.

import (
	"context"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// NewDatabaseRow is a create_database_row.
type NewDatabaseRow struct {
	Title      string
	Values     map[string]any
	Markdown   string
	TemplateID *id.ID
}

// DatabaseRowPatch is an update_database_row: a nil title stays.
type DatabaseRowPatch struct {
	Title  *string
	Values map[string]any
}

// NewDatabase is a create_database.
type NewDatabase struct {
	ParentID    *id.ID
	TeamspaceID *id.ID
	Private     *bool
	Title       string
	Icon        *string
	Properties  []databases.AgentPropertySpec
	Views       []databases.AgentViewSpec
}

// LinkedDatabase is a new linked view of a database in a doc (schema PublicLinkedDatabase).
type LinkedDatabase struct {
	LinkID     id.ID                       `json:"link_id"`
	DatabaseID id.ID                       `json:"database_id"`
	HostPageID id.ID                       `json:"host_page_id"`
	Views      []databases.AgentViewDetail `json:"views"`
}

// databaseErr is From<DatabaseError> for TokenApiError.
func databaseErr(err error) error {
	var trial *hooks.TrialLimitReached
	switch {
	case err == nil:
		return nil
	case errors.Is(err, databases.ErrNotFound):
		return ErrNotAvailable
	case errors.As(err, &trial):
		return &PageError{Err: err}
	case isDatabaseRefusal(err):
		return &DatabaseError{Err: err}
	}
	return err
}

func (a *Authorized) databaseStore(scope apitokens.Scope) (*databases.Store, error) {
	if err := a.content(scope); err != nil {
		return nil, err
	}
	return databases.NewStore(a.api.db), nil
}

func (a *Authorized) CreateDatabase(ctx context.Context, input NewDatabase) (databases.AgentDatabase, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentDatabase{}, err
	}
	if err := validateDocInput(&input.Title, input.Icon, nil); err != nil {
		return databases.AgentDatabase{}, err
	}
	p := a.principal
	schema, err := store.AgentSchema(ctx, p.WorkspaceID, p.ActorID, input.Properties, input.Views)
	if err != nil {
		return databases.AgentDatabase{}, databaseErr(err)
	}
	page, err := a.pagesStore().CreateDatabaseWithID(ctx, id.New(), p.WorkspaceID, p.ActorID, pages.CreatePage{
		Kind: pages.KindDatabase, ParentID: input.ParentID,
		Space: pages.SpaceRequest{TeamspaceID: input.TeamspaceID, Private: input.Private},
		Title: input.Title, Icon: input.Icon}, schema, a.requestID, timestamp.Now())
	if err != nil {
		return databases.AgentDatabase{}, pageErr(err)
	}
	return a.readDatabase(ctx, store, page.ID)
}

func (a *Authorized) GetDatabase(ctx context.Context, databaseID id.ID) (databases.AgentDatabase, error) {
	store, err := a.databaseStore(apitokens.DocsRead)
	if err != nil {
		return databases.AgentDatabase{}, err
	}
	return a.readDatabase(ctx, store, databaseID)
}

func (a *Authorized) readDatabase(ctx context.Context, store *databases.Store, databaseID id.ID) (databases.AgentDatabase, error) {
	p := a.principal
	database, err := store.AgentDatabase(ctx, p.WorkspaceID, databaseID, p.ActorID, a.api.webOrigin)
	return database, databaseErr(err)
}

func (a *Authorized) QueryDatabase(ctx context.Context, databaseID id.ID, query databases.AgentQuery) (databases.AgentRowPage, error) {
	store, err := a.databaseStore(apitokens.DocsRead)
	if err != nil {
		return databases.AgentRowPage{}, err
	}
	if query.Cursor != nil && len(*query.Cursor) > 200 {
		return databases.AgentRowPage{}, &DatabaseError{Err: &databases.InvalidError{Field: "cursor"}}
	}
	p := a.principal
	rows, err := store.AgentQuery(ctx, p.WorkspaceID, databaseID, p.ActorID, query, a.api.webOrigin)
	return rows, databaseErr(err)
}

func (a *Authorized) CreateDatabaseRow(ctx context.Context, databaseID id.ID, input NewDatabaseRow) (databases.AgentRow, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentRow{}, err
	}
	if err := validateDocInput(&input.Title, nil, &input.Markdown); err != nil {
		return databases.AgentRow{}, err
	}
	markdown := strings.TrimSpace(input.Markdown)
	if markdown != "" {
		blocks, err := a.blocks(ctx, markdown)
		if err != nil {
			return databases.AgentRow{}, err
		}
		if doc.BlockCount(blocks) > doc.MaxBlocks {
			return databases.AgentRow{}, &PageError{Err: pages.ErrTooLarge}
		}
	}
	p := a.principal
	values, err := store.AgentValues(ctx, p.WorkspaceID, databaseID, p.ActorID, input.Values)
	if err != nil {
		return databases.AgentRow{}, databaseErr(err)
	}
	ids := valueIDs(values)
	row := databases.NewRow{Title: input.Title, Values: values}
	now := timestamp.Now()
	var created databases.DatabaseRow
	if input.TemplateID != nil {
		created, err = store.CreateRowFromTemplate(ctx, p.WorkspaceID, databaseID, p.ActorID, row, *input.TemplateID,
			nil, a.requestID, now)
	} else {
		created, err = store.CreateRow(ctx, p.WorkspaceID, databaseID, p.ActorID, row, a.requestID, now)
	}
	if err != nil {
		return databases.AgentRow{}, databaseErr(databases.AgentValueError(err, input.Values, ids))
	}
	if markdown != "" {
		page, err := a.rowPage(ctx, created.ID)
		if err != nil {
			return databases.AgentRow{}, err
		}
		body := input.Markdown
		if _, err := a.UpdateDoc(ctx, created.ID, pages.Revision(page.Version, page.UpdatedAt),
			DocPatch{Markdown: &body}); err != nil {
			return databases.AgentRow{}, err
		}
	}
	out, err := store.AgentRow(ctx, p.WorkspaceID, databaseID, created.ID, p.ActorID, a.api.webOrigin)
	return out, databaseErr(err)
}

func (a *Authorized) UpdateDatabaseRow(ctx context.Context, databaseID, rowID id.ID, patch DatabaseRowPatch) (databases.AgentRow, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentRow{}, err
	}
	if len(patch.Values) == 0 && patch.Title == nil {
		return databases.AgentRow{}, invalid("Send values or a title")
	}
	if err := validateDocInput(patch.Title, nil, nil); err != nil {
		return databases.AgentRow{}, err
	}
	p := a.principal
	if _, err := store.AgentRow(ctx, p.WorkspaceID, databaseID, rowID, p.ActorID, a.api.webOrigin); err != nil {
		return databases.AgentRow{}, databaseErr(err)
	}
	if len(patch.Values) > 0 {
		values, err := store.AgentValues(ctx, p.WorkspaceID, databaseID, p.ActorID, patch.Values)
		if err != nil {
			return databases.AgentRow{}, databaseErr(err)
		}
		ids := valueIDs(values)
		if _, err := store.UpdateValues(ctx, p.WorkspaceID, databaseID, rowID, p.ActorID, values, a.requestID,
			timestamp.Now()); err != nil {
			return databases.AgentRow{}, databaseErr(databases.AgentValueError(err, patch.Values, ids))
		}
	}
	if patch.Title != nil {
		page, err := a.rowPage(ctx, rowID)
		if err != nil {
			return databases.AgentRow{}, err
		}
		if _, err := a.pagesStore().UpdateAtRevision(ctx, p.WorkspaceID, rowID, p.ActorID,
			pages.Revision(page.Version, page.UpdatedAt), pages.Changes{Title: patch.Title}, a.requestID,
			timestamp.Now()); err != nil {
			return databases.AgentRow{}, pageErr(err)
		}
	}
	out, err := store.AgentRow(ctx, p.WorkspaceID, databaseID, rowID, p.ActorID, a.api.webOrigin)
	return out, databaseErr(err)
}

func (a *Authorized) TrashDatabaseRows(ctx context.Context, databaseID id.ID, rowIDs []id.ID) (uint64, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return 0, err
	}
	p := a.principal
	trashed, err := store.AgentTrashRows(ctx, p.WorkspaceID, databaseID, p.ActorID, rowIDs, a.requestID, timestamp.Now())
	return trashed, databaseErr(err)
}

func (a *Authorized) CreateDatabaseProperty(ctx context.Context, databaseID id.ID, name, propertyType string,
	config any, position *int64) (databases.DatabaseProperty, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.DatabaseProperty{}, err
	}
	p := a.principal
	property, err := store.AgentCreateProperty(ctx, p.WorkspaceID, databaseID, p.ActorID, name, propertyType, config,
		position, a.requestID, timestamp.Now())
	return property, databaseErr(err)
}

func (a *Authorized) UpdateDatabaseProperty(ctx context.Context, databaseID id.ID, key string,
	changes databases.AgentPropertyChanges) (databases.PropertyUpdate, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.PropertyUpdate{}, err
	}
	p := a.principal
	update, err := store.AgentUpdateProperty(ctx, p.WorkspaceID, databaseID, p.ActorID, key, changes, a.requestID,
		timestamp.Now())
	return update, databaseErr(err)
}

func (a *Authorized) DeleteDatabaseProperty(ctx context.Context, databaseID id.ID, key string) (id.ID, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return id.ID{}, err
	}
	p := a.principal
	deleted, err := store.AgentDeleteProperty(ctx, p.WorkspaceID, databaseID, p.ActorID, key, a.requestID, timestamp.Now())
	return deleted, databaseErr(err)
}

// rowPage is the row's page, for a write at its revision.
func (a *Authorized) rowPage(ctx context.Context, rowID id.ID) (pages.Record, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return pages.Record{}, err
	}
	p := a.principal
	page, err := a.pagesStore().Get(ctx, p.WorkspaceID, rowID, p.ActorID)
	return page, hiddenPage(err)
}

func (a *Authorized) DatabaseViews(ctx context.Context, databaseID id.ID, link *id.ID) ([]databases.AgentViewDetail, error) {
	store, err := a.databaseStore(apitokens.DocsRead)
	if err != nil {
		return nil, err
	}
	p := a.principal
	views, err := store.AgentViews(ctx, p.WorkspaceID, databaseID, p.ActorID, link)
	return views, databaseErr(err)
}

func (a *Authorized) DatabaseView(ctx context.Context, databaseID, viewID id.ID, link *id.ID) (databases.AgentViewDetail, error) {
	views, err := a.DatabaseViews(ctx, databaseID, link)
	if err != nil {
		return databases.AgentViewDetail{}, err
	}
	for _, view := range views {
		if view.ID == viewID {
			return view, nil
		}
	}
	return databases.AgentViewDetail{}, &DatabaseError{Err: databases.ErrViewNotFound}
}

func (a *Authorized) CreateDatabaseView(ctx context.Context, databaseID id.ID, link *id.ID,
	spec databases.AgentViewSpec) (databases.AgentViewDetail, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentViewDetail{}, err
	}
	p := a.principal
	view, err := store.AgentCreateView(ctx, p.WorkspaceID, databaseID, p.ActorID, spec, link, a.requestID, timestamp.Now())
	return view, databaseErr(err)
}

func (a *Authorized) UpdateDatabaseView(ctx context.Context, databaseID, viewID id.ID, link *id.ID,
	changes databases.AgentViewChanges) (databases.AgentViewDetail, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return databases.AgentViewDetail{}, err
	}
	p := a.principal
	view, err := store.AgentUpdateView(ctx, p.WorkspaceID, databaseID, p.ActorID, viewID, link, changes, a.requestID,
		timestamp.Now())
	return view, databaseErr(err)
}

func (a *Authorized) DeleteDatabaseView(ctx context.Context, databaseID, viewID id.ID, link *id.ID) error {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return err
	}
	p := a.principal
	return databaseErr(store.DeleteView(ctx, p.WorkspaceID, databaseID, viewID, link, p.ActorID, a.requestID,
		timestamp.Now()))
}

// CreateDatabaseLink adds a linked view of the database at the end of a doc. When the doc write fails, the link
// is deleted again.
func (a *Authorized) CreateDatabaseLink(ctx context.Context, databaseID, hostPageID id.ID, fromViewID *id.ID) (LinkedDatabase, error) {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return LinkedDatabase{}, err
	}
	p := a.principal
	pagesStore := a.pagesStore()
	host, err := pagesStore.Get(ctx, p.WorkspaceID, hostPageID, p.ActorID)
	if err != nil {
		return LinkedDatabase{}, hiddenPage(err)
	}
	if host.Kind != pages.KindPage {
		return LinkedDatabase{}, &DatabaseError{Err: &databases.InvalidError{Field: "host_page_id"}}
	}
	content := append([]any{}, host.Content...)
	if doc.BlockCount(content) >= doc.MaxBlocks {
		return LinkedDatabase{}, &PageError{Err: pages.ErrTooLarge}
	}
	now := timestamp.Now()
	linked, err := store.CreateLink(ctx, p.WorkspaceID, databaseID, p.ActorID, host.ID, fromViewID, a.requestID, now)
	if err != nil {
		return LinkedDatabase{}, databaseErr(err)
	}
	content = append(content, databases.LinkBlock(databaseID, linked.Link.ID))
	if _, err := pagesStore.UpdateAtRevision(ctx, p.WorkspaceID, host.ID, p.ActorID,
		pages.Revision(host.Version, host.UpdatedAt), pages.Changes{Content: content, HasContent: true}, a.requestID,
		now); err != nil {
		_ = store.DeleteLink(context.WithoutCancel(ctx), p.WorkspaceID, databaseID, linked.Link.ID, p.ActorID,
			a.requestID, now)
		return LinkedDatabase{}, pageErr(err)
	}
	views, err := store.AgentViews(ctx, p.WorkspaceID, databaseID, p.ActorID, &linked.Link.ID)
	if err != nil {
		return LinkedDatabase{}, databaseErr(err)
	}
	return LinkedDatabase{LinkID: linked.Link.ID, DatabaseID: databaseID, HostPageID: host.ID, Views: views}, nil
}

// DeleteDatabaseLink takes the linked view out of its doc, then deletes it.
func (a *Authorized) DeleteDatabaseLink(ctx context.Context, databaseID, linkID id.ID) error {
	store, err := a.databaseStore(apitokens.DocsWrite)
	if err != nil {
		return err
	}
	p := a.principal
	hostID, err := store.LinkHost(ctx, p.WorkspaceID, databaseID, linkID, p.ActorID)
	if err != nil {
		return databaseErr(err)
	}
	now := timestamp.Now()
	pagesStore := a.pagesStore()
	host, err := pagesStore.Get(ctx, p.WorkspaceID, hostID, p.ActorID)
	if err != nil {
		return hiddenPage(err)
	}
	content := databases.WithoutLinkBlocks(host.Content, linkID)
	if !doc.Equal(content, host.Content) {
		if _, err := pagesStore.UpdateAtRevision(ctx, p.WorkspaceID, host.ID, p.ActorID,
			pages.Revision(host.Version, host.UpdatedAt), pages.Changes{Content: content, HasContent: true},
			a.requestID, now); err != nil {
			return pageErr(err)
		}
	}
	return databaseErr(store.DeleteLink(ctx, p.WorkspaceID, databaseID, linkID, p.ActorID, a.requestID, now))
}

func valueIDs(values []databases.RawValue) []id.ID {
	ids := make([]id.ID, len(values))
	for i, value := range values {
		ids[i] = value.PropertyID
	}
	return ids
}
