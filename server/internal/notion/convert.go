package notion

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// Notion block JSON → BlockNote block JSON for Orbit pages. Pure functions, no IO.
//
// The caller fetches a page's block tree, downloads its Notion-hosted files (CollectFileRefs), creates Orbit pages,
// and then converts with a Resolver that answers "which Orbit page is this Notion page?" and "which Orbit URL has
// this file?".
//
// Output follows Orbit's editor schema (BlockNote 0.55 default blocks + the custom page and callout blocks): every
// block is { id, type, props, content?, children } with all props spelled out. Blocks are map[string]any, so they
// encode with sorted keys like a generic JSON value. Lossy mappings are counted in ConvertReport.

// Resolver answers the converter's questions about the import. Ids passed in are normalized (dashed, lowercase)
// Notion ids.
type Resolver interface {
	// PageLink is the Orbit page id for an imported Notion page or database; false when it is not part of the
	// import (links then point to Notion).
	PageLink(notionID string) (string, bool)
	// FileURL is the uploaded Orbit copy of a Notion-hosted file; false when it was not downloaded.
	FileURL(file *NotionFileRef) (ResolvedFile, bool)
	// PageTitle is a title for a Notion page when the block itself has none (link_to_page, relations).
	PageTitle(notionID string) (string, bool)
	// DatabaseIsInline is Notion's is_inline for a database; false when unknown (the database then shows as a
	// page link, which hides nothing).
	DatabaseIsInline(notionID string) bool
	// UserName is a display name for a Notion user id (people properties and mentions without a name).
	UserName(userID string) (string, bool)
	// MemberByEmail is the Orbit member with this email (lowercase), for user mentions that carry one; false
	// keeps the mention as @Name text.
	MemberByEmail(email string) (ResolvedMember, bool)
}

// ResolvedFile is an uploaded file: the URL the editor loads and the display name.
type ResolvedFile struct {
	URL  string `json:"url"`
	Name string `json:"name"`
}

// ResolvedMember is an Orbit member a Notion user mention points to.
type ResolvedMember struct {
	UserID string
	Name   string
}

// MapResolver is a Resolver backed by maps. Files is keyed by NotionFileRef.URL.
type MapResolver struct {
	Pages  map[string]string
	Files  map[string]ResolvedFile
	Titles map[string]string
	// InlineDatabases is Notion's is_inline by Notion database id.
	InlineDatabases map[string]bool
	Users           map[string]string
	// Members are Orbit members by lowercase email.
	Members map[string]ResolvedMember
}

// NewMapResolver is MapResolver::default() with every map allocated.
func NewMapResolver() *MapResolver {
	return &MapResolver{
		Pages:           map[string]string{},
		Files:           map[string]ResolvedFile{},
		Titles:          map[string]string{},
		InlineDatabases: map[string]bool{},
		Users:           map[string]string{},
		Members:         map[string]ResolvedMember{},
	}
}

func (r *MapResolver) PageLink(notionID string) (string, bool) {
	value, ok := r.Pages[notionID]
	return value, ok
}

func (r *MapResolver) FileURL(file *NotionFileRef) (ResolvedFile, bool) {
	value, ok := r.Files[file.URL]
	return value, ok
}

func (r *MapResolver) PageTitle(notionID string) (string, bool) {
	value, ok := r.Titles[notionID]
	return value, ok
}

func (r *MapResolver) DatabaseIsInline(notionID string) bool {
	return r.InlineDatabases[notionID]
}

func (r *MapResolver) UserName(userID string) (string, bool) {
	value, ok := r.Users[userID]
	return value, ok
}

func (r *MapResolver) MemberByEmail(email string) (ResolvedMember, bool) {
	value, ok := r.Members[email]
	return value, ok
}

// ConvertOptions are the conversion limits.
type ConvertOptions struct {
	// MaxContentBytes cuts top-level blocks (and adds a note) once the serialized content would exceed it; nil
	// keeps everything. Default 900 KB, below the 1 MiB page body limit.
	MaxContentBytes *int
	// RowProperties starts a database row with its properties as a table. Off for rows imported into an Orbit
	// database, which hold the values themselves.
	RowProperties bool
}

// DefaultConvertOptions is ConvertOptions::default().
func DefaultConvertOptions() ConvertOptions {
	maxContentBytes := 900 * 1024
	return ConvertOptions{MaxContentBytes: &maxContentBytes, RowProperties: true}
}

// ConvertContext is the state for converting one page: resolver, block id generator, options and report.
type ConvertContext struct {
	resolver Resolver
	nextID   func() string
	options  ConvertOptions
	report   ConvertReport
}

// NewConvertContext is a context that generates UUIDv7 block ids.
func NewConvertContext(resolver Resolver) *ConvertContext {
	return &ConvertContext{
		resolver: resolver,
		nextID:   func() string { return id.New().String() },
		options:  DefaultConvertOptions(),
		report:   NewConvertReport(),
	}
}

// WithIDGenerator replaces the block id generator (tests use a counter for stable output).
func (c *ConvertContext) WithIDGenerator(nextID func() string) *ConvertContext {
	c.nextID = nextID
	return c
}

func (c *ConvertContext) WithOptions(options ConvertOptions) *ConvertContext {
	c.options = options
	return c
}

func (c *ConvertContext) Report() *ConvertReport {
	return &c.report
}

func (c *ConvertContext) IntoReport() ConvertReport {
	return c.report
}

func (c *ConvertContext) id() string {
	return c.nextID()
}

func (c *ConvertContext) skip(kind string) {
	c.report.ensure()
	c.report.Skipped[kind]++
}

func (c *ConvertContext) lossy(kind string) {
	c.report.ensure()
	c.report.Lossy[kind]++
}

// pageHref is /docs/<orbit id> for an imported page, else the fallback when it is an https URL, else the Notion
// URL (counted as unresolved).
func (c *ConvertContext) pageHref(notionID, fallback string, hasFallback bool) string {
	if orbitID, ok := c.resolver.PageLink(notionID); ok {
		return "/docs/" + orbitID
	}
	c.report.UnresolvedPageLinks++
	if hasFallback && strings.HasPrefix(fallback, "https://") {
		return fallback
	}
	return notionURL(notionID)
}

// ConvertedPage is a converted page: Orbit page fields plus BlockNote content.
type ConvertedPage struct {
	Title string `json:"title"`
	// Icon is the emoji icon, when the Notion icon is an emoji.
	Icon    *string    `json:"icon"`
	Cover   *PageCover `json:"cover"`
	Content []any      `json:"content"`
}

// PageCoverKind is PageCover's JSON type tag.
type PageCoverKind string

const (
	PageCoverExternal PageCoverKind = "external"
	PageCoverFile     PageCoverKind = "file"
)

// PageCover is a page cover: external URLs are kept as cover_url (Kind external, URL); Notion-hosted covers are
// uploaded (Kind file, File).
type PageCover struct {
	Kind PageCoverKind
	URL  string
	File NotionFileRef
}

// MarshalJSON writes the internally tagged form: {"type":"external","url":…} or {"type":"file", <file ref>}.
func (c PageCover) MarshalJSON() ([]byte, error) {
	if c.Kind == PageCoverExternal {
		return jsonx.Marshal(struct {
			Type PageCoverKind `json:"type"`
			URL  string        `json:"url"`
		}{c.Kind, c.URL})
	}
	file, err := jsonx.Marshal(c.File)
	if err != nil {
		return nil, err
	}
	return append([]byte(`{"type":"file",`), file[1:]...), nil
}

// ConvertPage converts a page. Database rows (data source parent) get their properties as a table first (unless
// RowProperties is off). Content larger than MaxContentBytes is cut at a top-level block with a note.
func ConvertPage(page *NotionPage, blocks []BlockNode, ctx *ConvertContext) ConvertedPage {
	content := []any{}
	if ctx.options.RowProperties && page.Parent != nil &&
		(page.Parent.Type == ParentDataSourceID || page.Parent.Type == ParentDatabaseID) {
		if table, ok := DatabaseRowPropertiesTable(page, ctx); ok {
			content = append(content, table)
		}
	}
	content = convertNodes(blocks, ctx, content)
	content = truncateContent(content, ctx)
	converted := ConvertedPage{Title: PageTitle(page), Cover: PageCoverOf(page), Content: content}
	if icon, ok := PageIcon(page); ok {
		converted.Icon = &icon
	}
	return converted
}

// ConvertBlocks converts blocks (no properties table, no truncation).
func ConvertBlocks(blocks []BlockNode, ctx *ConvertContext) []any {
	return convertNodes(blocks, ctx, []any{})
}

// PageCoverOf is the page cover: an external URL, or a Notion-hosted file to download.
func PageCoverOf(page *NotionPage) *PageCover {
	if page.Cover == nil {
		return nil
	}
	kind, _ := StrAt(page.Cover, "type")
	switch kind {
	case "external":
		if url, ok := StrAt(page.Cover, "external", "url"); ok {
			return &PageCover{Kind: PageCoverExternal, URL: url}
		}
	case "file":
		if file, ok := fileRef(page.Cover, FileSourceCover, page.ID, nil); ok {
			return &PageCover{Kind: PageCoverFile, File: file}
		}
	}
	return nil
}

// CollectFileRefs lists every Notion-hosted file of a page (cover and blocks) that the caller should download
// before converting; page may be nil. External files are not included (they stay links).
func CollectFileRefs(page *NotionPage, blocks []BlockNode) []NotionFileRef {
	refs := []NotionFileRef{}
	if page != nil {
		if cover := PageCoverOf(page); cover != nil && cover.Kind == PageCoverFile {
			refs = append(refs, cover.File)
		}
	}
	return collectBlockFiles(blocks, refs)
}

func collectBlockFiles(nodes []BlockNode, refs []NotionFileRef) []NotionFileRef {
	for i := range nodes {
		block := &nodes[i].Block
		if source, ok := mediaSource(block.Kind); ok {
			if file, ok := fileRef(block.Data(), source, block.ID, mediaName(block.Data())); ok {
				refs = append(refs, file)
			}
		}
		if block.Kind == "embed" {
			if url, ok := StrAt(block.Data(), "url"); ok && IsAllowedFileURL(url) {
				refs = append(refs, NotionFileRef{Source: FileSourceFile, OwnerID: block.ID, URL: url})
			}
		}
		refs = collectBlockFiles(nodes[i].Children, refs)
	}
	return refs
}

func mediaSource(kind string) (FileSource, bool) {
	switch kind {
	case "image":
		return FileSourceImage, true
	case "file":
		return FileSourceFile, true
	case "pdf":
		return FileSourcePdf, true
	case "video":
		return FileSourceVideo, true
	case "audio":
		return FileSourceAudio, true
	}
	return "", false
}

// mediaName is the trimmed `name` of a file block, nil when missing or blank.
func mediaName(data any) *string {
	name, ok := StrAt(data, "name")
	if name = strings.TrimSpace(name); !ok || name == "" {
		return nil
	}
	return &name
}

// fileRef reads a `type: "file"` file object.
func fileRef(file any, source FileSource, ownerID string, name *string) (NotionFileRef, bool) {
	if kind, _ := StrAt(file, "type"); kind != "file" {
		return NotionFileRef{}, false
	}
	url, ok := StrAt(file, "file", "url")
	if !ok {
		return NotionFileRef{}, false
	}
	ref := NotionFileRef{Source: source, OwnerID: ownerID, URL: url, Name: name}
	if expiry, ok := StrAt(file, "file", "expiry_time"); ok {
		ref.ExpiryTime = &expiry
	}
	return ref, true
}

func convertNodes(nodes []BlockNode, ctx *ConvertContext, out []any) []any {
	for i := range nodes {
		out = convertNode(&nodes[i], ctx, out)
	}
	return out
}

// convertNode appends the BlockNote blocks of one Notion block (zero or more) to out.
func convertNode(node *BlockNode, ctx *ConvertContext, out []any) []any {
	block := &node.Block
	if block.InTrash {
		return out
	}
	data := block.Data()
	switch block.Kind {
	case "paragraph":
		content := inlineRichText(data, ctx)
		children := ConvertBlocks(node.Children, ctx)
		return append(out, makeBlock(ctx, "paragraph", defaultProps(data), content, children))
	case "heading_1", "heading_2", "heading_3", "heading_4":
		level, err := strconv.ParseUint(block.Kind[8:], 10, 8)
		if err != nil {
			level = 1
		}
		toggleable := jsonTrue(data, "is_toggleable")
		content := inlineRichText(data, ctx)
		children := ConvertBlocks(node.Children, ctx)
		props := defaultProps(data)
		props["level"] = doc.Int(int64(level))
		props["isToggleable"] = toggleable
		return append(out, makeBlock(ctx, "heading", props, content, children))
	case "bulleted_list_item":
		return simpleBlock(node, "bulletListItem", defaultProps(data), ctx, out)
	case "numbered_list_item":
		props := defaultProps(data)
		if field, ok := jsonField(data, "list_start_index"); ok {
			if start, ok := jsonU64(field); ok {
				props["start"] = jsonUint(start)
			}
		}
		if format, ok := StrAt(data, "list_format"); ok && format != "numbers" {
			ctx.lossy("numbered_list_format")
		}
		return simpleBlock(node, "numberedListItem", props, ctx, out)
	case "to_do":
		props := defaultProps(data)
		props["checked"] = jsonTrue(data, "checked")
		return simpleBlock(node, "checkListItem", props, ctx, out)
	case "toggle":
		return simpleBlock(node, "toggleListItem", defaultProps(data), ctx, out)
	case "quote":
		return simpleBlock(node, "quote", quoteProps(data), ctx, out)
	case "callout":
		return calloutBlock(node, ctx, out)
	case "code":
		return codeBlock(data, ctx, out)
	case "divider":
		return append(out, makeBlock(ctx, "divider", map[string]any{}, nil, nil))
	case "table":
		return tableBlock(node, ctx, out)
	case "equation":
		ctx.lossy("equation")
		expression, _ := StrAt(data, "expression")
		content := []any{}
		if expression != "" {
			content = append(content, styledText(expression, codeStyle()))
		}
		return append(out, makeBlock(ctx, "paragraph", defaultProps(nil), content, nil))
	case "child_page":
		title, _ := StrAt(data, "title")
		return pageReference(block.ID, title, pageBlockPage, ctx, out)
	// Notion uses this block for inline and full-page databases alike. Both are imported as a database sub-page;
	// only an inline one shows its views here.
	case "child_database":
		title, _ := StrAt(data, "title")
		kind := pageBlockPage
		if notionID, ok := NormalizeID(block.ID); ok && ctx.resolver.DatabaseIsInline(notionID) {
			kind = pageBlockDatabase
		}
		return pageReference(block.ID, title, kind, ctx, out)
	case "link_to_page":
		target := ""
		if kind, ok := StrAt(data, "type"); ok {
			target, _ = StrAt(data, kind)
		}
		title := ""
		if notionID, ok := NormalizeID(target); ok {
			title, _ = ctx.resolver.PageTitle(notionID)
		}
		return pageReference(target, title, pageBlockPage, ctx, out)
	case "image", "file", "pdf", "video", "audio":
		return mediaBlock(node, ctx, out)
	case "bookmark", "link_preview":
		url, _ := StrAt(data, "url")
		return linkParagraph(url, data, ctx, out)
	case "embed":
		return embedBlock(node, ctx, out)
	case "column_list":
		ctx.lossy("column_list")
		for i := range node.Children {
			out = convertNodes(node.Children[i].Children, ctx, out)
		}
		return out
	case "column":
		return convertNodes(node.Children, ctx, out)
	case "synced_block":
		if from, ok := jsonField(data, "synced_from"); len(node.Children) == 0 && ok && from != nil {
			ctx.skip("synced_block_unavailable")
		}
		return convertNodes(node.Children, ctx, out)
	case "tab":
		ctx.lossy("tab")
		for i := range node.Children {
			tab := &node.Children[i]
			label := inlineRichText(tab.Block.Data(), ctx)
			if len(label) > 0 {
				props := defaultProps(nil)
				props["level"] = doc.Int(3)
				props["isToggleable"] = false
				out = append(out, makeBlock(ctx, "heading", props, label, nil))
			}
			out = convertNodes(tab.Children, ctx, out)
		}
		return out
	case "meeting_notes", "transcription":
		ctx.lossy("meeting_notes")
		title := ""
		if items, ok := jsonArray(data, "title"); ok {
			title = PlainText(items)
		}
		if title != "" {
			content := []any{styledText(title, map[string]any{"bold": true})}
			out = append(out, makeBlock(ctx, "paragraph", defaultProps(nil), content, nil))
		}
		return convertNodes(node.Children, ctx, out)
	case "table_of_contents", "breadcrumb", "template", "table_row":
		ctx.skip(block.Kind)
		return out
	case "unsupported":
		inner, ok := StrAt(data, "block_type")
		if !ok {
			inner = "unknown"
		}
		ctx.skip("unsupported:" + inner)
		return out
	}
	// A block type newer than this code: keep any nested content.
	ctx.skip(block.Kind)
	return convertNodes(node.Children, ctx, out)
}

// simpleBlock is an inline-content block whose children nest.
func simpleBlock(node *BlockNode, kind string, props map[string]any, ctx *ConvertContext, out []any) []any {
	content := inlineRichText(node.Block.Data(), ctx)
	children := ConvertBlocks(node.Children, ctx)
	return append(out, makeBlock(ctx, kind, props, content, children))
}

// defaultCalloutEmoji is the default callout emoji (same as the editor's callout block).
const defaultCalloutEmoji = "💡"

// calloutBlock turns a callout into Orbit's callout block (emoji, colors, rich text, nested children). A Notion
// icon that is not an emoji (native icon, custom emoji, image) becomes the default emoji and is counted as
// callout_icon.
func calloutBlock(node *BlockNode, ctx *ConvertContext, out []any) []any {
	data := node.Block.Data()
	icon, hasIcon := jsonField(data, "icon")
	hasIcon = hasIcon && icon != nil
	emoji, ok := emojiIcon(icon)
	if !ok {
		if hasIcon {
			ctx.lossy("callout_icon")
		}
		emoji = defaultCalloutEmoji
	}
	props := quoteProps(data)
	props["emoji"] = emoji
	content := inlineRichText(data, ctx)
	children := ConvertBlocks(node.Children, ctx)
	return append(out, makeBlock(ctx, "callout", props, content, children))
}

func codeBlock(data any, ctx *ConvertContext, out []any) []any {
	source := ""
	if items, ok := jsonArray(data, "rich_text"); ok {
		source = PlainText(items)
	}
	language, ok := StrAt(data, "language")
	if !ok {
		language = "plain text"
	}
	content := []any{}
	if source != "" {
		content = append(content, plain(source))
	}
	props := map[string]any{"language": codeLanguage(language)}
	out = append(out, makeBlock(ctx, "codeBlock", props, content, nil))
	if caption := richArray(data, "caption"); len(caption) > 0 {
		ctx.lossy("code_caption")
		content := richTextToInline(caption, ctx)
		out = append(out, makeBlock(ctx, "paragraph", defaultProps(nil), content, nil))
	}
	return out
}

func tableBlock(node *BlockNode, ctx *ConvertContext, out []any) []any {
	data := node.Block.Data()
	var rows [][]any
	var others []BlockNode
	for _, child := range node.Children {
		if child.Block.Kind != "table_row" {
			others = append(others, child)
			continue
		}
		if child.Block.InTrash {
			continue
		}
		if cells, ok := jsonArray(child.Block.Data(), "cells"); ok {
			rows = append(rows, cells)
		}
	}
	if len(rows) == 0 {
		ctx.skip("table_empty")
		return out
	}
	width := 0
	if field, ok := jsonField(data, "table_width"); ok {
		if value, ok := jsonU64(field); ok {
			width = int(value)
		}
	}
	if width == 0 {
		for _, cells := range rows {
			width = max(width, len(cells))
		}
	}
	tableRows := make([]any, 0, len(rows))
	for _, cells := range rows {
		row := make([]any, 0, width)
		for index := 0; index < width; index++ {
			content := []any{}
			if index < len(cells) {
				if items, ok := cells[index].([]any); ok {
					content = richTextToInline(items, ctx)
				}
			}
			row = append(row, tableCell(content))
		}
		tableRows = append(tableRows, map[string]any{"cells": row})
	}
	content := tableContent(width, jsonTrue(data, "has_column_header"), jsonTrue(data, "has_row_header"), tableRows)
	children := ConvertBlocks(others, ctx)
	return append(out, makeBlock(ctx, "table", tableProps(), content, children))
}

func tableCell(content []any) map[string]any {
	return map[string]any{
		"type": "tableCell",
		"props": map[string]any{
			"backgroundColor": "default",
			"textColor":       "default",
			"textAlignment":   "left",
			"colspan":         doc.Int(1),
			"rowspan":         doc.Int(1),
		},
		"content": nonNil(content),
	}
}

func tableContent(width int, headerRow, headerColumn bool, rows []any) map[string]any {
	content := map[string]any{
		"type":         "tableContent",
		"columnWidths": make([]any, width),
		"rows":         nonNil(rows),
	}
	if headerRow {
		content["headerRows"] = doc.Int(1)
	}
	if headerColumn {
		content["headerCols"] = doc.Int(1)
	}
	return content
}

func tableProps() map[string]any {
	return map[string]any{"textColor": "default"}
}

// mediaBlock converts image, file, pdf, video and audio blocks. Notion-hosted files become image or file blocks
// with the uploaded URL; external files stay links (the server never fetches them).
func mediaBlock(node *BlockNode, ctx *ConvertContext, out []any) []any {
	block := &node.Block
	data := block.Data()
	kind := block.Kind
	caption := PlainText(richArray(data, "caption"))
	name := mediaName(data)
	fileType, _ := StrAt(data, "type")
	switch fileType {
	case "file":
		source, ok := mediaSource(kind)
		if !ok {
			source = FileSourceFile
		}
		var resolved ResolvedFile
		file, found := fileRef(data, source, block.ID, name)
		if found {
			resolved, found = ctx.resolver.FileURL(&file)
		}
		if !found {
			ctx.report.MissingFiles++
			return missingFileNote(kind, name, ctx, out)
		}
		props := map[string]any{
			"backgroundColor": "default",
			"name":            resolved.Name,
			"url":             resolved.URL,
			"caption":         caption,
		}
		if kind == "image" {
			props["textAlignment"] = "left"
			props["showPreview"] = true
			return append(out, makeBlock(ctx, "image", props, nil, nil))
		}
		if kind != "file" {
			ctx.lossy(kind + "_as_file")
		}
		return append(out, makeBlock(ctx, "file", props, nil, nil))
	case "external":
		ctx.lossy("external_" + kind + "_as_link")
		url, _ := StrAt(data, "external", "url")
		label := url
		switch {
		case name != nil:
			label = *name
		case caption != "":
			label = caption
		}
		content := []any{plain(label)}
		if href, ok := resolveHref(url, ctx); ok {
			content = []any{link(href, content)}
		}
		return append(out, makeBlock(ctx, "paragraph", defaultProps(nil), content, nil))
	}
	ctx.report.MissingFiles++
	return missingFileNote(kind, name, ctx, out)
}

func missingFileNote(kind string, name *string, ctx *ConvertContext, out []any) []any {
	label := "File"
	switch kind {
	case "image":
		label = "Image"
	case "pdf":
		label = "PDF"
	case "video":
		label = "Video"
	case "audio":
		label = "Audio"
	}
	message := label + " not imported from Notion"
	if name != nil {
		message += ": " + *name
	}
	content := []any{styledText(message, map[string]any{"italic": true})}
	return append(out, makeBlock(ctx, "paragraph", defaultProps(nil), content, nil))
}

// embedBlock: embeds are links, except embeds of Notion-hosted uploads, which become file blocks.
func embedBlock(node *BlockNode, ctx *ConvertContext, out []any) []any {
	block := &node.Block
	data := block.Data()
	url, _ := StrAt(data, "url")
	if !IsAllowedFileURL(url) {
		return linkParagraph(url, data, ctx, out)
	}
	file := NotionFileRef{Source: FileSourceFile, OwnerID: block.ID, URL: url}
	ctx.lossy("embed_as_file")
	resolved, ok := ctx.resolver.FileURL(&file)
	if !ok {
		ctx.report.MissingFiles++
		return missingFileNote("file", nil, ctx, out)
	}
	props := map[string]any{
		"backgroundColor": "default",
		"name":            resolved.Name,
		"url":             resolved.URL,
		"caption":         PlainText(richArray(data, "caption")),
	}
	return append(out, makeBlock(ctx, "file", props, nil, nil))
}

// linkParagraph turns a bookmark, embed or link preview into a paragraph with a link (caption as text when
// present).
func linkParagraph(url string, data any, ctx *ConvertContext, out []any) []any {
	label := PlainText(richArray(data, "caption"))
	if label == "" {
		label = url
	}
	if label == "" {
		ctx.skip("empty_link")
		return out
	}
	content := []any{plain(label)}
	if href, ok := resolveHref(url, ctx); ok {
		content = []any{link(href, content)}
	}
	return append(out, makeBlock(ctx, "paragraph", defaultProps(nil), content, nil))
}

// pageBlock is the editor block that shows an imported page or database.
type pageBlock int

const (
	pageBlockPage pageBlock = iota
	// pageBlockDatabase is a database block of the database's own views (linkId empty).
	pageBlockDatabase
)

// pageReference turns child_page, child_database and link_to_page into a page or database block when imported,
// else a link paragraph.
func pageReference(notionID, title string, kind pageBlock, ctx *ConvertContext, out []any) []any {
	normalized, ok := NormalizeID(notionID)
	if !ok {
		ctx.skip("link_to_page_invalid")
		return out
	}
	if orbitID, ok := ctx.resolver.PageLink(normalized); ok {
		if kind == pageBlockDatabase {
			props := map[string]any{"databaseId": orbitID, "linkId": ""}
			return append(out, makeBlock(ctx, "database", props, nil, nil))
		}
		return append(out, makeBlock(ctx, "page", map[string]any{"pageId": orbitID}, nil, nil))
	}
	ctx.report.UnresolvedPageLinks++
	content := []any{link(notionURL(normalized), []any{plain(nonEmptyTitle(title))})}
	return append(out, makeBlock(ctx, "paragraph", defaultProps(nil), content, nil))
}

// makeBlock is { id, type, props, content?, children }. A nil content leaves the key out; content is a []any of
// inline items or a tableContent object.
func makeBlock(ctx *ConvertContext, kind string, props map[string]any, content any, children []any) map[string]any {
	block := map[string]any{
		"id":       ctx.id(),
		"type":     kind,
		"props":    props,
		"children": nonNil(children),
	}
	if content != nil {
		if items, ok := content.([]any); ok {
			content = nonNil(items)
		}
		block["content"] = content
	}
	return block
}

// nonNil makes a nil slice empty, so it encodes as [].
func nonNil(items []any) []any {
	if items == nil {
		return []any{}
	}
	return items
}

// defaultProps are textColor, backgroundColor and textAlignment from a block's color.
func defaultProps(data any) map[string]any {
	props := quoteProps(data)
	props["textAlignment"] = "left"
	return props
}

// quoteProps are textColor and backgroundColor (quotes have no alignment).
func quoteProps(data any) map[string]any {
	color, ok := StrAt(data, "color")
	if !ok {
		color = "default"
	}
	textColor, background := splitColor(color)
	if textColor == "" {
		textColor = "default"
	}
	if background == "" {
		background = "default"
	}
	return map[string]any{"textColor": textColor, "backgroundColor": background}
}

// inlineRichText is the block's rich_text as inline content.
func inlineRichText(data any, ctx *ConvertContext) []any {
	return richTextToInline(richArray(data, "rich_text"), ctx)
}

func richArray(data any, key string) []any {
	items, _ := jsonArray(data, key)
	return items
}

func codeStyle() map[string]any {
	return map[string]any{"code": true}
}

// jsonUint is a JSON number for a u64.
func jsonUint(value uint64) any {
	return json.Number(strconv.FormatUint(value, 10))
}

// codeLanguage maps Notion code languages to BlockNote/Shiki language ids.
func codeLanguage(language string) string {
	language = strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, strings.TrimSpace(language))
	switch language {
	case "plain text", "":
		return "text"
	case "c++":
		return "cpp"
	case "c#":
		return "csharp"
	case "f#":
		return "fsharp"
	case "java/c/c++/c#":
		return "java"
	case "vb.net", "visual basic":
		return "vb"
	case "docker":
		return "dockerfile"
	case "markup":
		return "html"
	case "webassembly":
		return "wasm"
	case "objective-c":
		return "objective-c"
	}
	return strings.ReplaceAll(language, " ", "-")
}

// truncateContent keeps whole top-level blocks while the serialized content fits MaxContentBytes.
func truncateContent(content []any, ctx *ConvertContext) []any {
	if ctx.options.MaxContentBytes == nil {
		return content
	}
	kept, cut := CutToSize(content, *ctx.options.MaxContentBytes)
	if cut == 0 {
		return content
	}
	ctx.report.TruncatedBlocks += uint32(cut)
	note := []any{styledText(TruncationNote, map[string]any{"italic": true})}
	return append(kept, makeBlock(ctx, "paragraph", defaultProps(nil), note, nil))
}
