package notion

// The scan lists every page and data source a Notion token can see and arranges them as a tree.
// Parents come from each object's `parent`: pages and databases directly, database rows through their data
// source, pages inside blocks (toggles, columns, …) by walking block parents to the owning page. Anything whose
// parent the token cannot see becomes a root.

import (
	"context"
	"sort"
	"strings"
)

const (
	blockParentDepth = 10
	maxTitleChars    = 500
	maxTitleBytes    = 2_000
	// MaxSearchResults is the search results read at most: the tree cap plus room for trashed and duplicate
	// results. Beyond it the scan stops listing and marks the tree truncated.
	MaxSearchResults = MaxPages + 500
	// MaxBlockLookups is the block lookups per scan (to place pages that live inside toggles, columns, …); once
	// spent, further such pages become roots.
	MaxBlockLookups = 2_000
)

// NotionImportNodeKind is a Notion page or database in the scan tree.
type NotionImportNodeKind string

const (
	NodePage NotionImportNodeKind = "page"
	// NodeDatabase is imported as an Orbit database with its properties, views and rows. A database with several
	// data sources lists one node per data source (notion_id is then the data source id). An inline database
	// becomes a database sub-page of its page.
	NodeDatabase NotionImportNodeKind = "database"
)

// NotionImportNode is one node of the scan tree.
type NotionImportNode struct {
	// NotionID is the dashed lowercase Notion id; use it in selection.notion_ids.
	NotionID string               `json:"notion_id"`
	Kind     NotionImportNodeKind `json:"kind"`
	Title    string               `json:"title"`
	// Icon is the emoji icon, when the Notion icon is an emoji.
	Icon *string `json:"icon"`
	// ParentID is the parent node's notion_id; nil for a root (top-level, or its parent is not visible to the
	// token).
	ParentID   *string `json:"parent_id"`
	ChildCount uint32  `json:"child_count"`
}

// NotionImportTree is what the token can see. Nodes are in tree order: every parent before its children, siblings
// in Notion creation order.
type NotionImportTree struct {
	Nodes []NotionImportNode `json:"nodes"`
	// Truncated: the token sees more than 5,000 pages; only the first 5,000 are listed.
	Truncated bool `json:"truncated"`
	// Incomplete: Notion returned an incomplete search result; some pages may be missing.
	Incomplete bool `json:"incomplete"`
}

// parentKind is where a scanned object says it lives, before parents are resolved (ParentRef).
type parentKind int

const (
	refRoot parentKind = iota
	refNode
	refDataSource
	refBlock
)

type parentRef struct {
	kind parentKind
	// id is the node, data source or block id.
	id string
	// databaseID is a data source parent's database id, when Notion named one.
	databaseID *string
}

func parentRefOf(parent *Parent) parentRef {
	if parent == nil {
		return parentRef{}
	}
	normalized := func(kind parentKind, raw string) parentRef {
		if id, ok := NormalizeID(raw); ok {
			return parentRef{kind: kind, id: id}
		}
		return parentRef{}
	}
	switch parent.Type {
	case ParentPageID:
		return normalized(refNode, parent.PageID)
	case ParentDatabaseID:
		return normalized(refNode, parent.DatabaseID)
	case ParentDataSourceID:
		ref := normalized(refDataSource, parent.DataSourceID)
		if ref.kind == refDataSource && parent.DataSourceDatabaseID != nil {
			if databaseID, ok := NormalizeID(*parent.DataSourceDatabaseID); ok {
				ref.databaseID = &databaseID
			}
		}
		return ref
	case ParentBlockID:
		return normalized(refBlock, parent.BlockID)
	}
	return parentRef{}
}

type rawNode struct {
	id      string
	kind    NotionImportNodeKind
	title   string
	icon    *string
	parent  parentRef
	created string
}

// scanState is build_tree's working set: a small record per listed node.
type scanState struct {
	raw   []rawNode
	index map[string]int
	// dataSources maps a data source id to its node id (the database id once a database has one data source).
	dataSources map[string]string
	databases   map[string][]string
}

// buildTree lists the pages and data sources the token can see (at most MaxSearchResults) and arranges them as a
// tree. Only a small record per node is kept while listing. It returns nil when stop asked to stop; stop is
// polled before every Notion request.
func buildTree(ctx context.Context, client *NotionClient, stop func() bool) (*NotionImportTree, error) {
	state := scanState{index: map[string]int{}, dataSources: map[string]string{}, databases: map[string][]string{}}
	listed := 0
	incomplete, more := false, false
	var cursor *string
	seenCursors := map[string]bool{}
	for {
		if stop() {
			return nil, nil
		}
		page, err := client.SearchPage(ctx, SearchAll, cursor)
		if err != nil {
			return nil, err
		}
		incomplete = incomplete || page.Incomplete
		for _, result := range page.Results {
			listed++
			state.addResult(result)
		}
		if page.NextCursor == nil {
			break
		}
		if listed >= MaxSearchResults {
			more = true
			break
		}
		if seenCursors[*page.NextCursor] {
			break
		}
		seenCursors[*page.NextCursor] = true
		cursor = page.NextCursor
	}
	raw, index := state.raw, state.index

	// A database with one data source is one node with the database id (what links and child_database blocks
	// name). With several, each data source keeps its own node, and the database id stands for the first one.
	for databaseID, sources := range state.databases {
		if _, ok := index[databaseID]; ok {
			continue
		}
		if len(sources) != 1 {
			if len(sources) > 0 {
				if position, ok := index[sources[0]]; ok {
					index[databaseID] = position
				}
			}
			continue
		}
		only := sources[0]
		if position, ok := index[only]; ok {
			delete(index, only)
			raw[position].id = databaseID
			index[databaseID] = position
			state.dataSources[only] = databaseID
		}
	}

	blockOwners := map[string]*string{}
	lookupsLeft := MaxBlockLookups
	parents := make([]int, len(raw)) // -1: a root
	for position, node := range raw {
		var parent *string
		switch node.parent.kind {
		case refNode:
			parent = &node.parent.id
		case refDataSource:
			if owner, ok := state.dataSources[node.parent.id]; ok {
				parent = &owner
			} else {
				parent = node.parent.databaseID
			}
		case refBlock:
			owner, stopped, err := blockOwner(ctx, client, stop, node.parent.id, state.dataSources, blockOwners,
				&lookupsLeft)
			if err != nil {
				return nil, err
			}
			if stopped {
				return nil, nil
			}
			parent = owner
		}
		parents[position] = -1
		if parent != nil {
			if found, ok := index[*parent]; ok && found != position {
				parents[position] = found
			}
		}
	}
	// Break cycles (a corrupt or racing hierarchy): a node that reaches itself becomes a root.
	for start := range raw {
		current, steps := parents[start], 0
		for current >= 0 {
			if current == start || steps > len(raw) {
				parents[start] = -1
				break
			}
			current = parents[current]
			steps++
		}
	}

	children := map[int][]int{}
	for position, parent := range parents {
		children[parent] = append(children[parent], position)
	}
	lowered := make([]string, len(raw))
	for position, node := range raw {
		lowered[position] = strings.ToLower(node.title)
	}
	for _, list := range children {
		sort.SliceStable(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if raw[a].created != raw[b].created {
				return raw[a].created < raw[b].created
			}
			if lowered[a] != lowered[b] {
				return lowered[a] < lowered[b]
			}
			return raw[a].id < raw[b].id
		})
	}
	order := make([]int, 0, min(len(raw), MaxPages))
	var stack []int
	for i := len(children[-1]) - 1; i >= 0; i-- {
		stack = append(stack, children[-1][i])
	}
	truncated := more
	for len(stack) > 0 {
		position := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if len(order) >= MaxPages {
			truncated = true
			break
		}
		order = append(order, position)
		list := children[position]
		for i := len(list) - 1; i >= 0; i-- {
			stack = append(stack, list[i])
		}
	}
	kept := make(map[int]bool, len(order))
	for _, position := range order {
		kept[position] = true
	}
	nodes := make([]NotionImportNode, 0, len(order))
	for _, position := range order {
		node := raw[position]
		var parentID *string
		if parents[position] >= 0 {
			parentID = &raw[parents[position]].id
		}
		var count uint32
		for _, child := range children[position] {
			if kept[child] {
				count++
			}
		}
		nodes = append(nodes, NotionImportNode{NotionID: node.id, Kind: node.kind, Title: node.title,
			Icon: node.icon, ParentID: parentID, ChildCount: count})
	}
	return &NotionImportTree{Nodes: nodes, Truncated: truncated, Incomplete: incomplete}, nil
}

// addResult keeps a small record of one search result: pages become page nodes, data sources database nodes
// (keyed by the data source id until all results are listed). Trashed and duplicate results are skipped.
func (s *scanState) addResult(result SearchResult) {
	var node rawNode
	switch {
	case result.DataSource != nil:
		dataSource := result.DataSource
		dataSourceID, ok := NormalizeID(dataSource.ID)
		if !ok || dataSource.InTrash {
			return
		}
		if _, ok := s.index[dataSourceID]; ok {
			return
		}
		databaseID := dataSourceID
		if raw, ok := dataSource.DatabaseID(); ok {
			if normalized, ok := NormalizeID(raw); ok {
				databaseID = normalized
			}
		}
		s.dataSources[dataSourceID] = dataSourceID
		s.databases[databaseID] = append(s.databases[databaseID], dataSourceID)
		node = rawNode{id: dataSourceID, kind: NodeDatabase,
			title: Clamp(DataSourceTitle(dataSource), maxTitleChars, maxTitleBytes),
			icon:  optional(emojiIcon(dataSource.Icon)), parent: parentRefOf(dataSource.DatabaseParent)}
	case result.Page != nil:
		page := result.Page
		pageID, ok := NormalizeID(page.ID)
		if !ok || page.InTrash {
			return
		}
		node = rawNode{id: pageID, kind: NodePage, title: Clamp(PageTitle(page), maxTitleChars, maxTitleBytes),
			icon: optional(PageIcon(page)), parent: parentRefOf(page.Parent)}
		if page.CreatedTime != nil {
			node.created = *page.CreatedTime
		}
	default:
		return
	}
	if _, ok := s.index[node.id]; ok {
		return
	}
	s.index[node.id] = len(s.raw)
	s.raw = append(s.raw, node)
}

func optional(value string, ok bool) *string {
	if !ok {
		return nil
	}
	return &value
}

// blockOwner is the page or database that contains a block (pages inside toggles, columns, …), found by walking
// block parents. Blocks the token cannot read, and lookups beyond the budget, resolve to nil (the page becomes a
// root). Every walked block is cached. stopped is true when stop asked to stop.
func blockOwner(ctx context.Context, client *NotionClient, stop func() bool, blockID string,
	dataSources map[string]string, cache map[string]*string, lookupsLeft *int) (owner *string, stopped bool, err error) {
	var visited []string
	current := blockID
	for range blockParentDepth {
		if hit, ok := cache[current]; ok {
			owner = hit
			break
		}
		if *lookupsLeft == 0 {
			break
		}
		if stop() {
			return nil, true, nil
		}
		*lookupsLeft--
		visited = append(visited, current)
		block, err := client.RetrieveBlock(ctx, current)
		if IsKind(err, KindObjectNotFound, KindRestrictedResource, KindInvalidID, KindDecode) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		ref := parentRefOf(block.Parent())
		if ref.kind == refBlock {
			current = ref.id
			continue
		}
		switch ref.kind {
		case refNode:
			owner = &ref.id
		case refDataSource:
			if found, ok := dataSources[ref.id]; ok {
				owner = &found
			} else {
				owner = ref.databaseID
			}
		}
		break
	}
	for _, block := range visited {
		cache[block] = owner
	}
	return owner, false, nil
}
