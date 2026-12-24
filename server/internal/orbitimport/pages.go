package orbitimport

// The docs side of an import: pages in two passes (create parents first, then fill each
// with its BlockNote content, files and cover), then their comment threads. Teamspace pages go to the matching
// teamspace (full import only); private pages of the exporter land in the importer's private space.

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/pagecomments"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

const (
	maxTitleChars = 500
	maxTitleBytes = 2_000
)

// planPages lists the selected pages, parents before children. A page whose parent is not selected becomes a root.
func planPages(r *run) ([]item, error) {
	type listedPage struct {
		id       string
		parent   *string
		position int64
		path     string
		title    string
	}
	var listed []listedPage
	for _, path := range r.archive.Paths("pages/", ".blocknote.json") {
		var page Page
		if err := r.archive.ReadJSON(path, &page); err != nil {
			return nil, err
		}
		if page.ID == "" {
			continue
		}
		keep := r.selection.IncludePrivatePages
		if page.TeamspaceID != nil {
			keep = r.full() && slices.Contains(r.selection.TeamspaceIDs, *page.TeamspaceID)
		}
		if keep {
			listed = append(listed, listedPage{page.ID, page.ParentID, page.Position, path, page.Title})
		}
	}
	index := make(map[string]int, len(listed))
	for position, page := range listed {
		index[page.id] = position
	}
	parents := make([]*string, len(listed))
	for position, page := range listed {
		parents[position] = page.parent
	}
	depth := treeDepths(parents, index)
	order := make([]int, len(listed))
	for position := range order {
		order[position] = position
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(depth[a], depth[b]), cmp.Compare(listed[a].position, listed[b].position),
			strings.Compare(listed[a].path, listed[b].path))
	})
	items := make([]item, 0, len(order))
	for _, position := range order {
		page := listed[position]
		var parent *string
		if depth[position] > 0 && page.parent != nil {
			if parentPosition, ok := index[*page.parent]; ok {
				parent = ptr(listed[parentPosition].id)
			}
		}
		items = append(items, item{kind: "page", sourceID: page.id, parentID: parent, path: page.path,
			title: notion.Clamp(page.title, 500, 2_000), state: "pending"})
	}
	return items, nil
}

// treeDepths is each record's level below its root, from its parent's source id (index: source id → position).
// A record whose parent is not listed, that sits in a parent cycle or below maxDepth levels starts a new tree.
func treeDepths(parents []*string, index map[string]int) []int {
	parentOf := func(position int) (int, bool) {
		if parents[position] == nil {
			return 0, false
		}
		parent, ok := index[*parents[position]]
		return parent, ok
	}
	const unset = -1
	depth := make([]int, len(parents))
	for position := range depth {
		depth[position] = unset
	}
	for start := range parents {
		var chain []int
		current, valid := start, true
		for valid {
			if depth[current] != unset || slices.Contains(chain, current) {
				break
			}
			chain = append(chain, current)
			current, valid = parentOf(current)
		}
		base := unset
		if valid {
			base = depth[current]
		}
		for i := len(chain) - 1; i >= 0; i-- {
			position := chain[i]
			level := 0
			if _, hasParent := parentOf(position); base != unset && hasParent && base < maxDepth {
				level = base + 1
			}
			depth[position] = level
			base = level
		}
	}
	return depth
}

func (s *Service) importPages(ctx context.Context, r *run) error {
	teamspaceIDs := map[string]id.ID{}
	for _, source := range r.selection.TeamspaceIDs {
		linked, err := s.linked(ctx, r, "teamspace", source)
		if err != nil {
			return err
		}
		if linked != nil {
			teamspaceIDs[source] = *linked
		}
	}
	comments, err := readComments(r)
	if err != nil {
		return err
	}
	items, err := s.loadItems(ctx, r.importID, "page")
	if err != nil {
		return err
	}

	// Pass 1: create parents first. Keep existing pages pending until all link targets are known.
	pageIDs := make(map[string]id.ID, len(items))
	for index := range items {
		it := &items[index]
		if it.state != "pending" {
			if (it.state == "created" || it.state == "filled") && it.orbitID != nil {
				pageIDs[it.sourceID] = *it.orbitID
			}
			continue
		}
		skipped, err := s.skipIfTakenByFullImport(ctx, r, it)
		if err != nil {
			return err
		}
		if skipped {
			continue
		}
		var parent *id.ID
		if it.parentID != nil {
			if target, ok := pageIDs[*it.parentID]; ok {
				parent = &target
			}
		}
		if _, err := s.step(ctx, r, it, func() error {
			return s.createPage(ctx, r, it, parent, teamspaceIDs)
		}); err != nil {
			return err
		}
		if it.state != "failed" && it.orbitID != nil {
			pageIDs[it.sourceID] = *it.orbitID
		}
	}
	if err := s.saveReport(ctx, r); err != nil {
		return err
	}

	// Pass 2: content, files, cover and comments.
	for index := range items {
		it := &items[index]
		if it.state != "created" && it.state != "pending" {
			continue
		}
		filled, err := s.step(ctx, r, it, func() error {
			if err := s.fillPage(ctx, r, it, pageIDs, comments, it.state == "pending"); err != nil {
				return err
			}
			return s.setItemState(ctx, r, it, "filled")
		})
		if err != nil {
			return err
		}
		if filled {
			if err := s.saveReport(ctx, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// readComments is source page id → its comment threads, from pages/comments.json (absent in old archives).
func readComments(r *run) (map[string][]Thread, error) {
	threads := map[string][]Thread{}
	if _, ok := r.archive.Size("pages/comments.json"); !ok {
		return threads, nil
	}
	var list []PageComments
	if err := r.archive.ReadJSON("pages/comments.json", &list); err != nil {
		return nil, err
	}
	for _, page := range list {
		threads[page.PageID] = page.Threads
	}
	return threads, nil
}

func readPage(r *run, path string) (Page, error) {
	var page Page
	if err := r.archive.ReadJSON(path, &page); err != nil {
		return Page{}, taskimport.ItemFailure(err.Error())
	}
	return page, nil
}

func (s *Service) createPage(ctx context.Context, r *run, it *item, parent *id.ID, teamspaceIDs map[string]id.ID) error {
	pageID, existing, err := s.itemID(ctx, r, it)
	if err != nil {
		return err
	}
	page, err := readPage(r, it.path)
	if err != nil {
		return err
	}
	if existing {
		// Check the parent before attaching any children to a previously imported page.
		current, err := s.pages.Get(ctx, r.workspaceID, pageID, r.userID)
		if err != nil {
			return pageFailure(err)
		}
		if current.Private != (page.TeamspaceID == nil) {
			return taskimport.ItemFailure("Page privacy changed since the previous import.")
		}
		return nil
	}
	input := pages.CreatePage{Kind: pages.KindPage, ParentID: parent}
	switch {
	case parent != nil:
	case page.TeamspaceID != nil && r.full():
		teamspaceID, ok := teamspaceIDs[*page.TeamspaceID]
		if !ok {
			return taskimport.ItemFailure("Its teamspace could not be imported.")
		}
		input.Space = pages.SpaceRequest{TeamspaceID: &teamspaceID, Private: ptr(false)}
	default:
		input.Space = pages.SpaceRequest{Private: ptr(true)}
	}
	input.Title = notion.Clamp(taskimport.TrimSpace(page.Title), maxTitleChars, maxTitleBytes)
	if input.Title == "" {
		input.Title = "Untitled"
	}
	if page.Icon != nil && utf8.RuneCountInString(*page.Icon) <= 64 {
		input.Icon = page.Icon
	}
	if page.DatabaseCells != nil || page.DatabaseColumns != nil {
		err = s.createDatabasePage(ctx, r, pageID, input, page)
	} else {
		_, err = s.pages.CreateWithID(ctx, pageID, r.workspaceID, r.userID, input, r.requestID, sourceTime(page.CreatedAt))
	}
	if err != nil {
		var failure *taskimport.Failure
		if errors.As(err, &failure) {
			return failure
		}
		var trial *hooks.TrialLimitReached
		switch {
		case errors.As(err, &trial):
			return trialFailure(trial)
		case pages.IsUnavailable(err):
			return taskimport.FailureOf(err)
		case parent != nil:
			return taskimport.ItemFailure("The parent page was deleted during the import.")
		}
		return taskimport.ItemFailure("Orbit refused the page: " + pages.ErrorText(err) + ".")
	}
	r.report.Created.Pages++
	return s.setItemState(ctx, r, it, "created")
}

func trialFailure(reached *hooks.TrialLimitReached) error {
	return taskimport.FatalFailure("The import stopped at the trial's limit. " + reached.Detail())
}

// fillPage attaches the page's files (once, by source file id), then writes its content with every link to a file
// or an imported page rewritten, then its comments.
func (s *Service) fillPage(ctx context.Context, r *run, it *item, pageIDs map[string]id.ID,
	comments map[string][]Thread, existing bool) error {
	if it.orbitID == nil {
		return taskimport.ItemFailure("The page was not created.")
	}
	pageID := *it.orbitID
	page, err := readPage(r, it.path)
	if err != nil {
		return err
	}
	current, err := s.pages.Get(ctx, r.workspaceID, pageID, r.userID)
	if err != nil {
		return pageFailure(err)
	}
	if existing && current.Private != (page.TeamspaceID == nil) {
		return taskimport.ItemFailure("Page privacy changed since the previous import.")
	}
	sourceWorkspace, err := id.Parse(r.sourceWorkspaceID)
	if err != nil {
		return taskimport.FatalFailure(invalidStoredText)
	}
	sourcePage, sourcePageErr := id.Parse(page.ID)

	urls := map[string]string{}
	for _, file := range page.Files {
		fileID, err := s.linked(ctx, r, "page_file", file.ID)
		if err != nil {
			return err
		}
		if fileID == nil {
			data, err := readFile(r, file, s.settings.MaxFileBytes)
			if err != nil {
				return err
			}
			if data == nil {
				continue
			}
			name := notion.SanitizeFileName(file.Name)
			if name == "" {
				name = "file"
			}
			stored, err := s.pageFiles.CreateFromBytes(ctx, r.workspaceID, pageID, r.userID, name, data, r.requestID)
			if err != nil {
				slog.Debug("imported page file could not be attached", "error", err)
				r.fileFailure(file, "The destination could not save this file.")
				continue
			}
			r.report.Created.Files++
			if err := s.recordLink(ctx, r, "page_file", file.ID, stored.ID); err != nil {
				return err
			}
			fileID = &stored.ID
		}
		if sourceFile, err := id.Parse(file.ID); sourcePageErr == nil && err == nil {
			urls[pagefiles.URL(sourceWorkspace, sourcePage, sourceFile)] = pagefiles.URL(r.workspaceID, pageID, *fileID)
		}
	}

	content := page.Content
	if content == nil {
		content = []any{}
	}
	if err := s.remapContent(ctx, r, content, urls, pageIDs); err != nil {
		return err
	}
	var cover pages.Optional[string]
	if page.CoverURL != nil {
		url := *page.CoverURL
		if _, _, _, isFile := pagefiles.ParseURL(url); isFile {
			if mapped, ok := urls[url]; ok {
				cover = pages.Optional[string]{Set: true, Value: &mapped}
			}
		} else if strings.HasPrefix(url, "https://") {
			cover = pages.Optional[string]{Set: true, Value: &url}
		}
	}

	if err := s.importHistory(ctx, r, pageID, &page, urls, pageIDs); err != nil {
		return err
	}
	if existing {
		// Preserve the local page. A changed source version can be restored explicitly from history.
		if updated, ok := taskimport.ParseInstantMillis(page.UpdatedAt); ok && current.Kind != pages.KindDatabase {
			clean := pages.SanitizeBlocks(content, r.workspaceID, pageID)
			title := notion.Clamp(page.Title, maxTitleChars, maxTitleBytes)
			icon := page.Icon
			if icon != nil && utf8.RuneCountInString(*icon) > 64 {
				icon = nil
			}
			if title != current.Title || !doc.Equal(clean, current.Content) || !sameIcon(icon, current.Icon) {
				created := timestamp.FromMillis(updated)
				if err := s.insertSnapshot(ctx, r, pageID, "latest/"+created.String(), title, icon, string(doc.Marshal(clean)), created); err != nil {
					return err
				}
			}
		}
		return s.importThreads(ctx, r, pageID, current.Private, comments[it.sourceID])
	}
	if _, err := s.pages.Update(ctx, r.workspaceID, pageID, r.userID, current.Version, pages.Changes{
		Content:    content,
		HasContent: page.DatabaseColumns == nil,
		CoverURL:   cover,
		Origin:     pages.OriginImport,
	}, r.requestID, timestamp.Now()); err != nil {
		return pageFailure(err)
	}
	return s.importThreads(ctx, r, pageID, page.TeamspaceID == nil, comments[it.sourceID])
}

func sameIcon(a, b *string) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func pageFailure(err error) error {
	var trial *hooks.TrialLimitReached
	switch {
	case errors.As(err, &trial):
		return trialFailure(trial)
	case pages.IsUnavailable(err):
		return taskimport.FailureOf(err)
	}
	return taskimport.ItemFailure("Orbit refused the page: " + pages.ErrorText(err) + ".")
}

// Remap structured links in both live blocks and history. Literal text and block IDs stay unchanged.
func (s *Service) remapContent(ctx context.Context, r *run, value any, urls map[string]string, pageIDs map[string]id.ID) error {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			if err := s.remapContent(ctx, r, child, urls, pageIDs); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, child := range v {
			text, isString := child.(string)
			if !isString {
				if err := s.remapContent(ctx, r, child, urls, pageIDs); err != nil {
					return err
				}
				continue
			}
			if key == "text" || key == "id" {
				continue
			}
			if mapped, ok := urls[text]; ok {
				v[key] = mapped
				continue
			}
			source, href := strings.CutPrefix(text, "/docs/")
			if !href && key != "pageId" && key != "databaseId" {
				continue
			}
			if _, err := id.Parse(source); err != nil {
				continue
			}
			target, ok := pageIDs[source]
			if !ok {
				linked, err := s.linked(ctx, r, "page", source)
				if err != nil {
					return err
				}
				if linked == nil {
					continue
				}
				target = *linked
			}
			if href {
				v[key] = "/docs/" + target.String()
			} else {
				v[key] = target.String()
			}
		}
	}
	return nil
}

// rewriteStrings applies f to every string value of a block (pageId props, url and href props, text).
func rewriteStrings(value any, f func(string) (string, bool)) any {
	switch value := value.(type) {
	case string:
		if replaced, ok := f(value); ok {
			return replaced
		}
	case []any:
		for index := range value {
			value[index] = rewriteStrings(value[index], f)
		}
	case map[string]any:
		for key := range value {
			value[key] = rewriteStrings(value[key], f)
		}
	}
	return value
}

// importThreads imports the page's comment threads, each once. A matched author writes their own comment on a
// teamspace page of a full import; everyone else's comment, every comment of a private page (only the importer
// can see it) and every comment of a personal import (the archive is the importer's own upload) is written by the
// importer with a name and time header.
func (s *Service) importThreads(ctx context.Context, r *run, pageID id.ID, private bool, threads []Thread) error {
	private = private || !r.full()
	for _, thread := range threads {
		var pending []PageComment
		for _, comment := range thread.Comments {
			if !comment.Deleted {
				pending = append(pending, comment)
			}
		}
		slices.SortStableFunc(pending, func(a, b PageComment) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })
		threadID, err := s.linked(ctx, r, "page_thread", thread.ID)
		if err != nil {
			return err
		}
		if threadID == nil {
			if len(pending) == 0 {
				continue
			}
			first := pending[0]
			pending = pending[1:]
			actorID, body, ok := commentBody(r, &first, private)
			if !ok {
				continue
			}
			quote := ""
			if thread.Quote != nil {
				quote = *thread.Quote
			}
			created, err := s.pageComments.CreateThread(ctx, r.workspaceID, pageID, actorID, body, quote,
				r.requestID, sourceTime(thread.CreatedAt))
			if err != nil {
				if pageCommentUnavailable(err) {
					return taskimport.FailureOf(err)
				}
				slog.Debug("imported page thread refused", "error", err)
				continue
			}
			if err := s.recordLink(ctx, r, "page_thread", thread.ID, created.ID); err != nil {
				return err
			}
			if len(created.Comments) > 0 {
				if err := s.recordLink(ctx, r, "page_comment", first.ID, created.Comments[0].ID); err != nil {
					return err
				}
			}
			if thread.ResolvedAt != nil {
				_, _ = s.pageComments.SetResolved(ctx, r.workspaceID, pageID, created.ID, r.userID, true, r.requestID,
					timestamp.Now())
			}
			threadID = &created.ID
		}
		for _, comment := range pending {
			linked, err := s.linked(ctx, r, "page_comment", comment.ID)
			if err != nil {
				return err
			}
			if linked != nil {
				continue
			}
			actorID, body, ok := commentBody(r, &comment, private)
			if !ok {
				continue
			}
			created, err := s.pageComments.AddComment(ctx, r.workspaceID, pageID, *threadID, actorID, body,
				r.requestID, sourceTime(comment.CreatedAt))
			if err != nil {
				if pageCommentUnavailable(err) {
					return taskimport.FailureOf(err)
				}
				slog.Debug("imported page comment refused", "error", err)
				continue
			}
			if err := s.recordLink(ctx, r, "page_comment", comment.ID, created.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// pageCommentUnavailable is PageCommentError::Unavailable: a database error, none of the store's own errors.
func pageCommentUnavailable(err error) bool {
	var invalid *pagecomments.InvalidError
	return !errors.As(err, &invalid) && !slices.ContainsFunc([]error{pagecomments.ErrPageNotFound,
		pagecomments.ErrNotFound, pagecomments.ErrForbidden, pagecomments.ErrThreadHasReplies,
		pagecomments.ErrCorrupt}, func(known error) bool { return errors.Is(err, known) })
}

// commentBody is who writes the comment here and its body: the matched author, or the importer with a header.
// ok is false when there is nothing to write.
func commentBody(r *run, comment *PageComment, private bool) (id.ID, pagecomments.Body, bool) {
	var author *id.ID
	name := "Unknown member"
	if comment.Author != nil {
		author = r.member(comment.Author.ID, comment.Author.Name)
		name = r.nameOf(comment.Author.ID, comment.Author.Name)
	}
	text := taskimport.TrimSpace(comment.Body)
	paragraph := func(content map[string]any) map[string]any {
		return map[string]any{"type": "paragraph", "props": map[string]any{}, "content": []any{content},
			"children": []any{}}
	}
	var blocks []any
	actor := r.userID
	if author != nil && !private {
		actor = *author
	} else {
		header := strings.ReplaceAll(authorHeader(name, comment.CreatedAt), "**", "")
		blocks = append(blocks, paragraph(map[string]any{"type": "text", "text": header,
			"styles": map[string]any{"bold": true}}))
	}
	if text != "" {
		blocks = append(blocks, paragraph(map[string]any{"type": "text", "text": notion.Clamp(text, 10_000, 40_000),
			"styles": map[string]any{}}))
	}
	if len(blocks) == 0 {
		return actor, pagecomments.Body{}, false
	}
	body, err := pagecomments.ParseBody(blocks)
	if err != nil {
		return actor, pagecomments.Body{}, false
	}
	return actor, body, true
}
