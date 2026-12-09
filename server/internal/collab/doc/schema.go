package doc

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"

	_ "embed"

	"github.com/google/uuid"
)

// schemaJSON is blocknote-schema.json: the web test collabParity.test.ts writes it, and the Go converter reads it.
//
//go:embed blocknote-schema.json
var schemaJSON []byte

// Fragment is the Y.Doc root BlockNote binds the editor to (`withCollaboration({ fragment })`).
const Fragment = "prosemirror"

// MaxBlockDepth is the deepest block nesting in DocToBlocks and the markdown import: deeper
// blocks become flat children of the block at this depth. Keeps the JSON (two levels per block)
// under the JSON recursion limit of 128 that the old server's reader had, and bounds every recursive walk over blocks.
const MaxBlockDepth = 50

// MaxXMLDepth is the deepest element nesting a live document may reach (two elements per block
// level).
const MaxXMLDepth = 256

// converterRevision: bump when the conversion code changes in a way that should rebuild stored
// documents; the schema table's content is hashed in as well (see ConverterVersion).
const converterRevision uint32 = 1

// SchemaTable is blocknote-schema.json, generated from the real editor schema by the web test
// collabParity.test.ts, never by hand.
type SchemaTable struct {
	Blocks map[string]BlockTable `json:"blocks"`
	// Inline holds the custom inline content types (`mention`, `math`), by type.
	Inline map[string]InlineTable `json:"inline"`
	Cell   CellTable              `json:"cell"`
	Styles map[string]string      `json:"styles"`
}

// BlockTable describes one block type.
type BlockTable struct {
	// Content is `inline`, `none`, `table` or `plain`.
	Content string      `json:"content"`
	Attrs   []AttrTable `json:"attrs"`
}

// InlineTable describes one custom inline content type.
type InlineTable struct {
	// Content is `none` (an atom such as a mention); other kinds are not used by the editor.
	Content string      `json:"content"`
	Attrs   []AttrTable `json:"attrs"`
}

// AttrTable describes one attribute of a block or inline node.
type AttrTable struct {
	Name    string  `json:"name"`
	Prop    bool    `json:"prop"`
	Missing Missing `json:"missing"`
}

// Missing is the value ProseMirror uses when the Y element has no such attribute.
type Missing struct {
	Undefined bool `json:"undefined"`
	// Value is a JSON value (nil for null).
	Value any `json:"-"`
}

// CellTable lists the table cell attributes and their defaults.
type CellTable struct {
	Attrs    []string       `json:"attrs"`
	Defaults map[string]any `json:"-"`
}

var schemaTable, converterVersion = loadSchema()

func loadSchema() (*SchemaTable, int64) {
	var table SchemaTable
	if err := json.Unmarshal(schemaJSON, &table); err != nil {
		panic("blocknote-schema.json: " + err.Error())
	}
	raw, err := Parse(schemaJSON)
	if err != nil {
		panic("blocknote-schema.json: " + err.Error())
	}
	// The JSON values (missing values, cell defaults) in this package's value form.
	fill := func(attrs []AttrTable, raw any) {
		rawAttrs, _ := getArray(raw, "attrs")
		for i := range attrs {
			attrs[i].Missing.Value = get(get(rawAttrs[i], "missing"), "value")
		}
	}
	for name, block := range table.Blocks {
		fill(block.Attrs, get(get(raw, "blocks"), name))
	}
	for name, inline := range table.Inline {
		fill(inline.Attrs, get(get(raw, "inline"), name))
	}
	table.Cell.Defaults, _ = getObject(get(raw, "cell"), "defaults")

	// SHA-256 of the revision (big endian) and the schema as compact JSON with sorted keys.
	hasher := sha256.New()
	var revision [4]byte
	binary.BigEndian.PutUint32(revision[:], converterRevision)
	hasher.Write(revision[:])
	hasher.Write(Marshal(raw))
	digest := hasher.Sum(nil)
	version := int64(binary.BigEndian.Uint64(digest[:8]) & math.MaxInt64)
	return &table, version
}

// Schema is the editor schema the converter follows.
func Schema() *SchemaTable { return schemaTable }

// ConverterVersion identifies the converter + schema that built a stored document; a stored
// document with another version is rebuilt from `pages.content_json` when its room loads.
func ConverterVersion() int64 { return converterVersion }

// newBlockID is a fresh block id (a UUID v7).
func newBlockID() string { return uuid.Must(uuid.NewV7()).String() }

// Member is a workspace member for mentions in imported markdown.
type Member struct {
	ID   string
	Name string
}

// DocKind is what a collaborative document belongs to.
type DocKind string

const (
	DocKindPage DocKind = "page"
	DocKindTask DocKind = "task"
)

// LinkPolicy is the content policy of one document: a task keeps only its own attachment URLs
// and has no `page` blocks; a page keeps page files (any page).
type LinkPolicy struct {
	Kind        DocKind
	WorkspaceID string
	DocID       string
}
