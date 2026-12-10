package notion

// The notion.import job's two passes over the import items.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// item is a notion_import_items row.
type item struct {
	notionID       string
	kind           string
	parentNotionID *string
	title          string
	icon           *string
	pageID         *id.ID
	status         string
}

func (it *item) createdOrDone() bool { return it.status == "created" || it.status == "done" }

// parentItem is the parent item of pass 1: its page, kind and Notion id.
type parentItem struct {
	pageID   id.ID
	kind     string
	notionID string
}

// itemContext is what every page of pass 1 needs.
type itemContext struct {
	// ctx is the job's context without its cancellation; the requests do not see the cancel token: a
	// shutdown lets the page in flight finish and stops before the next one (shouldStop).
	ctx               context.Context
	db                context.Context // without cancellation: database writes
	importID          id.ID
	workspaceID       id.ID
	userID            id.ID
	client            *NotionClient
	destinationParent *id.ID
	destinationSpace  pages.SpaceRequest
	members           Members
	titles            map[string]string
}

// databaseCache is pass 1's knowledge of the imported databases.
type databaseCache struct {
	// loaded is the database items whose data source was fetched in this run.
	loaded map[string]bool
	// rows are the rows of the fetched data sources by Notion id, until their row is created.
	rows map[string]NotionPage
	// properties are the properties of the Orbit databases, as stored.
	properties map[id.ID][]databases.Property
	// aliases maps a Notion database id to the item id, for databases whose item is one of their data sources.
	aliases map[string]string
	// inline is Notion's is_inline by Notion database id.
	inline map[string]bool
	// relations are the relations and rollups to make live after pass 1.
	relations RelationPlan
}

func newDatabaseCache() *databaseCache {
	return &databaseCache{loaded: map[string]bool{}, rows: map[string]NotionPage{},
		properties: map[id.ID][]databases.Property{}, aliases: map[string]string{}, inline: map[string]bool{}}
}

func (c *databaseCache) add(itemID string, fetched *fetchedSource) {
	c.loaded[itemID] = true
	// Relations name their target by data source id, also when the item is the database.
	if sourceID, ok := NormalizeID(fetched.source.DataSource.ID); ok && sourceID != itemID {
		if _, ok := c.aliases[sourceID]; !ok {
			c.aliases[sourceID] = itemID
		}
	}
	if fetched.databaseID != nil {
		if databaseID, ok := NormalizeID(*fetched.databaseID); ok {
			if fetched.isInline != nil {
				c.inline[databaseID] = *fetched.isInline
			}
			if _, ok := c.aliases[databaseID]; !ok && databaseID != itemID {
				c.aliases[databaseID] = itemID
			}
		}
	}
	for _, row := range fetched.source.Rows {
		if rowID, ok := NormalizeID(row.ID); ok {
			c.rows[rowID] = row
		}
	}
}

// fetchedSource is a data source with its title and the id of its database.
type fetchedSource struct {
	title      string
	databaseID *string
	// isInline is the database's is_inline, nil when the database could not be read.
	isInline *bool
	source   Source
}

func (s *NotionImportService) importRun(ctx context.Context, importID id.ID, run JobRun) error {
	dbctx := context.WithoutCancel(ctx)
	var (
		workspaceRaw, userRaw, status                   string
		ciphertext                                      []byte
		selectionJSON, teamspaceRaw, reportJSON, treeJS *string
		private                                         int64
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT workspace_id, user_id, status, token_ciphertext, "+
		"selection_json, target_teamspace_id, target_private, report_json, tree_json FROM notion_imports "+
		"WHERE id = $1", importID).Scan(&workspaceRaw, &userRaw, &status, &ciphertext, &selectionJSON,
		&teamspaceRaw, &private, &reportJSON, &treeJS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != string(StatusQueued) && status != string(StatusImporting) {
		return nil
	}
	workspaceID, err := id.Parse(workspaceRaw)
	if err != nil {
		return fatalFailure("Stored import data is invalid.")
	}
	userID, err := id.Parse(userRaw)
	if err != nil {
		return fatalFailure("Stored import data is invalid.")
	}
	if err := s.ensureWritable(dbctx, workspaceID); err != nil {
		return err
	}
	var parentPageID, teamspaceID *id.ID
	var selection storedSelection
	if selectionJSON != nil && decodeInto(*selectionJSON, &selection) && selection.ParentPageID != nil {
		parsed, err := id.Parse(*selection.ParentPageID)
		if err != nil {
			return fatalFailure("The import destination is invalid.")
		}
		parentPageID = &parsed
	}
	if teamspaceRaw != nil {
		parsed, err := id.Parse(*teamspaceRaw)
		if err != nil {
			return fatalFailure("The import destination is invalid.")
		}
		teamspaceID = &parsed
	}
	report := decodeReport(reportJSON)
	client, message := s.clientFor(ciphertext)
	if client == nil {
		return fatalFailure(message)
	}
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE notion_imports SET status = 'importing', updated_at = $1 "+
		"WHERE id = $2 AND status = 'queued'", timestamp.Now(), importID); err != nil {
		return err
	}

	// The destination must still exist (a deleted teamspace clears target_teamspace_id).
	if private == 0 && teamspaceID == nil && parentPageID == nil {
		return fatalFailure("The destination teamspace was deleted.")
	}
	var destinationSpace pages.SpaceRequest
	if parentPageID == nil {
		destinationSpace = pages.SpaceRequest{TeamspaceID: teamspaceID, Private: ptr(private != 0)}
	}
	if _, err := s.pages.ResolveDestination(dbctx, workspaceID, userID, parentPageID, destinationSpace); err != nil {
		if pages.IsUnavailable(err) {
			return err
		}
		return fatalFailure("The import destination is no longer available.")
	}

	items, err := s.loadItems(dbctx, importID)
	if err != nil {
		return err
	}
	// User mentions, people and created-by values that carry the email of an active member become that member.
	members, err := s.members(dbctx, workspaceID)
	if err != nil {
		return err
	}
	// Titles of every scanned page, for relations and links without a title.
	titles := map[string]string{}
	var tree NotionImportTree
	if treeJS != nil && decodeInto(*treeJS, &tree) {
		for _, node := range tree.Nodes {
			titles[node.NotionID] = node.Title
		}
	}
	ic := &itemContext{ctx: dbctx, db: dbctx, importID: importID, workspaceID: workspaceID, userID: userID,
		client: client, destinationParent: parentPageID, destinationSpace: destinationSpace, members: members,
		titles: titles}
	cache := newDatabaseCache()

	// Pass 1: create every page, parents first: databases with their schema and views, rows with their values.
	for index := range items {
		if items[index].status != "pending" {
			continue
		}
		if stop, err := s.shouldStop(ctx, importID, workspaceID); err != nil || stop {
			if err != nil {
				return err
			}
			return stopped(ctx)
		}
		var parent *parentItem
		if items[index].parentNotionID != nil {
			for _, other := range items {
				if other.notionID == *items[index].parentNotionID && other.createdOrDone() {
					if other.pageID != nil {
						parent = &parentItem{pageID: *other.pageID, kind: other.kind, notionID: other.notionID}
					}
					break
				}
			}
		}
		err := s.createItem(ic, &items[index], parent, cache, &report)
		switch {
		case err == nil:
			items[index].status = "created"
		case failureOf(err).kind == pageFailed:
			if err := s.failItem(dbctx, importID, items[index].notionID, failureOf(err).message); err != nil {
				return err
			}
			items[index].status = "failed"
		default:
			return err
		}
	}

	// Relations whose target came with the import stay relations (spec P3 11.9).
	created := map[string]id.ID{}
	for _, it := range items {
		if !it.createdOrDone() || it.pageID == nil {
			continue
		}
		if notionID, ok := NormalizeID(it.notionID); ok {
			created[notionID] = *it.pageID
		}
	}
	for databaseID, itemID := range cache.aliases {
		if normalized, ok := NormalizeID(itemID); ok {
			if page, ok := created[normalized]; ok {
				if _, ok := created[databaseID]; !ok {
					created[databaseID] = page
				}
			}
		}
	}
	databaseItems := map[string]bool{}
	for _, it := range items {
		if it.kind == "database" {
			databaseItems[it.notionID] = true
		}
	}
	rows := map[string]id.ID{}
	for _, it := range items {
		if it.parentNotionID == nil || !databaseItems[*it.parentNotionID] || !it.createdOrDone() {
			continue
		}
		parent, ok := NormalizeID(*it.parentNotionID)
		if !ok {
			continue
		}
		database, ok := created[parent]
		if !ok {
			continue
		}
		if notionID, ok := NormalizeID(it.notionID); ok {
			rows[notionID] = database
		}
	}
	converted, err := cache.relations.Apply(dbctx, s.databases, workspaceID, userID, created, rows, titles,
		"notion-import-"+importID.String())
	if err != nil {
		if failure := rowFailure(err); failureOf(failure).kind != pageFailed {
			return failure
		}
	} else {
		for _, live := range []struct {
			kind  string
			count uint32
		}{{"relation_titles", converted.RelationTitles}, {"rollup_values", converted.RollupValues}} {
			if count, ok := report.Lossy[live.kind]; ok {
				if count > live.count {
					report.Lossy[live.kind] = count - live.count
				} else {
					delete(report.Lossy, live.kind)
				}
			}
		}
	}

	// Pass 2: fill each page.
	resolver := NewMapResolver()
	resolver.Members = members
	for _, it := range items {
		if _, ok := titles[it.notionID]; !ok {
			titles[it.notionID] = it.title
		}
		if it.createdOrDone() && it.pageID != nil {
			resolver.Pages[it.notionID] = it.pageID.String()
		}
	}
	// A database with several data sources became one Orbit database per data source; links to the Notion
	// database open the first one.
	for databaseID, itemID := range cache.aliases {
		if page, ok := resolver.Pages[itemID]; ok {
			if _, ok := resolver.Pages[databaseID]; !ok {
				resolver.Pages[databaseID] = page
			}
		}
	}
	resolver.Titles = titles
	resolver.InlineDatabases = cache.inline
	cache.inline = map[string]bool{}
	for index := range items {
		if items[index].status != "created" {
			continue
		}
		if stop, err := s.shouldStop(ctx, importID, workspaceID); err != nil || stop {
			if err != nil {
				return err
			}
			return stopped(ctx)
		}
		it := items[index]
		inDatabase := false
		for _, parent := range items {
			if parent.kind == "database" && it.parentNotionID != nil && parent.notionID == *it.parentNotionID &&
				parent.createdOrDone() {
				inDatabase = true
				break
			}
		}
		err := s.fillItemPage(dbctx, workspaceID, userID, &it, inDatabase, client, resolver, &report)
		switch {
		case err == nil:
			if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE notion_import_items SET status = 'done', "+
				"error = NULL WHERE import_id = $1 AND notion_id = $2", importID, it.notionID); err != nil {
				return err
			}
			if err := s.saveProgress(dbctx, importID, &report, 1, 0); err != nil {
				return err
			}
			items[index].status = "done"
		case failureOf(err).kind == pageFailed:
			if err := s.failItem(dbctx, importID, it.notionID, failureOf(err).message); err != nil {
				return err
			}
			if err := s.saveProgress(dbctx, importID, &report, 0, 0); err != nil {
				return err
			}
			items[index].status = "failed"
		default:
			if err := s.saveProgress(dbctx, importID, &report, 0, 0); err != nil {
				return err
			}
			return err
		}
	}

	_, err = s.db.Pool().ExecContext(dbctx, "UPDATE notion_imports SET status = 'completed', "+
		"token_ciphertext = NULL, updated_at = $1 WHERE id = $2 AND status = 'importing'", timestamp.Now(), importID)
	return err
}

// decodeInto reports whether text decoded into out.
func decodeInto(text string, out any) bool {
	return DecodeValue([]byte(text), out) == nil
}

// stopped: shutdown leaves the job to resume later; cancelled or failed elsewhere, the run is done.
func stopped(ctx context.Context) error {
	if ctx.Err() != nil {
		return &failure{kind: interrupted, message: "interrupted by shutdown"}
	}
	return nil
}

// members are the workspace's active non-guest members by lowercase email.
func (s *NotionImportService) members(ctx context.Context, workspaceID id.ID) (Members, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT users.id, users.display_name, users.normalized_email "+
		"FROM memberships JOIN users ON users.id = memberships.user_id "+
		"WHERE memberships.workspace_id = $1 AND memberships.role <> 'guest' AND users.suspended_at IS NULL",
		workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := Members{}
	for rows.Next() {
		var userID, name, email string
		if err := rows.Scan(&userID, &name, &email); err != nil {
			return nil, err
		}
		members[strings.ToLower(email)] = ResolvedMember{UserID: userID, Name: name}
	}
	return members, rows.Err()
}

// createItem creates the item's page (a database with its schema, a row with its values, or a page) under parent,
// or under the destination. The page id is recorded before the page exists, so a retry after a crash finds the
// page instead of creating it twice.
func (s *NotionImportService) createItem(ic *itemContext, it *item, parent *parentItem, cache *databaseCache,
	report *storedReport) error {
	if it.pageID == nil {
		pageID := id.New()
		if _, err := s.db.Pool().ExecContext(ic.db, "UPDATE notion_import_items SET page_id = $1 "+
			"WHERE import_id = $2 AND notion_id = $3", pageID, ic.importID, it.notionID); err != nil {
			return err
		}
		it.pageID = &pageID
	}
	pageID := *it.pageID
	var exists int64
	if err := s.db.Pool().QueryRowContext(ic.db, "SELECT COUNT(*) FROM pages WHERE id = $1", pageID).
		Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		var parentPage *id.ID
		if parent != nil {
			parentPage = &parent.pageID
		}
		switch {
		case parent != nil && parent.kind == "database":
			if err := s.createRow(ic, it, pageID, parent.pageID, parent.notionID, cache, report); err != nil {
				return err
			}
		case it.kind == "database":
			fetched, err := fetchSource(ic.ctx, ic.client, it.notionID)
			if err != nil {
				return err
			}
			plan := PlanDatabase(pageID, &fetched.source, ic.members)
			schema, dropped, err := databases.NewDatabaseSchema(plan.Properties, plan.Views)
			if err != nil {
				return pageFailure("The database could not be converted: " + err.Error() + ".")
			}
			cache.relations.AddSchema(pageID, &fetched.source)
			cache.add(it.notionID, fetched)
			if err := s.createPage(ic, it, pageID, parentPage, schema, fetched.title); err != nil {
				return err
			}
			report.Merge(&plan.Report)
			if dropped > 0 {
				report.Lossy["view_filter"] += uint32(min(dropped, 1<<32-1))
			}
			report.DatabasesImported++
			if err := s.saveProgress(ic.db, ic.importID, report, 0, 0); err != nil {
				return err
			}
		default:
			if err := s.createPage(ic, it, pageID, parentPage, nil, ""); err != nil {
				return err
			}
		}
	}
	if _, err := s.db.Pool().ExecContext(ic.db, "UPDATE notion_import_items SET status = 'created' "+
		"WHERE import_id = $1 AND notion_id = $2", ic.importID, it.notionID); err != nil {
		return err
	}
	_, err := s.db.Pool().ExecContext(ic.db, "UPDATE notion_imports SET updated_at = $1 WHERE id = $2",
		timestamp.Now(), ic.importID)
	return err
}

// createPage creates a page, or a database page with schema and databaseTitle, under parent or the destination.
func (s *NotionImportService) createPage(ic *itemContext, it *item, pageID id.ID, parent *id.ID,
	schema *databases.DatabaseSchema, databaseTitle string) error {
	isRoot := parent == nil
	parentID, space := parent, pages.SpaceRequest{}
	if isRoot {
		parentID, space = ic.destinationParent, ic.destinationSpace
	}
	title := it.title
	if schema != nil {
		title = databaseTitle
	}
	input := pages.CreatePage{Kind: pages.KindPage, ParentID: parentID, Space: space,
		Title: Clamp(title, maxTitleChars, maxTitleBytes), Icon: clampIcon(it.icon)}
	requestID := "notion-import-" + ic.importID.String()
	var err error
	if schema != nil {
		_, err = s.pages.CreateDatabaseWithID(ic.db, pageID, ic.workspaceID, ic.userID, input, schema, requestID,
			timestamp.Now())
	} else {
		_, err = s.pages.CreateWithID(ic.db, pageID, ic.workspaceID, ic.userID, input, requestID, timestamp.Now())
	}
	var trial *hooks.TrialLimitReached
	switch {
	case err == nil:
		return nil
	case errors.As(err, &trial):
		return trialFailure(trial)
	case pages.IsUnavailable(err):
		return err
	case isRoot:
		return fatalFailure("The import destination is no longer available.")
	}
	return pageFailure("The parent page was deleted during the import.")
}

func clampIcon(icon *string) *string {
	if icon == nil {
		return nil
	}
	return ptr(Clamp(*icon, maxIconChars, 256))
}

// createRow creates a row of the Orbit database `database` with the values of its Notion page, through the same
// rules as POST …/rows (row cap, trial limit, value checks).
func (s *NotionImportService) createRow(ic *itemContext, it *item, pageID, database id.ID, databaseItem string,
	cache *databaseCache, report *storedReport) error {
	if !cache.loaded[databaseItem] {
		fetched, err := fetchSource(ic.ctx, ic.client, databaseItem)
		if err != nil {
			return err
		}
		cache.add(databaseItem, fetched)
	}
	row, ok := cache.rows[it.notionID]
	if ok {
		delete(cache.rows, it.notionID)
	} else {
		retrieved, err := ic.client.RetrievePage(ic.ctx, it.notionID)
		if err != nil {
			return err
		}
		row = retrieved
	}
	for _, property := range PaginatedProperties(&row) {
		items, err := ic.client.PropertyItemsAll(ic.ctx, row.ID, property.ID)
		switch {
		case err == nil:
			SetPaginated(&row, property.Name, property.Kind, items)
		// Keep the first 25 when the full list cannot be read.
		case !isPageFailure(err):
			return err
		}
	}
	properties, ok := cache.properties[database]
	if !ok {
		loaded, err := s.databases.Properties(ic.db, ic.workspaceID, database, ic.userID)
		if err != nil {
			return rowFailure(err)
		}
		cache.properties[database] = loaded
		properties = loaded
	}
	plan := PlanRow(database, &row, properties, ic.members, ic.titles)
	cache.relations.AddRow(database, pageID, &row)
	input := databases.NewRow{Title: Clamp(plan.Title, maxTitleChars, maxTitleBytes), Icon: clampIcon(plan.Icon),
		Values: plan.Values}
	_, err := s.databases.CreateRowWithID(ic.db, pageID, ic.workspaceID, database, ic.userID, input,
		"notion-import-"+ic.importID.String(), timestamp.Now())
	switch {
	case err == nil:
		report.Merge(&plan.Report)
		return s.saveProgress(ic.db, ic.importID, report, 0, 0)
	case errors.Is(err, databases.ErrRowLimit):
		report.RowsTruncated++
		if err := s.saveProgress(ic.db, ic.importID, report, 0, 0); err != nil {
			return err
		}
		return pageFailure("The database already holds 50,000 rows, the most Orbit allows.")
	}
	return rowFailure(err)
}

// rowFileValue is a Notion property id with its value (row_file_values).
type rowFileValue struct {
	notionID string
	value    any
}

func (s *NotionImportService) fillItemPage(ctx context.Context, workspaceID, userID id.ID, it *item,
	inDatabase bool, client *NotionClient, resolver *MapResolver, report *storedReport) error {
	dbctx := context.WithoutCancel(ctx)
	if it.pageID == nil {
		return pageFailure("The page was not created.")
	}
	pageID := *it.pageID
	// A database got its schema, views and rows in pass 1; it has no body.
	if it.kind == "database" {
		return nil
	}
	requestID := "notion-import-" + pageID.String()
	page, err := client.RetrievePage(ctx, it.notionID)
	if err != nil {
		return err
	}
	tree, err := client.FetchBlockTree(ctx, it.notionID)
	if err != nil {
		return err
	}
	// A resumed import did not fetch the databases created by an earlier run.
	var unknown []string
	childDatabaseIDs(tree.Blocks, &unknown)
	for _, databaseID := range unknown {
		if _, ok := resolver.Pages[databaseID]; !ok {
			continue
		}
		if _, ok := resolver.InlineDatabases[databaseID]; ok {
			continue
		}
		database, err := client.RetrieveDatabase(ctx, databaseID)
		switch {
		case err == nil:
			resolver.InlineDatabases[databaseID] = database.IsInline
		case isPageFailure(err):
			resolver.InlineDatabases[databaseID] = false
		default:
			return err
		}
	}
	// Files an earlier attempt of this page already attached (a retry reuses them).
	attached, err := s.attachedFiles(dbctx, workspaceID, pageID)
	if err != nil {
		return err
	}
	downloaded := map[string]bool{}
	// A row's files properties are downloaded with its body.
	var rowFiles []RowFileProperty
	if inDatabase {
		rowFiles = RowFiles(&page, &report.ConvertReport)
	}
	refs := CollectFileRefs(&page, tree.Blocks)
	for _, property := range rowFiles {
		for _, file := range property.Files {
			refs = append(refs, NotionFileRef{Source: FileSourceFile, OwnerID: page.ID, URL: file.URL, Name: file.Name})
		}
	}
	for _, file := range refs {
		if downloaded[file.URL] {
			continue
		}
		downloaded[file.URL] = true
		if _, ok := resolver.Files[file.URL]; ok {
			continue
		}
		bytes, err := client.DownloadFile(ctx, file.URL, s.settings.MaxFileBytes)
		if IsKind(err, KindUnauthorized) {
			return &NotionError{Kind: KindUnauthorized}
		}
		if err != nil {
			slog.Debug("Notion file download skipped", "error", err)
			continue
		}
		// A retried page reuses the files its earlier attempt already attached.
		digest := sha256.Sum256(bytes.Bytes)
		hash := hex.EncodeToString(digest[:])
		reused := false
		for _, existing := range attached {
			if existing.sha256 == hash && existing.size == int64(len(bytes.Bytes)) {
				resolver.Files[file.URL] = existing.file
				reused = true
				break
			}
		}
		if reused {
			continue
		}
		name := bytes.FileName
		if file.Name != nil && strings.TrimFunc(*file.Name, unicode.IsSpace) != "" {
			name = *file.Name
		}
		stored, err := s.files.CreateFromBytes(dbctx, workspaceID, pageID, userID, SanitizeFileName(name),
			bytes.Bytes, requestID)
		if err != nil {
			slog.Debug("Notion file could not be attached", "error", err)
			continue
		}
		report.FilesImported++
		resolver.Files[file.URL] = ResolvedFile{URL: stored.URL, Name: stored.FileName}
	}
	options := DefaultConvertOptions()
	options.RowProperties = !inDatabase
	convertContext := NewConvertContext(resolver).WithOptions(options)
	converted := ConvertPage(&page, tree.Blocks, convertContext)
	convertReport := convertContext.IntoReport()
	report.Merge(&convertReport)
	var coverURL *string
	if converted.Cover != nil {
		switch cover := converted.Cover; cover.Kind {
		case PageCoverExternal:
			if strings.HasPrefix(cover.URL, "https://") && utf8.RuneCountInString(cover.URL) <= maxCoverURLChars {
				coverURL = ptr(cover.URL)
			}
		case PageCoverFile:
			if file, ok := resolver.Files[cover.File.URL]; ok {
				coverURL = ptr(file.URL)
			}
		}
	}
	fileValues := rowFileValues(rowFiles, resolver)
	// Notion files are per-page: forget them so the map stays small.
	clear(resolver.Files)
	var children []string
	childPageIDs(tree.Blocks, &children)
	var ordered []id.ID
	for _, notionID := range children {
		if raw, ok := resolver.Pages[notionID]; ok {
			if parsed, err := id.Parse(raw); err == nil {
				ordered = append(ordered, parsed)
			}
		}
	}
	if len(ordered) > 0 {
		if err := s.pages.OrderChildren(dbctx, workspaceID, userID, pageID, ordered); err != nil {
			return pageFailureOf(err)
		}
	}
	changes := pages.Changes{Title: ptr(Clamp(converted.Title, maxTitleChars, maxTitleBytes)),
		Icon:    pages.Optional[string]{Set: true, Value: clampIcon(converted.Icon)},
		Content: converted.Content, HasContent: true,
		// The imported state becomes an import version in the page history.
		Origin: pages.OriginImport}
	if coverURL != nil {
		changes.CoverURL = pages.Optional[string]{Set: true, Value: coverURL}
	}
	current, err := s.pages.Get(dbctx, workspaceID, pageID, userID)
	if err != nil {
		return pageFailureOf(err)
	}
	if _, err := s.pages.Update(dbctx, workspaceID, pageID, userID, current.Version, changes, requestID,
		timestamp.Now()); err != nil {
		return pageFailureOf(err)
	}
	if current.DatabaseID != nil && len(fileValues) > 0 {
		values := make([]databases.RawValue, 0, len(fileValues))
		for _, value := range fileValues {
			values = append(values, databases.RawValue{PropertyID: PropertyID(*current.DatabaseID, value.notionID),
				Value: value.value})
		}
		_, err := s.databases.UpdateValues(dbctx, workspaceID, *current.DatabaseID, pageID, userID, values,
			requestID, timestamp.Now())
		var invalid *databases.InvalidError
		// The property is gone (deleted, or past the property limit).
		if err != nil && !errors.As(err, &invalid) {
			return rowFailure(err)
		}
	}
	return nil
}

// attachedFile is a file of the page with its content hash and size.
type attachedFile struct {
	sha256 string
	size   int64
	file   ResolvedFile
}

func (s *NotionImportService) attachedFiles(ctx context.Context, workspaceID, pageID id.ID) ([]attachedFile, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT page_files.id, page_files.file_name, attachment_blobs.sha256, "+
		"attachment_blobs.byte_size FROM page_files "+
		"JOIN attachment_blobs ON attachment_blobs.id = page_files.blob_id "+
		"WHERE page_files.workspace_id = $1 AND page_files.page_id = $2 "+
		"ORDER BY page_files.created_at, page_files.id", workspaceID, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []attachedFile
	for rows.Next() {
		var (
			raw, name string
			file      attachedFile
		)
		if err := rows.Scan(&raw, &name, &file.sha256, &file.size); err != nil {
			return nil, err
		}
		fileID, err := id.Parse(raw)
		if err != nil {
			continue
		}
		file.file = ResolvedFile{URL: pagefiles.URL(workspaceID, pageID, fileID), Name: name}
		files = append(files, file)
	}
	return files, rows.Err()
}

// shouldStop is whether to stop before the next page; a workspace that became read-only fails the import.
func (s *NotionImportService) shouldStop(ctx context.Context, importID, workspaceID id.ID) (bool, error) {
	if ctx.Err() != nil {
		return true, nil
	}
	dbctx := context.WithoutCancel(ctx)
	if err := s.ensureWritable(dbctx, workspaceID); err != nil {
		return false, err
	}
	status, err := s.status(dbctx, importID)
	if err != nil {
		return false, err
	}
	return status == nil || *status != string(StatusImporting), nil
}

// ensureWritable: on Orbit Cloud, a read-only workspace (past its trial, no subscription) takes no imported pages.
func (s *NotionImportService) ensureWritable(ctx context.Context, workspaceID id.ID) error {
	readOnly, err := hooks.WorkspaceReadOnly(ctx, workspaceID)
	if err != nil {
		return err
	}
	if readOnly {
		return fatalFailure("The import stopped because the workspace is read-only: it has no active subscription.")
	}
	return nil
}

func (s *NotionImportService) failItem(ctx context.Context, importID id.ID, notionID, message string) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE notion_import_items SET status = 'failed', error = $1 "+
		"WHERE import_id = $2 AND notion_id = $3 AND status <> 'failed'", Clamp(message, 500, 2_000), importID,
		notionID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE notion_imports SET failed = failed + $1, updated_at = $2 WHERE id = $3",
		changed, timestamp.Now(), importID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *NotionImportService) saveProgress(ctx context.Context, importID id.ID, report *storedReport, done,
	failed int64) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE notion_imports SET done = done + $1, failed = failed + $2, "+
		"report_json = $3, updated_at = $4 WHERE id = $5", done, failed, marshal(report), timestamp.Now(), importID)
	return err
}

func (s *NotionImportService) loadItems(ctx context.Context, importID id.ID) ([]item, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT notion_id, kind, parent_notion_id, title, icon, page_id, "+
		"status FROM notion_import_items WHERE import_id = $1 ORDER BY position", importID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []item
	for rows.Next() {
		var (
			it     item
			pageID *string
		)
		if err := rows.Scan(&it.notionID, &it.kind, &it.parentNotionID, &it.title, &it.icon, &pageID,
			&it.status); err != nil {
			return nil, err
		}
		if pageID != nil {
			parsed, err := id.Parse(*pageID)
			if err != nil {
				return nil, fatalFailure("Stored import data is invalid.")
			}
			it.pageID = &parsed
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// fetchSource fetches the data source an import item stands for (a database id, or a data source id when the
// database has several), with its views and rows. Views that cannot be read give nil views (the database gets a
// default table).
func fetchSource(ctx context.Context, client *NotionClient, notionID string) (*fetchedSource, error) {
	var database *NotionDatabase
	dataSourceID := notionID
	retrieved, err := client.RetrieveDatabase(ctx, notionID)
	switch {
	case err == nil:
		if len(retrieved.DataSources) == 0 {
			return nil, pageFailure("The Notion database has no data source.")
		}
		database, dataSourceID = &retrieved, retrieved.DataSources[0].ID
	case !IsKind(err, KindObjectNotFound):
		return nil, err
	}
	dataSource, err := client.RetrieveDataSource(ctx, dataSourceID)
	if err != nil {
		return nil, err
	}
	fetched := &fetchedSource{}
	if database != nil && len(database.DataSources) <= 1 {
		fetched.title = DatabaseTitle(database)
	} else {
		fetched.title = DataSourceTitle(&dataSource)
	}
	if database != nil {
		fetched.databaseID = &database.ID
		fetched.isInline = &database.IsInline
	} else if raw, ok := dataSource.DatabaseID(); ok {
		fetched.databaseID = &raw
	}
	var views *[]NotionView
	if fetched.databaseID != nil {
		listed, err := fetchViews(ctx, client, *fetched.databaseID)
		switch {
		case err == nil:
			views = &listed
		case !isPageFailure(err):
			return nil, err
		}
	}
	rows, err := client.QueryDataSourceAll(ctx, dataSourceID)
	if err != nil {
		return nil, err
	}
	fetched.source = Source{DataSource: dataSource, Views: views, Rows: rows.Pages}
	return fetched, nil
}

// fetchViews is the database's views in Notion's order; a view that is gone meanwhile is skipped.
func fetchViews(ctx context.Context, client *NotionClient, databaseID string) ([]NotionView, error) {
	ids, err := client.ListViewIDs(ctx, databaseID)
	if err != nil {
		return nil, err
	}
	views := []NotionView{}
	for _, viewID := range ids {
		view, err := client.RetrieveView(ctx, viewID)
		switch {
		case err == nil:
			views = append(views, view)
		case IsKind(err, KindObjectNotFound, KindRestrictedResource):
		default:
			return nil, err
		}
	}
	return views, nil
}

func trialFailure(reached *hooks.TrialLimitReached) error {
	return fatalFailure("The import stopped at the trial's limit. " + reached.Detail())
}

// rowFileValues is the files values of a row's files properties, from the files its import attached: (Notion
// property id, value), empty ones left out.
func rowFileValues(rowFiles []RowFileProperty, resolver *MapResolver) []rowFileValue {
	var values []rowFileValue
	for _, property := range rowFiles {
		seen := map[id.ID]bool{}
		value := []any{}
		for _, file := range property.Files {
			resolved, ok := resolver.Files[file.URL]
			if !ok {
				continue
			}
			_, _, fileID, ok := pagefiles.ParseURL(resolved.URL)
			if !ok || seen[fileID] {
				continue
			}
			seen[fileID] = true
			value = append(value, map[string]any{"file_id": fileID.String(), "name": resolved.Name})
		}
		if len(value) > 0 {
			values = append(values, rowFileValue{notionID: property.NotionID, value: value})
		}
	}
	return values
}

// pageFailureOf is page_failure: what a page store error means for the page being filled.
func pageFailureOf(err error) error {
	var conflict *pages.VersionConflictError
	switch {
	case pages.IsUnavailable(err):
		return err
	case pages.IsNotFound(err):
		return pageFailure("The page was deleted during the import.")
	case errors.As(err, &conflict):
		return pageFailure("The page was edited during the import.")
	case errors.Is(err, pages.ErrLocked):
		return pageFailure("The page was locked during the import.")
	}
	return pageFailure("The page could not be saved: " + pages.ErrorText(err) + ".")
}

// rowFailure is row_failure: what a database store error means for the row (or database) being created.
func rowFailure(err error) error {
	var trial *hooks.TrialLimitReached
	switch {
	case errors.As(err, &trial):
		return trialFailure(trial)
	case databases.IsUnavailable(err):
		return err
	case errors.Is(err, databases.ErrNotFound):
		return pageFailure("The database was deleted during the import.")
	}
	return pageFailure("The row could not be created: " + err.Error() + ".")
}

// childPageIDs is the child_page and child_database ids in document order (inside toggles and columns too).
func childPageIDs(nodes []BlockNode, out *[]string) {
	for i := range nodes {
		block := &nodes[i].Block
		if block.IsPageBoundary() && !block.InTrash {
			if normalized, ok := NormalizeID(block.ID); ok {
				*out = append(*out, normalized)
			}
		}
		childPageIDs(nodes[i].Children, out)
	}
}

func childDatabaseIDs(nodes []BlockNode, out *[]string) {
	for i := range nodes {
		if nodes[i].Block.Kind == "child_database" {
			if normalized, ok := NormalizeID(nodes[i].Block.ID); ok {
				*out = append(*out, normalized)
			}
		}
		childDatabaseIDs(nodes[i].Children, out)
	}
}
