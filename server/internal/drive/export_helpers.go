package drive

import "github.com/coollabsio/orbit/server/internal/platform/id"

// ParentKey is the sibling-index key of a parent (the root is the empty string), for the Orbit import, which
// checks a batch of names against the drive_items_sibling_name index.
func ParentKey(parent *id.ID) string { return parentKey(parent) }
