package obsidian

// Vault tests (safe reading of vault zips, link resolution, folder notes, the scan
// tree) and the plan_items unit test. The Markdown conversion is tested in collab/doc (TestObsidian*).

import (
	"archive/zip"
	"bytes"
	"errors"
	"io/fs"
	"reflect"
	"testing"
)

var testLimits = NewVaultLimits(1024 * 1024)

type zipEntry struct {
	name string
	body []byte
}

func makeZip(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, entry := range entries {
		file, err := writer.Create(entry.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func reader(t *testing.T, data []byte) *zip.Reader {
	t.Helper()
	archive, err := openZip(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return archive
}

func openBytes(data []byte, limits VaultLimits) (*Vault, error) {
	archive, err := openZip(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	return OpenVault(archive, limits)
}

func testVaultZip(t *testing.T) []byte {
	return makeZip(t,
		zipEntry{"Vault/.obsidian/app.json", []byte("{}")},
		zipEntry{"Vault/.DS_Store", []byte("x")},
		zipEntry{"Vault/Projects/Projects.md", []byte("Folder note with ![[diagram.png]]")},
		zipEntry{"Vault/Projects/Plan.md", []byte("See [[Inbox]] and [[Missing]]")},
		zipEntry{"Vault/Projects/assets/diagram.png", []byte("png")},
		zipEntry{"Vault/Inbox.md", []byte("# Inbox")},
		zipEntry{"Vault/inbox.MD", []byte("duplicate")},
		zipEntry{"Vault/Board.canvas", []byte("{}")},
		zipEntry{"Vault/data.csv", []byte("a,b")},
		zipEntry{"Vault/unused.png", []byte("png")},
	)
}

func pathsOf(files []VaultFile) []string {
	paths := []string{}
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	return paths
}

func same(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}
}

func TestVaultStripsTheWrapperFolderAndSkipsSystemFiles(t *testing.T) {
	vault, err := openBytes(testVaultZip(t), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	same(t, pathsOf(vault.Notes), []string{"Projects/Projects.md", "Projects/Plan.md", "Inbox.md"})
	same(t, pathsOf(vault.Attachments), []string{"Projects/assets/diagram.png", "unused.png"})
	same(t, vault.Skipped, ObsidianSkippedFiles{System: 2, Canvas: 1, Csv: 1, Duplicates: 1})
}

func TestVaultKeepsPathsWhenThereIsNoSingleWrapper(t *testing.T) {
	vault, err := openBytes(makeZip(t, zipEntry{"A/one.md", []byte("1")}, zipEntry{"two.md", []byte("2")}),
		testLimits)
	if err != nil {
		t.Fatal(err)
	}
	same(t, pathsOf(vault.Notes), []string{"A/one.md", "two.md"})
}

func TestVaultRefusesParentAndAbsolutePaths(t *testing.T) {
	for _, name := range []string{"../evil.md", "notes/../../evil.md", "/etc/evil.md", "C:/evil.md", "a\\..\\..\\x.md"} {
		_, err := openBytes(makeZip(t, zipEntry{"ok.md", []byte("ok")}, zipEntry{name, []byte("x")}), testLimits)
		if err == nil || err.Error() != "The archive contains an unsafe path: "+name {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestVaultRefusesSymlinks(t *testing.T) {
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	header := &zip.FileHeader{Name: "link.md"}
	header.SetMode(fs.ModeSymlink | 0o777)
	file, err := writer.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	file.Write([]byte("/etc/passwd"))
	writer.Close()
	_, err = openBytes(buffer.Bytes(), testLimits)
	same(t, err, errSymlink("link.md"))
}

func TestVaultRefusesZipBombsAndOversizedArchives(t *testing.T) {
	zeros := make([]byte, 20*1024*1024)
	_, err := openBytes(makeZip(t, zipEntry{"note.md", []byte("x")}, zipEntry{"bomb.bin", zeros}), testLimits)
	if err == nil || err.Error() != "The archive looks like a zip bomb: bomb.bin expands too much." {
		t.Fatalf("bomb: %v", err)
	}

	limits := testLimits
	limits.MaxTotalBytes = 10
	_, err = openBytes(makeZip(t, zipEntry{"a.md", []byte("123456")}, zipEntry{"b.md", []byte("123456")}), limits)
	same(t, err, errTooLarge(0))

	limits = testLimits
	limits.MaxEntries = 1
	_, err = openBytes(makeZip(t, zipEntry{"a.md", []byte("1")}, zipEntry{"b.md", []byte("2")}), limits)
	if err == nil || err.Error() != "The archive has more than 1 entries." {
		t.Fatalf("entries: %v", err)
	}
}

// A zip header that declares fewer bytes than the entry holds is refused when the entry is read.
func TestVaultReadRefusesMoreBytesThanTheHeaderDeclares(t *testing.T) {
	data := makeZip(t, zipEntry{"a.md", []byte("hello world")})
	archive := reader(t, data)
	vault, err := OpenVault(archive, testLimits)
	if err != nil {
		t.Fatal(err)
	}
	lying := vault.Notes[0]
	lying.Size = 5
	if _, err := vault.Read(archive, &lying); err == nil ||
		err.Error() != "The archive looks like a zip bomb: a.md expands too much." {
		t.Fatalf("read: %v", err)
	}
}

func TestVaultSkipsFilesOverTheFileLimit(t *testing.T) {
	limits := testLimits
	limits.MaxFileBytes = 4
	vault, err := openBytes(makeZip(t, zipEntry{"a.md", []byte("ok")}, zipEntry{"big.pdf", []byte("123456")}),
		limits)
	if err != nil {
		t.Fatal(err)
	}
	if vault.Skipped.TooLarge != 1 || len(vault.Attachments) != 0 {
		t.Fatalf("skipped %+v, attachments %v", vault.Skipped, vault.Attachments)
	}
}

func TestVaultRefusesNonZipAndEmptyVaults(t *testing.T) {
	_, err := openBytes([]byte("not a zip"), testLimits)
	same(t, err, error(errNotZip))
	_, err = openBytes(makeZip(t, zipEntry{"image.png", []byte("png")}), testLimits)
	same(t, err, error(errEmpty))
}

func TestVaultResolvesLinksLikeObsidian(t *testing.T) {
	vault, err := openBytes(makeZip(t,
		zipEntry{"Projects/Plan.md", nil},
		zipEntry{"Projects/assets/diagram.png", nil},
		zipEntry{"Inbox.md", nil},
		zipEntry{"a/Same.md", nil},
		zipEntry{"b/Same.md", nil},
		zipEntry{"a/x.md", nil},
	), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(from, target string) string {
		found, ok := vault.Resolve(from, target)
		switch {
		case !ok:
			return ""
		case found.Note:
			return found.File.Path
		}
		return "file:" + found.File.Path
	}
	from := "Projects/Plan.md"
	for _, check := range []struct{ from, target, want string }{
		{from, "Inbox", "Inbox.md"},
		{from, "inbox.md", "Inbox.md"},
		{from, "Inbox#Heading", "Inbox.md"},
		{from, "Inbox|alias", "Inbox.md"},
		{from, "#Heading", "Projects/Plan.md"},
		{from, "assets/diagram.png", "file:Projects/assets/diagram.png"},
		{"Inbox.md", "diagram.png", "file:Projects/assets/diagram.png"},
		{"Inbox.md", "Projects/Plan", "Projects/Plan.md"},
		// A path above the vault does not resolve.
		{"Inbox.md", "../Inbox", ""},
		// An ambiguous name.
		{"Inbox.md", "Same", ""},
		// A relative path wins.
		{"a/x.md", "Same", "a/Same.md"},
		{from, "Missing", ""},
	} {
		if got := resolve(check.from, check.target); got != check.want {
			t.Errorf("resolve(%q, %q) = %q, want %q", check.from, check.target, got, check.want)
		}
	}
}

func TestVaultFoldersBecomePagesAndFolderNotesTheirContent(t *testing.T) {
	vault, err := openBytes(testVaultZip(t), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	tree := BuildTree(vault)
	type row struct {
		path, kind, note, parent string
		children                 uint32
	}
	text := func(value *string) string {
		if value == nil {
			return "<nil>"
		}
		return *value
	}
	var rows []row
	for _, node := range tree.Nodes {
		rows = append(rows, row{node.Path, string(node.Kind), text(node.NotePath), text(node.ParentPath),
			node.ChildCount})
	}
	same(t, rows, []row{
		{"Projects", "folder", "Projects/Projects.md", "<nil>", 1},
		{"Projects/Plan.md", "note", "Projects/Plan.md", "Projects", 0},
		{"Inbox.md", "note", "Inbox.md", "<nil>", 0},
	})
	if tree.Nodes[1].Title != "Plan" {
		t.Fatalf("title %q", tree.Nodes[1].Title)
	}
}

// Folders come before notes, each by name without letter case, and children follow their parent.
func TestVaultTreeOrder(t *testing.T) {
	vault, err := openBytes(makeZip(t,
		zipEntry{"zeta.md", nil},
		zipEntry{"b/deep/n.md", nil},
		zipEntry{"Alpha.md", nil},
		zipEntry{"B2/x.md", nil},
		zipEntry{"a/y.md", nil},
	), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, node := range BuildTree(vault).Nodes {
		paths = append(paths, node.Path)
	}
	same(t, paths, []string{"a", "a/y.md", "b", "b/deep", "b/deep/n.md", "B2", "B2/x.md", "Alpha.md", "zeta.md"})
}

func TestScanCountsAttachmentsAndUnresolvedLinks(t *testing.T) {
	tree, err := Scan(reader(t, testVaultZip(t)), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	if tree.Attachments != 1 || tree.UnresolvedLinks != 1 || tree.Skipped.Unreferenced != 1 || len(tree.Nodes) != 3 {
		t.Fatalf("tree %+v", tree)
	}
}

func TestPlansSelectionWithDescendantsAndNewRoots(t *testing.T) {
	node := func(path string, kind ObsidianImportNodeKind, parent string) ObsidianImportNode {
		node := ObsidianImportNode{Path: path, Kind: kind, Title: path}
		if parent != "" {
			node.ParentPath = &parent
		}
		return node
	}
	tree := &ObsidianImportTree{Nodes: []ObsidianImportNode{
		node("A", NodeFolder, ""),
		node("A/B", NodeFolder, "A"),
		node("A/B/n.md", NodeNote, "A/B"),
		node("x.md", NodeNote, ""),
	}}
	all, err := planItems(tree, ImportSelection{All: true})
	if err != nil || len(all) != 4 {
		t.Fatalf("all: %v %v", all, err)
	}
	subset, err := planItems(tree, ImportSelection{Paths: []string{"A/B"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(subset) != 2 || subset[0].path != "A/B" || subset[1].path != "A/B/n.md" {
		t.Fatalf("subset %+v", subset)
	}
	if subset[0].parentPath != nil {
		t.Fatal("a child without its parent is a root")
	}
	if subset[1].parentPath == nil || *subset[1].parentPath != "A/B" {
		t.Fatalf("parent %v", subset[1].parentPath)
	}
	_, err = planItems(tree, ImportSelection{Paths: []string{"nope"}})
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		t.Fatalf("unknown path: %v", err)
	}
}
