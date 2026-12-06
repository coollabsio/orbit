package notion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
)

// Tolerant models of the Notion API objects the import reads.
//
// JSON values are `any` in the shape doc.Parse gives: nil, bool, json.Number (the JSON text of the number),
// string, []any, map[string]any. A JSON object iterates in sorted key order:
// iterate Go maps with SortedKeys.

// Parent is where a page, database, data source or block lives (`parent`, tagged by `type`).
type Parent struct {
	// Type is page_id, database_id, data_source_id, block_id, workspace, or "" for a type this code does not know
	// (an unknown type).
	Type         string
	PageID       string
	DatabaseID   string
	DataSourceID string
	// DataSourceDatabaseID is data_source_id's optional database_id.
	DataSourceDatabaseID *string
	BlockID              string
	Workspace            bool
}

const (
	ParentPageID       = "page_id"
	ParentDatabaseID   = "database_id"
	ParentDataSourceID = "data_source_id"
	ParentBlockID      = "block_id"
	ParentWorkspace    = "workspace"
)

// ID is the parent's Notion id, when the parent is a page, database, data source or block.
func (p *Parent) ID() (string, bool) {
	if p == nil {
		return "", false
	}
	switch p.Type {
	case ParentPageID:
		return p.PageID, true
	case ParentDatabaseID:
		return p.DatabaseID, true
	case ParentDataSourceID:
		return p.DataSourceID, true
	case ParentBlockID:
		return p.BlockID, true
	}
	return "", false
}

func (p *Parent) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("invalid type: null, expected internally tagged enum Parent")
	}
	tagRaw, ok := raw["type"]
	if !ok {
		return errors.New("missing field `type`")
	}
	var tag string
	if err := json.Unmarshal(tagRaw, &tag); err != nil {
		return err
	}
	required := func(name string, dst *string) error {
		value, ok := raw[name]
		if !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
		return strictString(value, dst)
	}
	*p = Parent{Type: tag}
	switch tag {
	case ParentPageID:
		return required("page_id", &p.PageID)
	case ParentDatabaseID:
		return required("database_id", &p.DatabaseID)
	case ParentDataSourceID:
		if err := required("data_source_id", &p.DataSourceID); err != nil {
			return err
		}
		if value, ok := raw["database_id"]; ok {
			return json.Unmarshal(value, &p.DataSourceDatabaseID)
		}
		return nil
	case ParentBlockID:
		return required("block_id", &p.BlockID)
	case ParentWorkspace:
		if value, ok := raw["workspace"]; ok {
			return strictBool(value, &p.Workspace)
		}
		return nil
	}
	p.Type = ""
	return nil
}

func strictString(data json.RawMessage, dst *string) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("invalid type: null, expected a string")
	}
	return json.Unmarshal(data, dst)
}

func strictBool(data json.RawMessage, dst *bool) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("invalid type: null, expected a boolean")
	}
	return json.Unmarshal(data, dst)
}

// NotionPage is a Notion page (`object: "page"`). Partial page objects (only `id`) also decode.
type NotionPage struct {
	ID     string  `json:"id"`
	Parent *Parent `json:"parent"`
	// Properties maps a property name to its value (`{ "id", "type", "<type>": … }`).
	Properties     map[string]any `json:"properties"`
	Icon           any            `json:"icon"`
	Cover          any            `json:"cover"`
	URL            *string        `json:"url"`
	InTrash        bool           `json:"in_trash"`
	CreatedTime    *string        `json:"created_time"`
	LastEditedTime *string        `json:"last_edited_time"`
}

func (p *NotionPage) UnmarshalJSON(data []byte) error {
	type plain NotionPage
	var out plain
	if err := decodeStruct(data, &out, "id"); err != nil {
		return err
	}
	*p = NotionPage(out)
	return nil
}

// DataSourceRef is a data source reference inside a database object.
type DataSourceRef struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

func (r *DataSourceRef) UnmarshalJSON(data []byte) error {
	type plain DataSourceRef
	var out plain
	if err := decodeStruct(data, &out, "id"); err != nil {
		return err
	}
	*r = DataSourceRef(out)
	return nil
}

// NotionDatabase is a Notion database (`object: "database"`); since 2025-09-03 it holds data sources, not rows.
type NotionDatabase struct {
	ID          string          `json:"id"`
	Title       []any           `json:"title"`
	DataSources []DataSourceRef `json:"data_sources"`
	Parent      *Parent         `json:"parent"`
	Icon        any             `json:"icon"`
	Cover       any             `json:"cover"`
	URL         *string         `json:"url"`
	IsInline    bool            `json:"is_inline"`
	InTrash     bool            `json:"in_trash"`
}

func (d *NotionDatabase) UnmarshalJSON(data []byte) error {
	type plain NotionDatabase
	var out plain
	if err := decodeStruct(data, &out, "id"); err != nil {
		return err
	}
	*d = NotionDatabase(out)
	return nil
}

// NotionDataSource is a Notion data source (`object: "data_source"`): the table of rows under a database.
type NotionDataSource struct {
	ID    string `json:"id"`
	Title []any  `json:"title"`
	// Parent is usually database_id: the database that contains this data source.
	Parent *Parent `json:"parent"`
	// DatabaseParent is the parent of the containing database (page, block or workspace).
	DatabaseParent *Parent `json:"database_parent"`
	// Properties maps a property name to its schema.
	Properties map[string]any `json:"properties"`
	Icon       any            `json:"icon"`
	InTrash    bool           `json:"in_trash"`
}

func (d *NotionDataSource) UnmarshalJSON(data []byte) error {
	type plain NotionDataSource
	var out plain
	if err := decodeStruct(data, &out, "id"); err != nil {
		return err
	}
	*d = NotionDataSource(out)
	return nil
}

// DatabaseID is the id of the database that contains this data source.
func (d *NotionDataSource) DatabaseID() (string, bool) {
	if d.Parent == nil {
		return "", false
	}
	switch d.Parent.Type {
	case ParentDatabaseID:
		return d.Parent.DatabaseID, true
	case ParentDataSourceID:
		if d.Parent.DataSourceDatabaseID != nil {
			return *d.Parent.DataSourceDatabaseID, true
		}
	}
	return "", false
}

// NotionView is a database view (`object: "view"`). Filter and Sorts use the data source query shapes;
// Configuration is the type-specific layout.
type NotionView struct {
	ID           string         `json:"id"`
	DataSourceID *string        `json:"data_source_id"`
	Name         *string        `json:"name"`
	Kind         *string        `json:"type"`
	Filter       any            `json:"filter"`
	Sorts        []any          `json:"sorts"`
	QuickFilters map[string]any `json:"quick_filters"`
	// Configuration is nil when absent or null.
	Configuration any `json:"configuration"`
}

func (v *NotionView) UnmarshalJSON(data []byte) error {
	type plain NotionView
	var out plain
	if err := decodeStruct(data, &out, "id"); err != nil {
		return err
	}
	*v = NotionView(out)
	return nil
}

// SearchResult is one item of a search or data source query result, tagged by `object`.
type SearchResult struct {
	// Object is "page", "data_source", or "" for an object this code does not know (Other).
	Object     string
	Page       *NotionPage
	DataSource *NotionDataSource
}

func (r *SearchResult) UnmarshalJSON(data []byte) error {
	var head struct {
		Object *string `json:"object"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	if head.Object == nil {
		return errors.New("missing field `object`")
	}
	*r = SearchResult{}
	switch *head.Object {
	case "page":
		r.Object = "page"
		r.Page = &NotionPage{}
		return r.Page.UnmarshalJSON(data)
	case "data_source":
		r.Object = "data_source"
		r.DataSource = &NotionDataSource{}
		return r.DataSource.UnmarshalJSON(data)
	}
	return nil
}

// SearchKind is the kind of objects SearchAll lists.
type SearchKind int

const (
	SearchPages SearchKind = iota
	SearchDataSources
	// SearchAll has no object filter: pages and data sources.
	SearchAll
)

// SearchResults: Incomplete is true when Notion capped the result set.
type SearchResults struct {
	Results    []SearchResult
	Incomplete bool
}

// SearchPage is one page of search results; NextCursor is set while more results follow.
type SearchPage struct {
	Results    []SearchResult
	NextCursor *string
	Incomplete bool
}

// QueryResults are the rows of a data source; Incomplete is true when Notion capped the query (10,000 rows).
type QueryResults struct {
	Pages      []NotionPage
	Incomplete bool
}

// NotionUser is a Notion user (`GET /v1/users/me` returns the token's bot, or the person for a PAT).
type NotionUser struct {
	ID string `json:"id"`
	// Kind is person or bot.
	Kind      *string     `json:"type"`
	Name      *string     `json:"name"`
	AvatarURL *string     `json:"avatar_url"`
	Person    *PersonInfo `json:"person"`
	Bot       *BotInfo    `json:"bot"`
}

func (u *NotionUser) UnmarshalJSON(data []byte) error {
	type plain NotionUser
	var out plain
	if err := decodeStruct(data, &out, "id"); err != nil {
		return err
	}
	*u = NotionUser(out)
	return nil
}

// WorkspaceName is the workspace name, reported for bots owned by a workspace (internal connections).
func (u *NotionUser) WorkspaceName() (string, bool) {
	if u.Bot == nil || u.Bot.WorkspaceName == nil || strings.TrimSpace(*u.Bot.WorkspaceName) == "" {
		return "", false
	}
	return *u.Bot.WorkspaceName, true
}

type PersonInfo struct {
	Email *string `json:"email"`
}

type BotInfo struct {
	Owner         any     `json:"owner"`
	WorkspaceID   *string `json:"workspace_id"`
	WorkspaceName *string `json:"workspace_name"`
}

// Block is a block object. The type-specific payload stays JSON: Fields[Kind].
type Block struct {
	ID          string
	Kind        string
	HasChildren bool
	InTrash     bool
	// Fields holds every other key of the block object, including the `<type>` payload.
	Fields map[string]any
}

func (b *Block) UnmarshalJSON(data []byte) error {
	value, err := doc.Parse(data)
	if err != nil {
		return err
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return errors.New("invalid type: expected struct Block")
	}
	return b.fromMap(fields)
}

func (b *Block) fromMap(fields map[string]any) error {
	*b = Block{}
	identifier, ok := fields["id"].(string)
	if !ok {
		return errors.New("missing field `id`")
	}
	kind, ok := fields["type"].(string)
	if !ok {
		return errors.New("missing field `type`")
	}
	b.ID, b.Kind = identifier, kind
	for _, flag := range []struct {
		name string
		dst  *bool
	}{{"has_children", &b.HasChildren}, {"in_trash", &b.InTrash}} {
		if raw, present := fields[flag.name]; present {
			value, ok := raw.(bool)
			if !ok {
				return fmt.Errorf("invalid type for `%s`, expected a boolean", flag.name)
			}
			*flag.dst = value
		}
	}
	delete(fields, "id")
	delete(fields, "type")
	delete(fields, "has_children")
	delete(fields, "in_trash")
	b.Fields = fields
	return nil
}

// MarshalJSON writes the block flat.
func (b Block) MarshalJSON() ([]byte, error) {
	return doc.Marshal(b.toMap()), nil
}

func (b Block) toMap() map[string]any {
	out := make(map[string]any, len(b.Fields)+4)
	for key, value := range b.Fields {
		out[key] = value
	}
	out["id"] = b.ID
	out["type"] = b.Kind
	out["has_children"] = b.HasChildren
	out["in_trash"] = b.InTrash
	return out
}

// Data is the type-specific payload (block[block.type]), or nil when missing.
func (b *Block) Data() any {
	return b.Fields[b.Kind]
}

// Parent is the block's parent (`parent` key), when present and well-formed.
func (b *Block) Parent() *Parent {
	raw, ok := b.Fields["parent"]
	if !ok {
		return nil
	}
	var parent Parent
	if err := parent.UnmarshalJSON(doc.Marshal(raw)); err != nil {
		return nil
	}
	return &parent
}

// IsPageBoundary is true for child_page and child_database: their content is a separate page, so the block tree
// never descends into them.
func (b *Block) IsPageBoundary() bool {
	return b.Kind == "child_page" || b.Kind == "child_database"
}

// BlockNode is a block with its fetched children (`children` sits next to the block's own keys).
type BlockNode struct {
	Block    Block
	Children []BlockNode
}

func (n *BlockNode) UnmarshalJSON(data []byte) error {
	value, err := doc.Parse(data)
	if err != nil {
		return err
	}
	return n.fromValue(value)
}

func (n *BlockNode) fromValue(value any) error {
	fields, ok := value.(map[string]any)
	if !ok {
		return errors.New("invalid type: expected struct BlockNode")
	}
	*n = BlockNode{}
	if raw, present := fields["children"]; present {
		items, ok := raw.([]any)
		if !ok {
			return errors.New("invalid type for `children`, expected a sequence")
		}
		for _, item := range items {
			var child BlockNode
			if err := child.fromValue(item); err != nil {
				return err
			}
			n.Children = append(n.Children, child)
		}
		delete(fields, "children")
	}
	return n.Block.fromMap(fields)
}

func (n BlockNode) MarshalJSON() ([]byte, error) {
	out := n.Block.toMap()
	if len(n.Children) > 0 {
		children := make([]any, len(n.Children))
		for i, child := range n.Children {
			children[i] = child
		}
		// Encode children through their own MarshalJSON, then splice them back as values.
		raw, err := json.Marshal(children)
		if err != nil {
			return nil, err
		}
		parsed, err := doc.Parse(raw)
		if err != nil {
			return nil, err
		}
		out["children"] = parsed
	}
	return doc.Marshal(out), nil
}

// BlockTree is a page's content fetched recursively.
type BlockTree struct {
	Blocks []BlockNode
	// BlockCount is the number of blocks fetched (all levels).
	BlockCount int
	// Truncated is true when the depth or block cap stopped the fetch early.
	Truncated bool
}

// FileSource is where a Notion-hosted file was found.
type FileSource string

const (
	FileSourceImage FileSource = "image"
	FileSourceFile  FileSource = "file"
	FileSourcePdf   FileSource = "pdf"
	FileSourceVideo FileSource = "video"
	FileSourceAudio FileSource = "audio"
	FileSourceCover FileSource = "cover"
	FileSourceIcon  FileSource = "icon"
)

// NotionFileRef is a Notion-hosted file (`type: "file"`): the caller downloads it right after fetching (the
// signed URL expires after one hour) and resolves it for the converter by URL.
type NotionFileRef struct {
	Source FileSource `json:"source"`
	// OwnerID is the block (or page, for covers and icons) the file belongs to.
	OwnerID string `json:"owner_id"`
	// URL is the signed download URL (valid for about one hour).
	URL string `json:"url"`
	// Name is the display name from Notion (file blocks), when present.
	Name       *string `json:"name"`
	ExpiryTime *string `json:"expiry_time"`
}

// NormalizeID normalizes a Notion id (dashed or 32 hex chars, any case) to the dashed lowercase form.
func NormalizeID(raw string) (string, bool) {
	hex := strings.ReplaceAll(raw, "-", "")
	if len(hex) != 32 {
		return "", false
	}
	for _, c := range hex {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return "", false
		}
	}
	hex = strings.ToLower(hex)
	return hex[0:8] + "-" + hex[8:12] + "-" + hex[12:16] + "-" + hex[16:20] + "-" + hex[20:32], true
}

// PlainText concatenates the `plain_text` of a rich text array.
func PlainText(richText []any) string {
	var out strings.Builder
	for _, item := range richText {
		if object, ok := item.(map[string]any); ok {
			if text, ok := object["plain_text"].(string); ok {
				out.WriteString(text)
			}
		}
	}
	return out.String()
}

// SortedKeys lists a map's keys in sorted byte order.
func SortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// decodeStruct decodes a Notion object: numbers inside `any` fields keep their JSON
// text form, and the named fields are required.
func decodeStruct(data []byte, v any, required ...string) error {
	value, err := doc.Parse(data)
	if err != nil {
		return err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return errors.New("invalid type: expected a map")
	}
	for _, name := range required {
		if _, ok := object[name]; !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(doc.Marshal(object)))
	decoder.UseNumber()
	return decoder.Decode(v)
}

// DecodeValue decodes JSON text into v with UseNumber after putting numbers into their JSON text form.
func DecodeValue(data []byte, v any) error {
	value, err := doc.Parse(data)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(doc.Marshal(value)))
	decoder.UseNumber()
	return decoder.Decode(v)
}

// ---- helpers that the scan, database and import code share ----

// ConvertReport is what the conversion could not carry over. Merge the reports of all pages for the import
// summary. Go encodes the Skipped and Lossy map keys sorted.
type ConvertReport struct {
	// Skipped counts dropped blocks by type (table_of_contents, breadcrumb, unsupported:form, …).
	Skipped map[string]uint32 `json:"skipped"`
	// Lossy counts blocks or values converted with information loss, by kind (column_list, equation, …).
	Lossy map[string]uint32 `json:"lossy"`
	// UnresolvedPageLinks counts page links, mentions, child pages and relations to pages outside the import.
	UnresolvedPageLinks uint32 `json:"unresolved_page_links"`
	// MissingFiles counts Notion-hosted files the resolver had no upload for.
	MissingFiles uint32 `json:"missing_files"`
	// TruncatedBlocks counts top-level blocks cut because the page exceeded max_content_bytes.
	TruncatedBlocks uint32 `json:"truncated_blocks"`
}

// NewConvertReport is ConvertReport::default() with non-nil maps (they encode as {}).
func NewConvertReport() ConvertReport {
	return ConvertReport{Skipped: map[string]uint32{}, Lossy: map[string]uint32{}}
}

func (r *ConvertReport) UnmarshalJSON(data []byte) error {
	type plain ConvertReport
	out := plain(NewConvertReport())
	if err := decodeStruct(data, &out, "skipped", "lossy", "unresolved_page_links", "missing_files",
		"truncated_blocks"); err != nil {
		return err
	}
	if out.Skipped == nil || out.Lossy == nil {
		return errors.New("invalid type: null, expected a map")
	}
	*r = ConvertReport(out)
	return nil
}

func (r *ConvertReport) ensure() {
	if r.Skipped == nil {
		r.Skipped = map[string]uint32{}
	}
	if r.Lossy == nil {
		r.Lossy = map[string]uint32{}
	}
}

// Merge adds another page's report to this one.
func (r *ConvertReport) Merge(other *ConvertReport) {
	r.ensure()
	for key, count := range other.Skipped {
		r.Skipped[key] += count
	}
	for key, count := range other.Lossy {
		r.Lossy[key] += count
	}
	r.UnresolvedPageLinks += other.UnresolvedPageLinks
	r.MissingFiles += other.MissingFiles
	r.TruncatedBlocks += other.TruncatedBlocks
}

// IsClean is true when nothing was skipped, lost, unresolved, missing or cut.
func (r *ConvertReport) IsClean() bool {
	return len(r.Skipped) == 0 && len(r.Lossy) == 0 && r.UnresolvedPageLinks == 0 && r.MissingFiles == 0 &&
		r.TruncatedBlocks == 0
}

// StrAt is str_at: the string at a path of object keys, or false.
func StrAt(value any, path ...string) (string, bool) {
	current := value
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current, ok = object[key]
		if !ok {
			return "", false
		}
	}
	text, ok := current.(string)
	return text, ok
}

// PageTitle is the page title (plain text of the `title` property), or Untitled.
func PageTitle(page *NotionPage) string {
	title := ""
	for _, key := range SortedKeys(page.Properties) {
		value := page.Properties[key]
		if kind, ok := StrAt(value, "type"); ok && kind == "title" {
			if items, ok := value.(map[string]any)["title"].([]any); ok {
				title = PlainText(items)
			}
			break
		}
	}
	return nonEmptyTitle(title)
}

// DatabaseTitle is the database title, or Untitled.
func DatabaseTitle(database *NotionDatabase) string {
	return nonEmptyTitle(PlainText(database.Title))
}

// DataSourceTitle is the data source title, or Untitled.
func DataSourceTitle(dataSource *NotionDataSource) string {
	return nonEmptyTitle(PlainText(dataSource.Title))
}

// PageIcon is the page icon when it is an emoji; custom emojis, native icons and image icons are none.
func PageIcon(page *NotionPage) (string, bool) {
	return emojiIcon(page.Icon)
}

func emojiIcon(icon any) (string, bool) {
	if icon == nil {
		return "", false
	}
	emoji, ok := StrAt(icon, "emoji")
	if !ok {
		return "", false
	}
	if kind, ok := StrAt(icon, "type"); ok && kind != "emoji" {
		return "", false
	}
	if emoji == "" {
		return "", false
	}
	return emoji, true
}

func nonEmptyTitle(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return "Untitled"
	}
	return title
}

func notionURL(notionID string) string {
	return "https://www.notion.so/" + strings.ReplaceAll(notionID, "-", "")
}
