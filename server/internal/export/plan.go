// Package export makes a page export: Markdown files in a ZIP
// archive.
//
// Layout (Notion-like): the root page is <Title>.md; a page's sub-pages live in the folder <Title>/ next to it
// and its files in <Title>/assets/. Names are sanitized, capped and unique per folder (ignoring case). Links
// between exported pages are relative; links to other pages and page files become absolute app URLs; external
// links stay. The Markdown of a page body is collab/doc's BlocksToMarkdown.
package export

import (
	"errors"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Limits are the export size limits (ExportLimits).
type Limits struct {
	MaxPages int
	// Uncompressed bytes (Markdown plus files).
	MaxBytes uint64
}

// DefaultLimits is 500 pages and 200 MiB.
var DefaultLimits = Limits{MaxPages: 500, MaxBytes: 200 * 1024 * 1024}

// Page is a page to export (ExportPage).
type Page struct {
	ID       id.ID
	ParentID *id.ID
	Title    string
	Icon     *string
	CoverURL *string
	Content  []any
}

// File is a file attached to an exported page (ExportFile).
type File struct {
	PageID, ID id.ID
	// The stored bytes; files with the same content share one blob.
	BlobID    id.ID
	FileName  string
	MimeType  string
	SizeBytes uint64
	// Where the bytes are in the blob store.
	StorageKey string
}

// FileKey is a file of a page.
type FileKey struct{ PageID, FileID id.ID }

// Database is what an export shows of a database; the databases package implements it.
type Database interface {
	// Table is the rows as a Markdown table under the database's own first view (link nil) or the first view
	// of the linked view block link; false when there is no such view. rowLink is the destination of a row's
	// page (markdown_table).
	Table(link *id.ID, members map[id.ID]string, rowLink func(id.ID) string) (string, bool)
	// PropertyList is a row's values as a Markdown list (property_list); false when row is not one of its rows.
	PropertyList(row id.ID, members map[id.ID]string) (string, bool)
	// CSV is every property of every row as CSV text (database_csv).
	CSV(members map[id.ID]string) string
}

// Source is everything an export needs, read at one point in time (ExportSource).
type Source struct {
	// The root first, then its sub-pages depth-first in tree order.
	Pages []Page
	// Title of every live page the caller can see in the workspace.
	Titles map[id.ID]string
	// Files of the exported pages.
	Files map[FileKey]File
	// Current display names of the workspace's members (for @mentions).
	Members map[id.ID]string
	// Archive folder of a root page (path segments); a root without one goes to the archive root.
	RootDirs map[id.ID][]string
	// The exported database pages and the databases of exported database blocks.
	Databases map[id.ID]Database
}

var (
	// ErrNotFound: missing, trashed, another member's private page, or not a member of the workspace.
	ErrNotFound = errors.New("page was not found")
	ErrCorrupt  = errors.New("stored page data is invalid")
)

// TooManyPagesError: the export has more than Limit pages.
type TooManyPagesError struct{ Limit int }

func (e *TooManyPagesError) Error() string {
	return fmt.Sprintf("the export has more than %d pages", e.Limit)
}

// TooLargeError: the export is larger than Limit bytes.
type TooLargeError struct{ Limit uint64 }

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("the export is larger than %d bytes", e.Limit)
}

// IOError: page export storage failed.
type IOError struct{ Err error }

func (e *IOError) Error() string { return "page export storage failed: " + e.Err.Error() }
func (e *IOError) Unwrap() error { return e.Err }

// Entry is one file in the archive: a text file (a page's Markdown or a database's CSV) or an asset.
type Entry struct {
	Path string
	// Text of a Markdown or CSV entry.
	Text string
	// The page of a Markdown entry; zero for a CSV or an asset.
	Page id.ID
	// An asset: the file of a page.
	Asset     *FileKey
	SizeBytes uint64
	Compress  bool
}

// Plan is the archive to write: its entries in order and the download name (without .zip).
type Plan struct {
	Name    string
	Entries []Entry
}

type plannedPage struct {
	// Folder of the .md file.
	dir []string
	// File-name stem; also the name of the folder with its sub-pages and assets.
	stem string
}

func (p plannedPage) mdPath() []string { return append(append([]string{}, p.dir...), p.stem+".md") }
func (p plannedPage) ownDir() []string { return append(append([]string{}, p.dir...), p.stem) }

type assets struct {
	paths map[FileKey][]string
	// Names used in each page's assets folder.
	names map[id.ID]*NameSet
	order []FileKey
}

type resolver struct {
	workspaceID id.ID
	origin      string
	source      *Source
	planned     map[id.ID]plannedPage
	assets      *assets
	// Folder of the page being converted.
	fromDir []string
}

func (r *resolver) absolute(path string) string { return r.origin + path }

func (r *resolver) rowLink(row id.ID) string {
	if page, ok := r.planned[row]; ok {
		return RelativeLink(r.fromDir, page.mdPath())
	}
	return r.absolute("/docs/" + row.String())
}

func (r *resolver) asset(file File) []string {
	key := FileKey{file.PageID, file.ID}
	if path, ok := r.assets.paths[key]; ok {
		return path
	}
	stem, extension := SplitFileName(file.FileName)
	names, ok := r.assets.names[file.PageID]
	if !ok {
		names = NewNameSet()
		r.assets.names[file.PageID] = names
	}
	name := names.Claim(stem, extension)
	path := append(r.planned[file.PageID].ownDir(), AssetsDir, WithExtension(name, extension))
	r.assets.paths[key] = path
	r.assets.order = append(r.assets.order, key)
	return path
}

func (r *resolver) MemberName(userID string) (string, bool) {
	parsed, err := id.Parse(userID)
	if err != nil {
		return "", false
	}
	name, ok := r.source.Members[parsed]
	return name, ok
}

func (r *resolver) Page(pageID string) (doc.PageLink, bool) {
	parsed, err := id.Parse(pageID)
	if err != nil {
		return doc.PageLink{}, false
	}
	title, ok := r.source.Titles[parsed]
	if !ok {
		return doc.PageLink{}, false
	}
	href := r.absolute("/docs/" + parsed.String())
	if page, ok := r.planned[parsed]; ok {
		href = RelativeLink(r.fromDir, page.mdPath())
	}
	return doc.PageLink{Title: title, Href: href}, true
}

func (r *resolver) DatabaseTable(databaseID, linkID string) (string, bool) {
	parsed, err := id.Parse(databaseID)
	if err != nil {
		return "", false
	}
	database, ok := r.source.Databases[parsed]
	if !ok {
		return "", false
	}
	var link *id.ID
	if parsedLink, err := id.Parse(linkID); err == nil {
		link = &parsedLink
	}
	return database.Table(link, r.source.Members, r.rowLink)
}

func (r *resolver) URL(url string) string {
	if workspaceID, pageID, fileID, ok := pagefiles.ParseURL(url); ok {
		if workspaceID == r.workspaceID {
			if _, planned := r.planned[pageID]; planned {
				if file, ok := r.source.Files[FileKey{pageID, fileID}]; ok {
					return RelativeLink(r.fromDir, r.asset(file))
				}
			}
		}
		return r.absolute(url)
	}
	if rest, ok := strings.CutPrefix(url, "/docs/"); ok {
		if index := strings.IndexAny(rest, "#?"); index >= 0 {
			rest = rest[:index]
		}
		if parsed, err := id.Parse(rest); err == nil {
			if page, ok := r.planned[parsed]; ok {
				return RelativeLink(r.fromDir, page.mdPath())
			}
		}
		return r.absolute(url)
	}
	if strings.HasPrefix(url, "/") && !strings.HasPrefix(url, "//") {
		return r.absolute(url)
	}
	return url
}

// compressedType: media types that are already compressed are stored as they are.
func compressedType(mimeType string) bool {
	switch mimeType {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "application/pdf", "application/zip":
		return true
	}
	return strings.HasPrefix(mimeType, "video/") || strings.HasPrefix(mimeType, "audio/")
}

// yamlString is a YAML double-quoted scalar (JSON string syntax is valid YAML).
func yamlString(text string) string { return string(doc.Marshal(text)) }

// MakePlan lays out the archive and converts every page (plan). origin is the app's public origin (no trailing
// slash) for links that leave the export.
func MakePlan(source *Source, workspaceID id.ID, origin string, exportedAt timestamp.Millis, limits Limits) (Plan,
	error) {
	origin = strings.TrimRight(origin, "/")
	if len(source.Pages) == 0 {
		return Plan{}, ErrNotFound
	}
	root := source.Pages[0]
	planned := map[id.ID]plannedPage{}
	// Names per folder, keyed by the folder's path.
	folders := map[string]*NameSet{}
	for _, page := range source.Pages {
		// A page whose parent is not exported (before it in Pages) is a root.
		var dir []string
		parent, hasParent := plannedPage{}, false
		if page.ParentID != nil {
			parent, hasParent = planned[*page.ParentID]
		}
		if hasParent {
			dir = parent.ownDir()
		} else {
			dir = append([]string{}, source.RootDirs[page.ID]...)
		}
		key := strings.Join(dir, "\x00")
		names, ok := folders[key]
		if !ok {
			if hasParent {
				names = NewNameSet(AssetsDir)
			} else {
				names = NewNameSet()
			}
			folders[key] = names
		}
		// A database also writes <stem>.csv.
		extensions := []string{"md", ""}
		if _, isDatabase := source.Databases[page.ID]; isDatabase {
			extensions = []string{"md", "csv", ""}
		}
		stem := names.Claim(SanitizeSegment(page.Title, StemMaxChars, "Untitled"), extensions...)
		planned[page.ID] = plannedPage{dir: dir, stem: stem}
	}

	files := &assets{paths: map[FileKey][]string{}, names: map[id.ID]*NameSet{}}
	entries := make([]Entry, 0, len(source.Pages))
	var total uint64
	for _, page := range source.Pages {
		layout := planned[page.ID]
		r := &resolver{workspaceID: workspaceID, origin: origin, source: source, planned: planned, assets: files,
			fromDir: layout.dir}
		title := strings.TrimSpace(page.Title)
		if title == "" {
			title = "Untitled"
		}
		var text strings.Builder
		text.WriteString("---\ntitle: " + yamlString(title) + "\n")
		if page.Icon != nil && strings.TrimSpace(*page.Icon) != "" {
			text.WriteString("icon: " + yamlString(*page.Icon) + "\n")
		}
		text.WriteString("exported_at: " + yamlString(exportedAt.String()) + "\n---\n\n")
		text.WriteString("# " + doc.EscapeLabel(title) + "\n")
		if page.CoverURL != nil && *page.CoverURL != "" {
			text.WriteString("\n![Cover](" + doc.LinkDestination(r.URL(*page.CoverURL)) + ")\n")
		}
		if page.ParentID != nil {
			if database, ok := source.Databases[*page.ParentID]; ok {
				if list, isRow := database.PropertyList(page.ID, source.Members); isRow && list != "" {
					text.WriteString("\n" + list + "\n")
				}
			}
		}
		if body := doc.BlocksToMarkdown(page.Content, r); body != "" {
			text.WriteString("\n" + body)
		}
		var csvEntry *Entry
		if database, ok := source.Databases[page.ID]; ok {
			if table, hasView := database.Table(nil, source.Members, r.rowLink); hasView && table != "" {
				text.WriteString("\n" + table + "\n")
			}
			csv := database.CSV(source.Members)
			total += uint64(len(csv))
			path := append(append([]string{}, layout.dir...), layout.stem+".csv")
			csvEntry = &Entry{Path: strings.Join(path, "/"), Text: csv, Compress: true}
		}
		total += uint64(text.Len())
		entries = append(entries, Entry{Path: strings.Join(layout.mdPath(), "/"), Text: text.String(),
			Page: page.ID, Compress: true})
		if csvEntry != nil {
			entries = append(entries, *csvEntry)
		}
	}
	for _, key := range files.order {
		file := source.Files[key]
		total += file.SizeBytes
		asset := key
		entries = append(entries, Entry{Path: strings.Join(files.paths[key], "/"), Asset: &asset,
			SizeBytes: file.SizeBytes, Compress: !compressedType(file.MimeType)})
	}
	if total > limits.MaxBytes {
		return Plan{}, &TooLargeError{Limit: limits.MaxBytes}
	}
	return Plan{Name: planned[root.ID].stem, Entries: entries}, nil
}
