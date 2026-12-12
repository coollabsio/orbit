package orbitimport

// Safe reading of a stored export archive. Nothing is extracted to disk: entries are
// listed once with the same checks as an Obsidian vault (no `..`, absolute paths, symlinks, encrypted entries, too
// many entries, or a suspicious compression ratio), and each file is read into memory on demand, its real size
// checked against the header.

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/obsidian"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	// maxEntries is the entries one archive may hold: every task, page (two files each), conversation and blob.
	maxEntries = 1_000_000
	// maxJSONBytes is the largest JSON entry read into memory.
	maxJSONBytes = 64 * 1024 * 1024
	// ratioFloor: entries smaller than this are not checked for their compression ratio.
	ratioFloor = 1024 * 1024
	maxRatio   = 100
)

// archiveErrorKind is the variant of ArchiveError.
type archiveErrorKind int

const (
	errNotZip archiveErrorKind = iota
	errTooManyEntries
	errUnsafePath
	errEncrypted
	errBomb
	errMissing
	errUnsupported
	errRead
	errEntryTooLarge
)

// ArchiveError is why an archive or one of its entries could not be read; Error is its message.
type ArchiveError struct {
	kind    archiveErrorKind
	message string
}

func (e *ArchiveError) Error() string { return e.message }

func notZip() *ArchiveError { return &ArchiveError{errNotZip, "The file is not a valid zip archive."} }
func unsafePath(raw string) *ArchiveError {
	return &ArchiveError{errUnsafePath, "The archive contains an unsafe path: " + firstChars(raw, 200)}
}
func encrypted() *ArchiveError {
	return &ArchiveError{errEncrypted, "The archive is password protected."}
}
func bomb(name string) *ArchiveError {
	return &ArchiveError{errBomb, "The archive looks like a zip bomb: " + firstChars(name, 200) + " expands too much."}
}
func unsupported() *ArchiveError {
	return &ArchiveError{errUnsupported, "The archive is not an Orbit workspace export this server can import."}
}
func readError(message string) *ArchiveError {
	return &ArchiveError{errRead, "The archive could not be read: " + message}
}

func firstChars(value string, n int) string {
	count := 0
	for index := range value {
		if count == n {
			return value[:index]
		}
		count++
	}
	return value
}

// normalize is a zip entry name as /-separated components, or why it is refused.
func normalize(raw string) (string, error) {
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) || strings.ContainsRune(raw, 0) {
		return "", unsafePath(raw)
	}
	var parts []string
	for _, part := range strings.FieldsFunc(raw, func(c rune) bool { return c == '/' || c == '\\' }) {
		switch {
		case part == ".":
		case part == "..":
			return "", unsafePath(raw)
		case len(parts) == 0 && len(part) == 2 && strings.HasSuffix(part, ":"):
			return "", unsafePath(raw)
		default:
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "/"), nil
}

type archiveEntry struct {
	file *zip.File
	size uint64
}

// Archive is an export archive opened for one job attempt. Close it when the attempt ends.
type Archive struct {
	reader  *os.File
	zip     *zip.Reader
	entries map[string]archiveEntry
	file    *obsidian.LocalArchive
}

// OpenArchive lists and checks every entry. It takes over file: Close closes both.
func OpenArchive(file *obsidian.LocalArchive) (*Archive, error) {
	reader, err := os.Open(file.Path)
	if err != nil {
		file.Close()
		return nil, readError(err.Error())
	}
	archive, err := openReader(reader, file)
	if err != nil {
		reader.Close()
		file.Close()
		return nil, err
	}
	return archive, nil
}

func openReader(reader *os.File, file *obsidian.LocalArchive) (*Archive, error) {
	info, err := reader.Stat()
	if err != nil {
		return nil, readError(err.Error())
	}
	z, err := zip.NewReader(reader, info.Size())
	// ErrInsecurePath only reports names that the checks below refuse themselves.
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) {
			return nil, notZip()
		}
		return nil, readError(err.Error())
	}
	if len(z.File) > maxEntries {
		return nil, &ArchiveError{errTooManyEntries, fmt.Sprintf("The archive has more than %d entries.", maxEntries)}
	}
	entries := make(map[string]archiveEntry, len(z.File))
	for _, entry := range z.File {
		if !utf8.ValidString(entry.Name) {
			return nil, &ArchiveError{errUnsafePath, "The archive contains an unsafe path: (invalid name)"}
		}
		path, err := normalize(entry.Name)
		if err != nil {
			return nil, err
		}
		if entry.Mode()&fs.ModeSymlink != 0 {
			return nil, unsafePath(entry.Name)
		}
		if entry.Flags&0x1 != 0 {
			return nil, encrypted()
		}
		if strings.HasSuffix(entry.Name, "/") || strings.HasSuffix(entry.Name, `\`) || path == "" {
			continue
		}
		size := entry.UncompressedSize64
		if size > ratioFloor && size/max(entry.CompressedSize64, 1) > maxRatio {
			return nil, bomb(entry.Name)
		}
		entries[path] = archiveEntry{file: entry, size: size}
	}
	if _, ok := entries["manifest.json"]; !ok {
		return nil, unsupported()
	}
	return &Archive{reader: reader, zip: z, entries: entries, file: file}, nil
}

// Close closes the file and deletes a downloaded copy.
func (a *Archive) Close() {
	if a == nil {
		return
	}
	a.reader.Close()
	a.file.Close()
}

// Size is the entry's declared size, false when the archive has no such entry.
func (a *Archive) Size(path string) (uint64, bool) {
	entry, ok := a.entries[path]
	return entry.size, ok
}

// Paths are the entries under prefix whose name ends with suffix, sorted.
func (a *Archive) Paths(prefix, suffix string) []string {
	var paths []string
	for path := range a.entries {
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, suffix) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths
}

// Read reads one entry, refusing more bytes than its header declared or than limit.
func (a *Archive) Read(path string, limit uint64) ([]byte, error) {
	entry, ok := a.entries[path]
	if !ok {
		return nil, readError(path + " is not in the archive")
	}
	if entry.size > limit {
		return nil, &ArchiveError{errEntryTooLarge, fmt.Sprintf("%s is larger than %d bytes.", path, limit)}
	}
	reader, err := entry.file.Open()
	if err != nil {
		if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) {
			return nil, notZip()
		}
		return nil, readError(err.Error())
	}
	defer reader.Close()
	bytes, err := io.ReadAll(io.LimitReader(reader, int64(min(entry.size, uint64(1)<<62))+1))
	// Go's reader refuses more bytes than the header declared with ErrFormat, and the code reports it as a bomb.
	if uint64(len(bytes)) > entry.size || err != nil && uint64(len(bytes)) == entry.size && errors.Is(err, zip.ErrFormat) {
		return nil, bomb(path)
	}
	if err != nil {
		return nil, readError(err.Error())
	}
	return bytes, nil
}

// ReadJSON parses a JSON entry.
func (a *Archive) ReadJSON(path string, dst any) error {
	data, err := a.Read(path, maxJSONBytes)
	if err != nil {
		return err
	}
	if err := decodeRecord(data, dst); err != nil {
		return readError(path + ": " + err.Error())
	}
	return nil
}

// Manifest is the manifest, checked to be a format and version this server imports.
func (a *Archive) Manifest() (Manifest, error) {
	var manifest Manifest
	if err := a.ReadJSON("manifest.json", &manifest); err != nil {
		return Manifest{}, unsupported()
	}
	if !validMode(manifest.Mode) || manifest.Format != Format || manifest.Version != Version {
		return Manifest{}, unsupported()
	}
	if _, err := id.Parse(manifest.WorkspaceID); err != nil {
		return Manifest{}, unsupported()
	}
	return manifest, nil
}

// Workspace is workspace.json.
func (a *Archive) Workspace() (Workspace, error) {
	if _, ok := a.Size("workspace.json"); !ok {
		return Workspace{}, &ArchiveError{errMissing, "The archive has no workspace.json."}
	}
	var workspace Workspace
	err := a.ReadJSON("workspace.json", &workspace)
	return workspace, err
}

// Extract copies one entry to the file destination without holding it in memory, refusing more bytes than its
// header declared or than limit. The file is removed on an error.
func (a *Archive) Extract(path, destination string, limit uint64) (uint64, error) {
	entry, ok := a.entries[path]
	if !ok {
		return 0, readError(path + " is not in the archive")
	}
	if entry.size > limit {
		return 0, &ArchiveError{errEntryTooLarge, fmt.Sprintf("%s is larger than %d bytes.", path, limit)}
	}
	copied, err := a.extract(path, entry, destination)
	if err != nil {
		_ = os.Remove(destination)
	}
	return copied, err
}

func (a *Archive) extract(path string, entry archiveEntry, destination string) (uint64, error) {
	reader, err := entry.file.Open()
	if err != nil {
		if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) {
			return 0, notZip()
		}
		return 0, readError(err.Error())
	}
	defer reader.Close()
	file, err := os.Create(destination)
	if err != nil {
		return 0, readError(err.Error())
	}
	written, err := io.Copy(file, io.LimitReader(reader, int64(min(entry.size, uint64(1)<<62))+1))
	closeErr := file.Close()
	copied := uint64(written)
	// Go's reader refuses more bytes than the header declared with ErrFormat, and the code reports it as a bomb.
	if copied > entry.size || err != nil && copied == entry.size && errors.Is(err, zip.ErrFormat) {
		return 0, bomb(path)
	}
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, readError(err.Error())
	}
	return copied, nil
}

// isSkippableArchiveError is whether err is an archive error (too large, unreadable) that leaves one file out
// instead of failing the import.
func isSkippableArchiveError(err error) bool {
	var archiveErr *ArchiveError
	return errors.As(err, &archiveErr) && (archiveErr.kind == errEntryTooLarge || archiveErr.kind == errRead)
}
