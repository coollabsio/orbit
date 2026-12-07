package obsidian

// The scan reads every note of a vault once to find its links, and arranges folders and notes as
// the page tree the member picks from.

import (
	"archive/zip"
	"sort"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/notion"
)

// ObsidianImportNodeKind is a folder or a note in the scan tree.
type ObsidianImportNodeKind string

const (
	// NodeFolder is a page named like the folder; its folders and notes become sub-pages.
	NodeFolder ObsidianImportNodeKind = "folder"
	NodeNote   ObsidianImportNodeKind = "note"
)

// ObsidianImportNode is one node of the scan tree.
type ObsidianImportNode struct {
	// Path is the vault path (Folder/Sub or Folder/Note.md); use it in selection.paths.
	Path string                 `json:"path"`
	Kind ObsidianImportNodeKind `json:"kind"`
	// Title is the folder name, or the note's file name without .md.
	Title string `json:"title"`
	// NotePath is the note with the page's content: the note itself, or a folder's folder note
	// (Folder/Folder.md); nil for a folder without one.
	NotePath *string `json:"note_path"`
	// ParentPath is the parent folder's path; nil at the top of the vault.
	ParentPath *string `json:"parent_path"`
	ChildCount uint32  `json:"child_count"`
}

// ObsidianImportTree is what the archive holds. Nodes are in tree order: every folder before its children,
// folders before notes, each by name.
type ObsidianImportTree struct {
	Nodes []ObsidianImportNode `json:"nodes"`
	// Attachments: files (images, PDFs, …) that notes link to or embed; they are attached to those pages.
	Attachments uint32 `json:"attachments"`
	// UnresolvedLinks: links and embeds whose target is not in the vault; they stay as text.
	UnresolvedLinks uint32               `json:"unresolved_links"`
	Skipped         ObsidianSkippedFiles `json:"skipped"`
}

func saturating32(value int) uint32 { return uint32(min(value, 1<<32-1)) }

// Scan lists and checks the archive, reads every note's links and builds the tree.
func Scan(archive *zip.Reader, limits VaultLimits) (*ObsidianImportTree, error) {
	vault, err := OpenVault(archive, limits)
	if err != nil {
		return nil, err
	}
	referenced := map[string]bool{}
	var unresolved uint32
	for i := range vault.Notes {
		note := &vault.Notes[i]
		bytes, err := vault.Read(archive, note)
		if err != nil {
			return nil, err
		}
		for _, link := range doc.ObsidianLinks(notion.LossyUTF8(bytes)) {
			found, ok := vault.Resolve(note.Path, link.Target)
			switch {
			case !ok:
				if unresolved < 1<<32-1 {
					unresolved++
				}
			case !found.Note:
				referenced[found.File.Path] = true
			}
		}
	}
	vault.Skipped.Unreferenced = saturating32(len(vault.Attachments) - len(referenced))
	tree := BuildTree(vault)
	tree.Attachments = saturating32(len(referenced))
	tree.UnresolvedLinks = unresolved
	return tree, nil
}

func parentOf(path string) *string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		parent := path[:i]
		return &parent
	}
	return nil
}

// BuildTree is the folders (those that hold notes) and notes as a tree. Folder/Folder.md is the folder's note,
// not a page of its own.
func BuildTree(vault *Vault) *ObsidianImportTree {
	folders := map[string]*string{}
	for _, note := range vault.Notes {
		path := note.Path
		for {
			i := strings.LastIndexByte(path, '/')
			if i < 0 {
				break
			}
			path = path[:i]
			if _, ok := folders[path]; !ok {
				folders[path] = nil
			}
		}
	}
	folderNotes := map[string]bool{}
	for _, note := range vault.Notes {
		i := strings.LastIndexByte(note.Path, '/')
		if i < 0 {
			continue
		}
		folder := note.Path[:i]
		name := lastSegment(folder)
		if strings.ToLower(NoteTitle(note.Path)) == strings.ToLower(name) {
			if slot, ok := folders[folder]; ok && slot == nil {
				path := note.Path
				folders[folder] = &path
				folderNotes[note.Path] = true
			}
		}
	}

	folderPaths := make([]string, 0, len(folders))
	for path := range folders {
		folderPaths = append(folderPaths, path)
	}
	sort.Strings(folderPaths)
	nodes := make([]ObsidianImportNode, 0, len(folders)+len(vault.Notes))
	for _, path := range folderPaths {
		nodes = append(nodes, ObsidianImportNode{Path: path, Kind: NodeFolder, Title: lastSegment(path),
			NotePath: folders[path], ParentPath: parentOf(path)})
	}
	for _, note := range vault.Notes {
		if folderNotes[note.Path] {
			continue
		}
		path := note.Path
		nodes = append(nodes, ObsidianImportNode{Path: path, Kind: NodeNote, Title: NoteTitle(path),
			NotePath: &path, ParentPath: parentOf(path)})
	}

	// children by parent path; "" with root false is the top of the vault.
	type parentKey struct {
		path string
		set  bool
	}
	keyOf := func(parent *string) parentKey {
		if parent == nil {
			return parentKey{}
		}
		return parentKey{path: *parent, set: true}
	}
	children := map[parentKey][]int{}
	for index, node := range nodes {
		key := keyOf(node.ParentPath)
		children[key] = append(children[key], index)
	}
	for _, list := range children {
		sort.SliceStable(list, func(a, b int) bool {
			left, right := &nodes[list[a]], &nodes[list[b]]
			leftNote, rightNote := left.Kind != NodeFolder, right.Kind != NodeFolder
			if leftNote != rightNote {
				return !leftNote
			}
			leftTitle, rightTitle := strings.ToLower(left.Title), strings.ToLower(right.Title)
			if leftTitle != rightTitle {
				return leftTitle < rightTitle
			}
			return left.Path < right.Path
		})
	}
	order := make([]int, 0, len(nodes))
	var stack []int
	roots := children[parentKey{}]
	for i := len(roots) - 1; i >= 0; i-- {
		stack = append(stack, roots[i])
	}
	for len(stack) > 0 {
		index := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		order = append(order, index)
		list := children[parentKey{path: nodes[index].Path, set: true}]
		for i := len(list) - 1; i >= 0; i-- {
			stack = append(stack, list[i])
		}
	}
	ordered := make([]ObsidianImportNode, 0, len(order))
	for _, index := range order {
		node := nodes[index]
		node.ChildCount = saturating32(len(children[parentKey{path: node.Path, set: true}]))
		ordered = append(ordered, node)
	}
	return &ObsidianImportTree{Nodes: ordered, Skipped: vault.Skipped}
}
