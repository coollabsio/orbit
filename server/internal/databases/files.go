package databases

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// Files properties. A value lists files of the row page itself: clients upload through the page file
// route of the row, then write [{file_id, name}]. A write must name files of the same row, and takes each name
// from its page_files row. A copy of a row points its value at the copied files.

// MaxFiles is the most files in one cell.
const MaxFiles = 20
const maxFileNameChars = 255

// FileRef is a file of a files value: a page_files row of the row page (DatabaseFileRef).
type FileRef struct {
	FileID id.ID  `json:"file_id"`
	Name   string `json:"name"`
}

func (f *FileRef) UnmarshalJSON(data []byte) error {
	type plain FileRef
	var value plain
	if err := httpx.DecodeStrict(data, &value); err != nil {
		return err
	}
	*f = FileRef(value)
	return nil
}

// FileCopies maps (original page, original file) → (copy page, copy file), as a page duplicate records it.
type FileCopies map[[2]id.ID][2]id.ID

// PageFileURL is the same-origin download path of a page file.
func PageFileURL(workspaceID, pageID, fileID id.ID) string {
	return fmt.Sprintf("/api/v1/workspaces/%s/pages/%s/files/%s", workspaceID, pageID, fileID)
}

// decodeAs re-encodes a decoded JSON value and decodes it into dst (like JSON decoding).
func decodeAs(raw any, dst any) error {
	text, err := jsonx.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(text, dst)
}

func parseFiles(raw any) (*CellValue, error) {
	var list []FileRef
	if _, ok := raw.([]any); !ok {
		return nil, errInvalidValue
	}
	if err := decodeAs(raw, &list); err != nil {
		return nil, errInvalidValue
	}
	if len(list) > MaxFiles {
		return nil, errInvalidValue
	}
	seen := map[id.ID]bool{}
	for _, file := range list {
		if seen[file.FileID] || file.Name == "" || utf8.RuneCountInString(file.Name) > maxFileNameChars {
			return nil, errInvalidValue
		}
		seen[file.FileID] = true
	}
	if len(list) == 0 {
		return nil, nil
	}
	return &CellValue{Kind: CellFiles, Files: list}, nil
}

// PropertyValue is a property id with an optional value (nil clears).
type PropertyValue struct {
	PropertyID id.ID
	Value      *CellValue
}

// checkPageFiles checks that every files value names files of pageID, and sets each name to the stored one.
func checkPageFiles(ctx context.Context, tx *sql.Tx, workspaceID, pageID id.ID, values []PropertyValue) error {
	if !slices.ContainsFunc(values, func(v PropertyValue) bool { return v.Value != nil && v.Value.Kind == CellFiles }) {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT id, file_name FROM page_files WHERE page_id = $1 AND workspace_id = $2",
		pageID, workspaceID)
	if err != nil {
		return err
	}
	stored := map[string]string{}
	for rows.Next() {
		var fileID, name string
		if err := rows.Scan(&fileID, &name); err != nil {
			rows.Close()
			return err
		}
		stored[fileID] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, value := range values {
		if value.Value == nil || value.Value.Kind != CellFiles {
			continue
		}
		for i := range value.Value.Files {
			name, ok := stored[value.Value.Files[i].FileID.String()]
			if !ok {
				return fieldError("values." + value.PropertyID.String())
			}
			value.Value.Files[i].Name = name
		}
	}
	return nil
}

// remapFileValues points the files values of a copy of source at the copied files; a file that was not copied
// leaves the value.
func remapFileValues(values []PropertyValue, source id.ID, copies FileCopies) {
	for i := range values {
		if value := values[i].Value; value != nil && value.Kind == CellFiles {
			value.Files = remapFiles(value.Files, source, copies)
			if len(value.Files) == 0 {
				values[i].Value = nil
			}
		}
	}
}

// remapStored is remapFileValues for a stored value_json of source, whatever its property type: only a files
// value has objects with a file_id. ok false: the value is now empty.
func remapStored(valueJSON string, source id.ID, copies FileCopies) (string, bool) {
	var list []FileRef
	if err := json.Unmarshal([]byte(valueJSON), &list); err != nil {
		return valueJSON, true
	}
	list = remapFiles(list, source, copies)
	if len(list) == 0 {
		return "", false
	}
	text, err := jsonx.Marshal(list)
	if err != nil {
		return valueJSON, true
	}
	return string(text), true
}

// remapPage is remapStored for every stored value of pageID, a copy of source.
func remapPage(ctx context.Context, tx *sql.Tx, pageID, source id.ID, copies FileCopies) error {
	rows, err := tx.QueryContext(ctx, "SELECT property_id, value_json FROM page_property_values WHERE page_id = $1",
		pageID)
	if err != nil {
		return err
	}
	type stored struct{ propertyID, valueJSON string }
	var list []stored
	for rows.Next() {
		var item stored
		if err := rows.Scan(&item.propertyID, &item.valueJSON); err != nil {
			rows.Close()
			return err
		}
		list = append(list, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range list {
		remapped, ok := remapStored(item.valueJSON, source, copies)
		switch {
		case ok && remapped == item.valueJSON:
		case ok:
			var files []FileRef
			if err := json.Unmarshal([]byte(remapped), &files); err != nil {
				return err
			}
			propertyID, err := parseID(item.propertyID)
			if err != nil {
				return err
			}
			value := CellValue{Kind: CellFiles, Files: files}
			if err := updateValue(ctx, tx, pageID.String(), propertyID, value); err != nil {
				return err
			}
		default:
			if _, err := tx.ExecContext(ctx, "DELETE FROM page_property_values WHERE page_id = $1 AND property_id = $2",
				pageID, item.propertyID); err != nil {
				return err
			}
		}
	}
	return nil
}

func remapFiles(list []FileRef, source id.ID, copies FileCopies) []FileRef {
	out := list[:0]
	for _, file := range list {
		if copy, ok := copies[[2]id.ID{source, file.FileID}]; ok {
			file.FileID = copy[1]
			out = append(out, file)
		}
	}
	return out
}

// FirstImageURL is the download URL of the first image (by detected type) in a row's files value, for card
// covers (the gallery view). "" without an image.
func FirstImageURL(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, workspaceID, rowID id.ID, value CellValue) (string, error) {
	if value.Kind != CellFiles {
		return "", nil
	}
	rows, err := q.QueryContext(ctx, "SELECT id, mime_type FROM page_files WHERE page_id = $1 AND workspace_id = $2",
		rowID, workspaceID)
	if err != nil {
		return "", err
	}
	images := map[string]bool{}
	for rows.Next() {
		var fileID, mime string
		if err := rows.Scan(&fileID, &mime); err != nil {
			rows.Close()
			return "", err
		}
		if slices.Contains(files.InlineImageTypes[:], mime) {
			images[fileID] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	for _, file := range value.Files {
		if images[file.FileID.String()] {
			return PageFileURL(workspaceID, rowID, file.FileID), nil
		}
	}
	return "", nil
}
