package tokenapi

// Doc search, recent docs, favorites, duplicate, lock, version restore, purge, teamspaces
// and doc comment edits. All of it acts as the token's user: a service account gets ErrNotAvailable.

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pagecomments"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
)

const (
	docNotTrashed     = "Only a doc in the trash, trashed itself (not with its parent doc), can be deleted forever"
	docPurgeForbidden = "Deleting teamspace docs forever needs a workspace owner or admin; members delete their own private docs"
	teamspaceProject  = "project_id must be a project approved for this token (see list_projects)"
)

// TeamspacePatch is an update_teamspace: an unset field stays; Icon and ProjectID set to nil clear.
type TeamspacePatch struct {
	Name      *string
	Icon      httpx.Patch[string]
	ProjectID httpx.Patch[id.ID]
}

func (a *Authorized) SearchDocs(ctx context.Context, query string) (pages.Search, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return pages.Search{}, err
	}
	if strings.TrimSpace(query) == "" || utf8.RuneCountInString(query) > 200 || len(query) > 800 {
		return pages.Search{}, invalid("A search query has 1 to 200 characters")
	}
	p := a.principal
	found, err := a.pagesStore().Search(ctx, p.WorkspaceID, p.ActorID, query)
	return found, hiddenPage(err)
}

func (a *Authorized) RecentDocs(ctx context.Context, limit *uint) (pages.RecentPageList, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return pages.RecentPageList{}, err
	}
	n := uint(pages.RecentDefaultLimit)
	if limit != nil {
		n = *limit
	}
	if n < 1 || n > pages.RecentMaxLimit {
		return pages.RecentPageList{}, invalid("limit must be 1 to 50")
	}
	p := a.principal
	list, err := a.pagesStore().RecentPages(ctx, p.WorkspaceID, p.ActorID, int(n))
	return list, hiddenPage(err)
}

func (a *Authorized) FavoriteDocs(ctx context.Context) (pages.FavoriteList, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return pages.FavoriteList{}, err
	}
	p := a.principal
	list, err := a.pagesStore().Favorites(ctx, p.WorkspaceID, p.ActorID)
	return list, hiddenPage(err)
}

func (a *Authorized) AddFavoriteDoc(ctx context.Context, pageID id.ID) (pages.Favorite, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return pages.Favorite{}, err
	}
	p := a.principal
	favorite, err := a.pagesStore().AddFavorite(ctx, p.WorkspaceID, pageID, p.ActorID, timestamp.Now())
	return favorite, hiddenPage(err)
}

func (a *Authorized) RemoveFavoriteDoc(ctx context.Context, pageID id.ID) error {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return err
	}
	p := a.principal
	return hiddenPage(a.pagesStore().RemoveFavorite(ctx, p.WorkspaceID, pageID, p.ActorID))
}

func (a *Authorized) MoveFavoriteDoc(ctx context.Context, pageID id.ID, position int64) (pages.FavoriteList, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return pages.FavoriteList{}, err
	}
	if position < 0 {
		return pages.FavoriteList{}, invalid("position must be 0 or more")
	}
	p := a.principal
	list, err := a.pagesStore().MoveFavorite(ctx, p.WorkspaceID, pageID, p.ActorID, position)
	return list, hiddenPage(err)
}

// DocDescendants is every live sub-doc of a doc; each version is a revision.
func (a *Authorized) DocDescendants(ctx context.Context, pageID id.ID) (pages.List, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return pages.List{}, err
	}
	p := a.principal
	list, err := a.pagesStore().Descendants(ctx, p.WorkspaceID, pageID, p.ActorID)
	if err != nil {
		return pages.List{}, hiddenPage(err)
	}
	for i := range list.Items {
		list.Items[i].Version = pages.Revision(list.Items[i].Version, list.Items[i].UpdatedAt)
	}
	return list, nil
}

func (a *Authorized) DuplicateDoc(ctx context.Context, pageID id.ID, includeChildren bool) (DocView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return DocView{}, err
	}
	p := a.principal
	copied, err := a.pagesStore().Duplicate(ctx, p.WorkspaceID, pageID, p.ActorID, includeChildren, a.requestID,
		timestamp.Now())
	if err != nil {
		return DocView{}, pageErr(err)
	}
	return a.docView(ctx, copied)
}

func (a *Authorized) SetDocLock(ctx context.Context, pageID id.ID, locked bool) (DocView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return DocView{}, err
	}
	p := a.principal
	page, err := a.pagesStore().SetLock(ctx, p.WorkspaceID, pageID, p.ActorID, locked, a.requestID, timestamp.Now())
	if err != nil {
		return DocView{}, pageErr(err)
	}
	return a.docView(ctx, page)
}

// RestoreDocVersion checks the revision, then restores at the stored version.
func (a *Authorized) RestoreDocVersion(ctx context.Context, pageID, versionID id.ID, expectedVersion uint64) (DocView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return DocView{}, err
	}
	p := a.principal
	store := a.pagesStore()
	current, err := store.Get(ctx, p.WorkspaceID, pageID, p.ActorID)
	if err != nil {
		return DocView{}, hiddenPage(err)
	}
	if revision := pages.Revision(current.Version, current.UpdatedAt); revision != expectedVersion {
		current.Version = revision
		return DocView{}, &PageError{Err: &pages.VersionConflictError{Current: current}}
	}
	page, err := store.RestoreVersion(ctx, p.WorkspaceID, pageID, versionID, p.ActorID, current.Version, a.requestID,
		timestamp.Now())
	if errors.Is(err, pages.ErrVersionNotFound) {
		return DocView{}, ErrNotAvailable
	}
	if err != nil {
		return DocView{}, pageErr(err)
	}
	return a.docView(ctx, page)
}

// PurgeDoc deletes a trashed doc forever. A doc that is not in the trash reaches the store with version 0, which
// answers that it is not trashed (or not found).
func (a *Authorized) PurgeDoc(ctx context.Context, pageID id.ID, expectedVersion uint64) error {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return err
	}
	p := a.principal
	now := timestamp.Now()
	store := a.pagesStore()
	var stored uint64
	trashed, err := store.TrashedPage(ctx, p.WorkspaceID, pageID, p.ActorID, now)
	switch {
	case err == nil:
		current := trashed.Page
		if revision := pages.Revision(current.Version, current.UpdatedAt); revision != expectedVersion {
			current.Version = revision
			return &PageError{Err: &pages.VersionConflictError{Current: current}}
		}
		stored = current.Version
	case errors.Is(err, pages.ErrNotFound):
	default:
		return hiddenPage(err)
	}
	return purgeError(store.Purge(ctx, p.WorkspaceID, pageID, p.ActorID, stored, a.requestID, now))
}

func (a *Authorized) EmptyDocTrash(ctx context.Context) (pages.TrashEmptied, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return pages.TrashEmptied{}, err
	}
	p := a.principal
	emptied, err := a.pagesStore().EmptyTrash(ctx, p.WorkspaceID, p.ActorID, a.requestID, timestamp.Now())
	return emptied, purgeError(err)
}

func (a *Authorized) CreateTeamspace(ctx context.Context, name string, icon *string) (TeamspaceView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return TeamspaceView{}, err
	}
	name, err := teamspaceName(name)
	if err != nil {
		return TeamspaceView{}, err
	}
	if icon != nil {
		if err := teamspaceIcon(*icon); err != nil {
			return TeamspaceView{}, err
		}
	}
	p := a.principal
	record, err := teamspaces.NewStore(a.api.db).Create(ctx, p.WorkspaceID, p.ActorID, name, icon, a.requestID,
		timestamp.Now())
	if err != nil {
		return TeamspaceView{}, teamspaceError(err)
	}
	return a.teamspaceView(record), nil
}

func (a *Authorized) UpdateTeamspace(ctx context.Context, teamspaceID id.ID, expectedVersion uint64,
	patch TeamspacePatch) (TeamspaceView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return TeamspaceView{}, err
	}
	if patch.ProjectID.Set && patch.ProjectID.Value != nil && !a.approved(*patch.ProjectID.Value) {
		return TeamspaceView{}, invalid(teamspaceProject)
	}
	changes := teamspaces.Changes{Icon: patch.Icon, ProjectID: patch.ProjectID}
	if patch.Name != nil {
		name, err := teamspaceName(*patch.Name)
		if err != nil {
			return TeamspaceView{}, err
		}
		changes.Name = &name
	}
	if patch.Icon.Set && patch.Icon.Value != nil {
		if err := teamspaceIcon(*patch.Icon.Value); err != nil {
			return TeamspaceView{}, err
		}
	}
	p := a.principal
	record, err := teamspaces.NewStore(a.api.db).Update(ctx, p.WorkspaceID, teamspaceID, p.ActorID, expectedVersion,
		changes, a.requestID, timestamp.Now())
	if err != nil {
		return TeamspaceView{}, teamspaceError(err)
	}
	return a.teamspaceView(record), nil
}

func (a *Authorized) MoveTeamspace(ctx context.Context, teamspaceID id.ID, expectedVersion uint64,
	position int64) ([]TeamspaceView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return nil, err
	}
	if position < 0 {
		return nil, invalid("position must be 0 or more")
	}
	p := a.principal
	list, err := teamspaces.NewStore(a.api.db).Move(ctx, p.WorkspaceID, teamspaceID, p.ActorID, expectedVersion,
		position, a.requestID, timestamp.Now())
	if err != nil {
		return nil, teamspaceError(err)
	}
	out := make([]TeamspaceView, 0, len(list.Items))
	for _, record := range list.Items {
		out = append(out, a.teamspaceView(record))
	}
	return out, nil
}

func (a *Authorized) DeleteTeamspace(ctx context.Context, teamspaceID id.ID, expectedVersion uint64) error {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return err
	}
	p := a.principal
	return teamspaceError(teamspaces.NewStore(a.api.db).Delete(ctx, p.WorkspaceID, teamspaceID, p.ActorID,
		expectedVersion, a.requestID, timestamp.Now()))
}

func (a *Authorized) UpdateDocComment(ctx context.Context, pageID, threadID, commentID id.ID,
	markdown string) (DocComment, error) {
	if strings.TrimSpace(markdown) == "" || len(markdown) > 100_000 {
		return DocComment{}, invalid("Invalid comment body")
	}
	if err := a.docCommentAccess(ctx, pageID, apitokens.DocsWrite); err != nil {
		return DocComment{}, err
	}
	blocks, err := a.blocks(ctx, markdown)
	if err != nil {
		return DocComment{}, err
	}
	body, err := pagecomments.ParseBody(paragraphs(blocks))
	if err != nil {
		return DocComment{}, commentError(err)
	}
	p := a.principal
	comment, err := pagecomments.NewStore(a.api.db).UpdateComment(ctx, p.WorkspaceID, pageID, threadID, commentID,
		p.ActorID, body, a.requestID, timestamp.Now())
	if err != nil {
		return DocComment{}, threadError(err)
	}
	names, err := a.memberNames(ctx)
	if err != nil {
		return DocComment{}, err
	}
	return docComment(names, comment), nil
}

func (a *Authorized) DeleteDocComment(ctx context.Context, pageID, threadID, commentID id.ID) error {
	if err := a.docCommentAccess(ctx, pageID, apitokens.DocsWrite); err != nil {
		return err
	}
	p := a.principal
	return threadError(pagecomments.NewStore(a.api.db).DeleteComment(ctx, p.WorkspaceID, pageID, threadID, commentID,
		p.ActorID, a.requestID, timestamp.Now()))
}

func (a *Authorized) SetDocThreadResolved(ctx context.Context, pageID, threadID id.ID, resolved bool) (DocThread, error) {
	if err := a.docCommentAccess(ctx, pageID, apitokens.DocsWrite); err != nil {
		return DocThread{}, err
	}
	p := a.principal
	thread, err := pagecomments.NewStore(a.api.db).SetResolved(ctx, p.WorkspaceID, pageID, threadID, p.ActorID,
		resolved, a.requestID, timestamp.Now())
	if err != nil {
		return DocThread{}, threadError(err)
	}
	names, err := a.memberNames(ctx)
	if err != nil {
		return DocThread{}, err
	}
	return docThread(names, thread), nil
}

func (a *Authorized) DeleteDocThread(ctx context.Context, pageID, threadID id.ID) error {
	if err := a.docCommentAccess(ctx, pageID, apitokens.DocsWrite); err != nil {
		return err
	}
	p := a.principal
	return threadError(pagecomments.NewStore(a.api.db).DeleteThread(ctx, p.WorkspaceID, pageID, threadID, p.ActorID,
		a.requestID, timestamp.Now()))
}

func (a *Authorized) teamspaceView(record teamspaces.Teamspace) TeamspaceView {
	view := TeamspaceView{ID: record.ID, Name: record.Name, Icon: record.Icon, IsDefault: record.IsDefault,
		Global: record.ProjectID == nil, Version: record.Version}
	if record.ProjectID != nil && a.approved(*record.ProjectID) {
		view.ProjectID = record.ProjectID
	}
	return view
}

func teamspaceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || len(name) > 400 {
		return "", invalid("A teamspace name has 1 to 100 characters")
	}
	return name, nil
}

func teamspaceIcon(icon string) error {
	if strings.TrimSpace(icon) == "" || utf8.RuneCountInString(icon) > 64 || len(icon) > 256 {
		return invalid("A teamspace icon is an emoji: 1 to 64 characters, or null to clear it")
	}
	return nil
}

func purgeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pages.ErrNotTrashed):
		return &ConflictError{Message: docNotTrashed}
	case errors.Is(err, pages.ErrForbidden):
		return &ForbiddenError{Message: docPurgeForbidden}
	}
	return pageErr(err)
}

func teamspaceError(err error) error {
	var conflict *teamspaces.VersionConflictError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, teamspaces.ErrNotFound):
		return ErrNotAvailable
	case errors.Is(err, teamspaces.ErrForbidden):
		return &ForbiddenError{Message: "Only workspace owners and admins may delete teamspaces"}
	case errors.Is(err, teamspaces.ErrNotEmpty):
		return &ConflictError{Message: "The teamspace still has docs: move or delete them first (see list_docs)"}
	case errors.Is(err, teamspaces.ErrLastTeamspace):
		return &ConflictError{Message: "A workspace keeps at least one teamspace"}
	case errors.Is(err, teamspaces.ErrProjectTaken):
		return &ConflictError{Message: "Another teamspace already holds this project's docs"}
	case errors.Is(err, teamspaces.ErrProjectNotFound):
		return invalid(teamspaceProject)
	case errors.As(err, &conflict):
		return &TaskError{Err: &tasks.VersionConflictError{Current: conflict.Current}}
	}
	return err
}

func threadError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pagecomments.ErrForbidden):
		return &ForbiddenError{Message: "Only the comment's author may edit or delete it; a thread is deleted by its creator or a member who may moderate comments"}
	case errors.Is(err, pagecomments.ErrThreadHasReplies):
		return &ConflictError{Message: "Others commented in this thread: only a member who may moderate comments can delete it"}
	}
	return commentError(err)
}
