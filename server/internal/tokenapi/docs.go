package tokenapi

// Docs. Docs and chat act as the token's creator, so they need a personal token.

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// DocTooLargeDetail is why a doc write failed with pages.ErrTooLarge (DOC_TOO_LARGE_DETAIL).
const DocTooLargeDetail = "A doc can have at most 4,000 blocks (paragraphs, headings, list items and the like, " +
	"nested ones included), before and after a write. Split the content into several docs."

// PageError is TokenApiError::Page: a refusal of the pages store (a pages.Err* sentinel, *pages.InvalidError,
// *pages.VersionConflictError, a trial limit, an access refusal). A database failure or pages.ErrCorrupt is
// never a PageError: it stays an internal error.
type PageError struct{ Err error }

func (e *PageError) Error() string { return e.Err.Error() }
func (e *PageError) Unwrap() error { return e.Err }

// pageErr is From<PageError> for TokenApiError.
func pageErr(err error) error {
	if err == nil {
		return nil
	}
	if isPageRefusal(err) {
		return &PageError{Err: err}
	}
	return err
}

func isPageRefusal(err error) bool {
	for _, known := range []error{pages.ErrNotFound, pages.ErrVersionNotFound, pages.ErrInvalidCursor,
		pages.ErrTeamspaceNotFound, pages.ErrForbidden, pages.ErrMoveToPrivateForbidden, pages.ErrNotTrashed,
		pages.ErrLocked, pages.ErrDatabaseInDatabase, pages.ErrDatabaseTrashed, pages.ErrRowLimit, pages.ErrBusy,
		pages.ErrTooLarge, access.ErrNotFound, access.ErrForbidden} {
		if errors.Is(err, known) {
			return true
		}
	}
	var field *pages.InvalidError
	var conflict *pages.VersionConflictError
	var trial *hooks.TrialLimitReached
	return errors.As(err, &field) || errors.As(err, &conflict) || errors.As(err, &trial)
}

// hiddenPage is hidden_page: doc reads tell no refusal apart from a missing doc; a failing database stays an
// error.
func hiddenPage(err error) error {
	if err == nil {
		return nil
	}
	if isPageRefusal(err) {
		return ErrNotAvailable
	}
	return err
}

// content is content(): the scope, and no docs or chat for a service account.
func (a *Authorized) content(scope apitokens.Scope) error {
	if err := a.need(scope); err != nil {
		return err
	}
	if a.principal.ServiceAccount != nil {
		return ErrNotAvailable
	}
	return nil
}

// DocView is a doc with its content also as Markdown, the format that doc writes take. Version is the page's
// revision, so it changes with co-edits too (schema PublicDoc).
type DocView struct {
	pages.Record
	Markdown string `json:"markdown"`
	// A row of a database: its values, as query_database shows them.
	Values map[string]any `json:"values,omitempty"`
}

// MovedDocView is a doc after a move.
type MovedDocView struct {
	DocView
	DroppedValues uint64 `json:"dropped_values"`
}

// DocVersionView is a stored version of a doc with its content as Markdown.
type DocVersionView struct {
	pages.Version
	Markdown string `json:"markdown"`
}

type NewDoc struct {
	ParentID    *id.ID
	TeamspaceID *id.ID
	Private     *bool
	Title       string
	Icon        *string
	Markdown    string
}

type DocMove struct {
	ParentID    *id.ID
	TeamspaceID *id.ID
	Private     *bool
	Position    *uint64
	DryRun      bool
}

type DocPatch struct {
	Title *string
	// Set with a nil Value clears the icon.
	Icon     pages.Optional[string]
	Markdown *string
}

// docLinks is DocLinks: pages link to /docs/<id> under the titles of the pages that the actor can see; any
// other page stays "Untitled", so a link does not tell what a hidden page is called.
type docLinks struct {
	doc.KeepLinks
	titles map[string]string
}

func (l docLinks) Page(pageID string) (doc.PageLink, bool) {
	link, ok := l.KeepLinks.Page(pageID)
	if !ok {
		return link, false
	}
	if title, found := l.titles[pageID]; found {
		link.Title = title
	}
	return link, true
}

// linkedPages collects the ids in the page and database blocks of blocks, nested blocks included.
func linkedPages(blocks []any, ids map[string]bool) {
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		if block == nil {
			continue
		}
		props, _ := block["props"].(map[string]any)
		var target any
		switch block["type"] {
		case "page":
			target = props["pageId"]
		case "database":
			target = props["databaseId"]
		}
		if text, ok := target.(string); ok {
			ids[text] = true
		}
		if children, ok := block["children"].([]any); ok {
			linkedPages(children, ids)
		}
	}
}

func (a *Authorized) pagesStore() *pages.Store { return pages.NewStore(a.api.db) }

// ListDocs is list_docs. Each doc's version is its revision. With projectID (an approved project), only the
// global docs, the project's teamspace and private docs: the docs of teamspaces linked to other projects are
// left out.
func (a *Authorized) ListDocs(ctx context.Context, projectID *id.ID) (pages.List, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return pages.List{}, err
	}
	p := a.principal
	if projectID != nil && !a.approved(*projectID) {
		return pages.List{}, taskErr(tasks.ErrNotFound)
	}
	list, err := a.pagesStore().Pages(ctx, p.WorkspaceID, p.ActorID)
	if err != nil {
		return pages.List{}, hiddenPage(err)
	}
	if projectID != nil {
		rows, err := a.api.db.Pool().QueryContext(ctx, "SELECT id FROM teamspaces WHERE workspace_id = $1 AND "+
			"project_id IS NOT NULL AND project_id <> $2", p.WorkspaceID.String(), projectID.String())
		if err != nil {
			return pages.List{}, taskErr(err)
		}
		other := map[id.ID]bool{}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return pages.List{}, taskErr(err)
			}
			if parsed, err := id.Parse(raw); err == nil {
				other[parsed] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return pages.List{}, taskErr(err)
		}
		kept := list.Items[:0]
		for _, page := range list.Items {
			if page.TeamspaceID == nil || !other[*page.TeamspaceID] {
				kept = append(kept, page)
			}
		}
		list.Items = kept
	}
	for i := range list.Items {
		list.Items[i].Version = pages.Revision(list.Items[i].Version, list.Items[i].UpdatedAt)
	}
	if list.Items == nil {
		list.Items = []pages.Summary{}
	}
	return list, nil
}

func (a *Authorized) GetDoc(ctx context.Context, pageID id.ID) (DocView, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return DocView{}, err
	}
	p := a.principal
	page, err := a.pagesStore().Get(ctx, p.WorkspaceID, pageID, p.ActorID)
	if err != nil {
		return DocView{}, hiddenPage(err)
	}
	return a.docView(ctx, page)
}

// linkTitles is the titles that the actor can see for the links of the doc pageID: the page tree and the doc's
// own sub-pages (a database row and its sub-pages are not in the tree).
func (a *Authorized) linkTitles(ctx context.Context, pageID id.ID) (map[string]string, error) {
	p := a.principal
	store := a.pagesStore()
	tree, err := store.Pages(ctx, p.WorkspaceID, p.ActorID)
	if err != nil {
		return nil, hiddenPage(err)
	}
	sub, err := store.Descendants(ctx, p.WorkspaceID, pageID, p.ActorID)
	if err != nil {
		return nil, hiddenPage(err)
	}
	titles := map[string]string{}
	for _, summary := range append(tree.Items, sub.Items...) {
		titles[summary.ID.String()] = summary.Title
	}
	return titles, nil
}

func (a *Authorized) docView(ctx context.Context, page pages.Record) (DocView, error) {
	markdown, err := a.markdown(ctx, page.ID, page.Content)
	if err != nil {
		return DocView{}, err
	}
	values, err := a.rowValues(ctx, page)
	if err != nil {
		return DocView{}, err
	}
	page.Version = pages.Revision(page.Version, page.UpdatedAt)
	return DocView{Record: page, Markdown: markdown, Values: values}, nil
}

// markdown is blocks of the doc pageID as Markdown, with links to the pages that the actor can see.
func (a *Authorized) markdown(ctx context.Context, pageID id.ID, blocks []any) (string, error) {
	linked := map[string]bool{}
	linkedPages(blocks, linked)
	titles := map[string]string{}
	if len(linked) > 0 {
		all, err := a.linkTitles(ctx, pageID)
		if err != nil {
			return "", err
		}
		for key, title := range all {
			if linked[key] {
				titles[key] = title
			}
		}
	}
	return doc.BlocksToMarkdown(blocks, docLinks{titles: titles}), nil
}

// rowValues is the values of page when it is a row of a database, as query_database shows them.
func (a *Authorized) rowValues(ctx context.Context, page pages.Record) (map[string]any, error) {
	if page.DatabaseID == nil {
		return nil, nil
	}
	p := a.principal
	row, err := databases.NewStore(a.api.db).AgentRow(ctx, p.WorkspaceID, *page.DatabaseID, page.ID, p.ActorID,
		a.api.webOrigin)
	if err != nil {
		if isDatabaseRefusal(err) {
			// A template of the database, or a database the reader cannot see.
			return nil, nil
		}
		return nil, err
	}
	if row.Values == nil {
		return map[string]any{}, nil
	}
	return row.Values, nil
}

// blocks is doc blocks from Markdown; @Name mentions of workspace members become mentions.
func (a *Authorized) blocks(ctx context.Context, markdown string) ([]any, error) {
	members, err := collab.Members(ctx, a.api.db.Pool(), a.principal.WorkspaceID)
	if err != nil {
		return nil, err
	}
	return doc.MarkdownToBlocks(markdown, members), nil
}

func (a *Authorized) CreateDoc(ctx context.Context, input NewDoc) (DocView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return DocView{}, err
	}
	if err := validateDocInput(&input.Title, input.Icon, &input.Markdown); err != nil {
		return DocView{}, err
	}
	content := []any{}
	if strings.TrimSpace(input.Markdown) != "" {
		blocks, err := a.blocks(ctx, input.Markdown)
		if err != nil {
			return DocView{}, err
		}
		content = blocks
	}
	if doc.BlockCount(content) > doc.MaxBlocks {
		return DocView{}, &PageError{Err: pages.ErrTooLarge}
	}
	p := a.principal
	page, err := a.pagesStore().CreateWithContent(ctx, p.WorkspaceID, p.ActorID, pages.CreatePage{Kind: pages.KindPage,
		ParentID: input.ParentID, Space: pages.SpaceRequest{TeamspaceID: input.TeamspaceID, Private: input.Private},
		Title: input.Title, Icon: input.Icon}, content, a.requestID, timestamp.Now())
	if err != nil {
		return DocView{}, pageErr(err)
	}
	return a.docView(ctx, page)
}

// UpdateDoc: expectedVersion is the doc's version as read (its revision).
func (a *Authorized) UpdateDoc(ctx context.Context, pageID id.ID, expectedVersion uint64, patch DocPatch) (DocView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return DocView{}, err
	}
	if err := validateDocInput(patch.Title, patch.Icon.Value, patch.Markdown); err != nil {
		return DocView{}, err
	}
	p := a.principal
	changes := pages.Changes{Title: patch.Title, Icon: patch.Icon}
	store := a.pagesStore()
	var page pages.Record
	var err error
	if patch.Markdown != nil {
		// Merged onto the current document with the links of docView, so the blocks the Markdown leaves as read
		// stay exactly as they are.
		titles, err := a.linkTitles(ctx, pageID)
		if err != nil {
			return DocView{}, err
		}
		members, err := collab.Members(ctx, a.api.db.Pool(), p.WorkspaceID)
		if err != nil {
			return DocView{}, err
		}
		page, err = store.UpdateMarkdownAtRevision(ctx, p.WorkspaceID, pageID, p.ActorID, expectedVersion, changes,
			pages.MarkdownContent{Markdown: *patch.Markdown, Members: members, Links: docLinks{titles: titles}},
			a.requestID, timestamp.Now())
		if err != nil {
			return DocView{}, pageErr(err)
		}
	} else {
		page, err = store.UpdateAtRevision(ctx, p.WorkspaceID, pageID, p.ActorID, expectedVersion, changes, a.requestID,
			timestamp.Now())
		if err != nil {
			return DocView{}, pageErr(err)
		}
	}
	return a.docView(ctx, page)
}

// DeleteDoc moves the doc and its sub-docs to the trash.
func (a *Authorized) DeleteDoc(ctx context.Context, pageID id.ID, expectedVersion uint64) error {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return err
	}
	p := a.principal
	return pageErr(a.pagesStore().DeleteAtRevision(ctx, p.WorkspaceID, pageID, p.ActorID, expectedVersion, a.requestID,
		timestamp.Now()))
}

func (a *Authorized) MoveDoc(ctx context.Context, pageID id.ID, expectedVersion uint64, target DocMove) (MovedDocView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return MovedDocView{}, err
	}
	p := a.principal
	position := int64(math.MaxInt64)
	if target.Position != nil && *target.Position <= math.MaxInt64 {
		position = int64(*target.Position)
	}
	moved, err := a.pagesStore().MoveAtRevision(ctx, p.WorkspaceID, pageID, p.ActorID, expectedVersion, target.ParentID,
		pages.SpaceRequest{TeamspaceID: target.TeamspaceID, Private: target.Private}, position, target.DryRun,
		a.requestID, timestamp.Now())
	if err != nil {
		return MovedDocView{}, pageErr(err)
	}
	view, err := a.docView(ctx, moved.Record)
	if err != nil {
		return MovedDocView{}, err
	}
	return MovedDocView{DocView: view, DroppedValues: moved.DroppedValues}, nil
}

// DocVersions is the history of a doc, newest first, without content.
func (a *Authorized) DocVersions(ctx context.Context, pageID id.ID, cursor *string, limit *int) (pages.VersionList, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return pages.VersionList{}, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return pages.VersionList{}, err
	}
	p := a.principal
	list, err := a.pagesStore().Versions(ctx, p.WorkspaceID, pageID, p.ActorID, cursor, n)
	if errors.Is(err, pages.ErrInvalidCursor) {
		return list, &PageError{Err: err}
	}
	return list, hiddenPage(err)
}

func (a *Authorized) DocVersion(ctx context.Context, pageID, versionID id.ID) (DocVersionView, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return DocVersionView{}, err
	}
	p := a.principal
	version, err := a.pagesStore().Version(ctx, p.WorkspaceID, pageID, versionID, p.ActorID)
	if err != nil {
		return DocVersionView{}, hiddenPage(err)
	}
	markdown, err := a.markdown(ctx, pageID, version.Content)
	if err != nil {
		return DocVersionView{}, err
	}
	return DocVersionView{Version: version, Markdown: markdown}, nil
}

// validateDocInput: the limits of the web editor for the title and icon; content up to 200,000 bytes.
func validateDocInput(title, icon, markdown *string) error {
	if (title != nil && (utf8.RuneCountInString(*title) > 500 || len(*title) > 2000)) ||
		(icon != nil && (utf8.RuneCountInString(*icon) > 64 || len(*icon) > 256)) ||
		(markdown != nil && len(*markdown) > 200_000) {
		return invalid("Invalid doc title, icon or markdown")
	}
	return nil
}

// isDatabaseRefusal: a databases store error other than a failing database or corrupt data.
func isDatabaseRefusal(err error) bool {
	if errors.Is(err, databases.ErrCorrupt) {
		return false
	}
	for _, known := range []error{databases.ErrNotFound, databases.ErrPropertyNotFound, databases.ErrViewNotFound,
		databases.ErrLinkNotFound, databases.ErrTemplateNotFound, databases.ErrTemplateLimit, databases.ErrLocked,
		databases.ErrRowLimit, databases.ErrPropertyLimit, databases.ErrViewLimit, databases.ErrLinkViewLimit,
		databases.ErrLastView, databases.ErrInvalidCursor, databases.ErrFormClosed, databases.ErrFormRateLimit, databases.ErrTitleProperty,
		databases.ErrIndexing, access.ErrNotFound, access.ErrForbidden} {
		if errors.Is(err, known) {
			return true
		}
	}
	var field *databases.InvalidError
	var formula *databases.FormulaInvalidError
	var trial *hooks.TrialLimitReached
	var unsupported *databases.QueryUnsupportedError
	return errors.As(err, &field) || errors.As(err, &formula) || errors.As(err, &trial) || errors.As(err, &unsupported)
}

// DatabaseError is TokenApiError::Database: a refusal of the databases store other than not found.
type DatabaseError struct{ Err error }

func (e *DatabaseError) Error() string { return e.Err.Error() }
func (e *DatabaseError) Unwrap() error { return e.Err }
