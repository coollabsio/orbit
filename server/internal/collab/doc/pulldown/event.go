// Package pulldown is a port of the parts of pulldown-cmark 0.13.6 that Orbit's markdown import
// uses: CommonMark with tables, strikethrough, task lists, wikilinks and YAML metadata blocks,
// read as the same event stream with the same byte ranges as `Parser::into_offset_iter`.
package pulldown

// Options are the pulldown-cmark extensions this port supports.
type Options uint32

const (
	EnableTables Options = 1 << iota
	EnableStrikethrough
	EnableTasklists
	EnableWikilinks
	EnableYAMLStyleMetadataBlocks
)

// EventKind is the variant of a pulldown-cmark `Event`.
type EventKind uint8

const (
	EventStart EventKind = iota
	EventEnd
	EventText
	EventCode
	EventHTML
	EventInlineHTML
	EventSoftBreak
	EventHardBreak
	EventRule
	EventTaskListMarker
)

// TagKind is the variant of a pulldown-cmark `Tag` / `TagEnd`.
type TagKind uint8

const (
	TagParagraph TagKind = iota
	TagHeading
	TagBlockQuote
	TagCodeBlock
	TagHTMLBlock
	TagList
	TagItem
	TagTable
	TagTableHead
	TagTableRow
	TagTableCell
	TagEmphasis
	TagStrong
	TagStrikethrough
	TagLink
	TagImage
	TagMetadataBlock
)

// LinkType is pulldown-cmark's `LinkType`.
type LinkType uint8

const (
	LinkInline LinkType = iota
	LinkReference
	LinkReferenceUnknown
	LinkCollapsed
	LinkCollapsedUnknown
	LinkShortcut
	LinkShortcutUnknown
	LinkAutolink
	LinkEmail
	LinkWikiLink
)

// Alignment is the alignment of a table column.
type Alignment uint8

const (
	AlignNone Alignment = iota
	AlignLeft
	AlignCenter
	AlignRight
)

// Tag is a pulldown-cmark `Tag` (on a Start event) or `TagEnd` (on an End event, where only
// Kind, Level and Ordered are set).
type Tag struct {
	Kind TagKind
	// Level is a heading's level, 1 to 6.
	Level int
	// Fenced and Info describe a code block (`CodeBlockKind::Fenced(info)`).
	Fenced bool
	Info   string
	// Ordered and Start describe a list: `List(Some(start))` when Ordered.
	Ordered bool
	Start   uint64
	// Link and image fields. HasPothole is set for `[[target|text]]` wikilinks.
	LinkType   LinkType
	HasPothole bool
	DestURL    string
	Title      string
	ID         string
	// Alignments of a table's columns.
	Alignments []Alignment
}

// Event is a pulldown-cmark `Event`.
type Event struct {
	Kind EventKind
	// Tag is set on Start and End events.
	Tag Tag
	// Text is the text of a Text, Code, HTML or InlineHTML event.
	Text string
	// Checked is the state of a TaskListMarker.
	Checked bool
}

// Range is the byte range of an event in the input (`Range<usize>`).
type Range struct {
	Start, End int
}
