package obsidian

// Safe reading of an uploaded vault zip. Nothing is extracted to disk: entries are listed from
// the archive, their names normalized, and files read into memory one at a time with their real size checked
// against the limits (a zip header can lie about it).
//
// A path with `..`, an absolute path, a symbolic link, an encrypted entry, too many entries, too many bytes in
// total or a suspicious compression ratio fails the whole archive with a message for the member. Obsidian's own
// folders (.obsidian/, .trash/), __MACOSX/, dotfiles, canvases and CSV files are skipped and counted, as are
// files over the per-file limit and case-insensitive duplicates.

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// VaultLimits are the limits for one archive.
type VaultLimits struct {
	MaxEntries    int
	MaxTotalBytes uint64
	// MaxFileBytes: larger files are skipped (and counted).
	MaxFileBytes uint64
	// MaxRatio: an entry that expands more than this many times (and to more than 1 MiB) is refused.
	MaxRatio uint64
}

func NewVaultLimits(maxFileBytes uint64) VaultLimits {
	return VaultLimits{MaxEntries: 10_000, MaxTotalBytes: 1024 * 1024 * 1024, MaxFileBytes: maxFileBytes,
		MaxRatio: 100}
}

// ratioFloor: entries smaller than this are not checked for their compression ratio (tiny text files compress
// very well).
const ratioFloor = 1024 * 1024

// VaultError is why an archive cannot be imported. The message is shown to the member as is.
type VaultError struct{ message string }

func (e *VaultError) Error() string { return e.message }

func vaultError(format string, args ...any) *VaultError {
	return &VaultError{message: fmt.Sprintf(format, args...)}
}

var (
	errNotZip    = &VaultError{"The file is not a valid zip archive."}
	errEncrypted = &VaultError{"The archive is password protected."}
	errEmpty     = &VaultError{"The archive has no Markdown notes."}
)

func errTooManyEntries(max int) *VaultError {
	return vaultError("The archive has more than %d entries.", max)
}
func errUnsafePath(path string) *VaultError {
	return vaultError("The archive contains an unsafe path: %s", path)
}
func errSymlink(path string) *VaultError {
	return vaultError("The archive contains a symbolic link: %s", path)
}
func errTooLarge(mb uint64) *VaultError {
	return vaultError("The archive unpacks to more than %d MB.", mb)
}
func errBomb(path string) *VaultError {
	return vaultError("The archive looks like a zip bomb: %s expands too much.", path)
}
func errRead(err error) *VaultError { return vaultError("The archive could not be read: %s", err) }

// ObsidianSkippedFiles are the files the scan skipped, by reason.
type ObsidianSkippedFiles struct {
	// System: .obsidian/, .trash/, __MACOSX/ and dotfiles.
	System uint32 `json:"system"`
	// Canvas: Obsidian canvases (.canvas).
	Canvas uint32 `json:"canvas"`
	Csv    uint32 `json:"csv"`
	// Unreferenced: files no note links to or embeds.
	Unreferenced uint32 `json:"unreferenced"`
	// TooLarge: files over the upload size limit.
	TooLarge uint32 `json:"too_large"`
	// Duplicates: files whose path differs from another file's only in letter case.
	Duplicates uint32 `json:"duplicates"`
}

// VaultFile is a file kept from the archive. Path is normalized (/-separated, the single top-level folder
// stripped); Index is the entry's index in the archive.
type VaultFile struct {
	Path  string
	Index int
	Size  uint64
}

// Name is the file name without its folder.
func (f *VaultFile) Name() string { return lastSegment(f.Path) }

// Resolved is what a link inside the vault points to: a note, or an attachment (Note false).
type Resolved struct {
	File *VaultFile
	Note bool
}

type pathEntry struct {
	note  bool
	index int
}

// Vault is the notes and attachments of an archive, with Obsidian's link resolution.
type Vault struct {
	Notes       []VaultFile
	Attachments []VaultFile
	Skipped     ObsidianSkippedFiles
	// byPath: lowercase path → (is note, index into Notes or Attachments).
	byPath map[string]pathEntry
}

func lastSegment(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[i+1:]
	}
	return path
}

// IsNote is whether a path is a Markdown note.
func IsNote(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown")
}

// NoteTitle is a note's title: its file name without the extension (Obsidian's rule).
func NoteTitle(path string) string {
	name := lastSegment(path)
	lower := strings.ToLower(name)
	for _, extension := range []string{".markdown", ".md"} {
		if strings.HasSuffix(lower, extension) && len(name) >= len(extension) {
			return name[:len(name)-len(extension)]
		}
	}
	return name
}

// first200 is the first 200 characters.
func first200(value string) string {
	count := 0
	for i := range value {
		if count == 200 {
			return value[:i]
		}
		count++
	}
	return value
}

// normalize is a zip entry name as /-separated components, or why it is refused. Empty and . components are
// dropped.
func normalize(raw string) ([]string, error) {
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") || strings.Contains(raw, "\x00") {
		return nil, errUnsafePath(first200(raw))
	}
	var parts []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == '\\' }) {
		switch {
		case part == ".":
		case part == "..":
			return nil, errUnsafePath(first200(raw))
		// A drive letter (C:) makes the path absolute on Windows.
		case len(parts) == 0 && len(part) == 2 && strings.HasSuffix(part, ":"):
			return nil, errUnsafePath(first200(raw))
		default:
			parts = append(parts, part)
		}
	}
	return parts, nil
}

type skipReason int

const (
	skipNone skipReason = iota
	skipSystem
	skipCanvas
	skipCsv
)

func skipReasonOf(parts []string) skipReason {
	for _, part := range parts {
		if strings.HasPrefix(part, ".") || part == "__MACOSX" {
			return skipSystem
		}
	}
	if len(parts) == 0 {
		return skipNone
	}
	name := strings.ToLower(parts[len(parts)-1])
	switch {
	case strings.HasSuffix(name, ".canvas"):
		return skipCanvas
	case strings.HasSuffix(name, ".csv"):
		return skipCsv
	}
	return skipNone
}

// isDir is the zip crate's is_dir: the name ends with a slash or backslash.
func isDir(name string) bool { return strings.HasSuffix(name, "/") || strings.HasSuffix(name, "\\") }

// OpenVault lists an archive's files and checks every entry against limits (Vault::open).
func OpenVault(archive *zip.Reader, limits VaultLimits) (*Vault, error) {
	if len(archive.File) > limits.MaxEntries {
		return nil, errTooManyEntries(limits.MaxEntries)
	}
	type entry struct {
		parts []string
		index int
		size  uint64
	}
	var entries []entry
	var total uint64
	for index, file := range archive.File {
		name := file.Name
		parts, err := normalize(name)
		if err != nil {
			return nil, err
		}
		if file.Mode()&fs.ModeSymlink != 0 {
			return nil, errSymlink(first200(name))
		}
		if file.Flags&0x1 != 0 {
			return nil, errEncrypted
		}
		if isDir(name) || len(parts) == 0 {
			continue
		}
		size := file.UncompressedSize64
		if total+size < total {
			total = ^uint64(0)
		} else {
			total += size
		}
		if total > limits.MaxTotalBytes {
			return nil, errTooLarge(limits.MaxTotalBytes / 1_000_000)
		}
		if size > ratioFloor && size/max(file.CompressedSize64, 1) > limits.MaxRatio {
			return nil, errBomb(first200(name))
		}
		entries = append(entries, entry{parts: parts, index: index, size: size})
	}

	// One folder around everything (a zipped vault folder) is not part of the vault.
	var wrapper *string
	for _, entry := range entries {
		if entry.parts[0] == "__MACOSX" {
			continue
		}
		if len(entry.parts) <= 1 {
			wrapper = nil
			break
		}
		if wrapper == nil {
			first := entry.parts[0]
			wrapper = &first
			continue
		}
		if *wrapper != entry.parts[0] {
			wrapper = nil
			break
		}
	}

	vault := &Vault{byPath: map[string]pathEntry{}}
	for _, entry := range entries {
		parts := entry.parts
		if wrapper != nil && parts[0] == *wrapper {
			parts = parts[1:]
		}
		switch skipReasonOf(parts) {
		case skipSystem:
			vault.Skipped.System++
			continue
		case skipCanvas:
			vault.Skipped.Canvas++
			continue
		case skipCsv:
			vault.Skipped.Csv++
			continue
		}
		if entry.size > limits.MaxFileBytes {
			vault.Skipped.TooLarge++
			continue
		}
		path := strings.Join(parts, "/")
		key := strings.ToLower(path)
		if _, ok := vault.byPath[key]; ok {
			vault.Skipped.Duplicates++
			continue
		}
		file := VaultFile{Path: path, Index: entry.index, Size: entry.size}
		if IsNote(file.Path) {
			vault.byPath[key] = pathEntry{note: true, index: len(vault.Notes)}
			vault.Notes = append(vault.Notes, file)
		} else {
			vault.byPath[key] = pathEntry{note: false, index: len(vault.Attachments)}
			vault.Attachments = append(vault.Attachments, file)
		}
	}
	if len(vault.Notes) == 0 {
		return nil, errEmpty
	}
	return vault, nil
}

func (v *Vault) get(key string) (Resolved, bool) {
	entry, ok := v.byPath[key]
	if !ok {
		return Resolved{}, false
	}
	if entry.note {
		return Resolved{File: &v.Notes[entry.index], Note: true}, true
	}
	return Resolved{File: &v.Attachments[entry.index]}, true
}

// Resolve resolves a link target the way Obsidian does: a path relative to the linking note, a path from the
// vault root, else the only file whose path ends with the target (by file name, letter case ignored).
// Note#Heading links to Note; #Heading to the note itself; a target without an extension also matches .md notes.
func (v *Vault) Resolve(from, target string) (Resolved, bool) {
	path := target
	if i := strings.IndexAny(path, "#|"); i >= 0 {
		path = path[:i]
	}
	path = strings.TrimSpace(path)
	if path == "" {
		if strings.HasPrefix(target, "#") {
			return v.get(strings.ToLower(from))
		}
		return Resolved{}, false
	}
	lowered := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	candidates := []string{lowered}
	if !IsNote(lowered) {
		candidates = append(candidates, lowered+".md")
	}
	var folder []string
	if i := strings.LastIndexByte(from, '/'); i >= 0 {
		folder = strings.Split(from[:i], "/")
	}
	for _, candidate := range candidates {
		if relative, ok := join(folder, candidate); ok {
			if found, ok := v.get(strings.ToLower(relative)); ok {
				return found, true
			}
		}
		if rooted, ok := join(nil, candidate); ok {
			if found, ok := v.get(rooted); ok {
				return found, true
			}
		}
	}
	for _, candidate := range candidates {
		candidate, ok := join(nil, candidate)
		if !ok {
			continue
		}
		suffix := "/" + candidate
		var only string
		matches := 0
		for path := range v.byPath {
			if path == candidate || strings.HasSuffix(path, suffix) {
				matches++
				only = path
			}
		}
		if matches == 1 {
			return v.get(only)
		}
	}
	return Resolved{}, false
}

// join is folder + target (with ./ and .. resolved), or false when it leaves the vault.
func join(folder []string, target string) (string, bool) {
	parts := append([]string(nil), folder...)
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, part)
		}
	}
	return strings.ToLower(strings.Join(parts, "/")), true
}

// Read reads one file, refusing more bytes than its header declared.
func (v *Vault) Read(archive *zip.Reader, file *VaultFile) ([]byte, error) {
	reader, err := archive.File[file.Index].Open()
	if err != nil {
		return nil, readError(err)
	}
	defer reader.Close()
	limit := file.Size
	if limit < ^uint64(0) {
		limit++
	}
	bytes, err := io.ReadAll(io.LimitReader(reader, int64(min(limit, 1<<63-1))))
	// Go's zip reader itself fails with ErrFormat once an entry gives more bytes than its header says.
	if errors.Is(err, zip.ErrFormat) || uint64(len(bytes)) > file.Size {
		return nil, errBomb(first200(file.Path))
	}
	if err != nil {
		return nil, errRead(err)
	}
	return bytes, nil
}

// readError is read_error: a malformed or unsupported archive is NotZip.
func readError(err error) error {
	if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) {
		return errNotZip
	}
	return errRead(err)
}

// Archive is an opened zip file (open_archive on a File).
type Archive struct {
	*zip.Reader
	file *os.File
}

func (a *Archive) Close() error { return a.file.Close() }

// OpenArchive opens the zip file at path.
func OpenArchive(path string) (*Archive, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errRead(err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, errRead(err)
	}
	reader, err := openZip(file, info.Size())
	if err != nil {
		file.Close()
		return nil, err
	}
	return &Archive{Reader: reader, file: file}, nil
}

// openZip is open_archive: a reader of the zip's entries.
func openZip(r io.ReaderAt, size int64) (*zip.Reader, error) {
	reader, err := zip.NewReader(r, size)
	// An insecure name is the vault's own check (normalize): the reader is still returned.
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, readError(err)
	}
	reader.File = dedupeNames(reader.File)
	return reader, nil
}

// dedupeNames is the zip crate's entry list, an IndexMap keyed by the raw name: an entry whose name came before
// keeps the first one's place and takes the last one's data.
func dedupeNames(files []*zip.File) []*zip.File {
	position := make(map[string]int, len(files))
	unique := make([]*zip.File, 0, len(files))
	for _, file := range files {
		if at, ok := position[file.Name]; ok {
			unique[at] = file
			continue
		}
		position[file.Name] = len(unique)
		unique = append(unique, file)
	}
	return unique
}
