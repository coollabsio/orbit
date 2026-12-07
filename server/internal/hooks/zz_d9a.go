package hooks

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Hooks of the Notion, Obsidian and Orbit imports (D9a).

// ImportRunEnded ends an import run: each importer's job handler calls it after every run, with the
// ImportSource key ("notion", "obsidian", "asana", "linear", "trello") and the import's id. It tells the user
// that a long import ended (inbox notification and mail) and logs its own failures. Default: does nothing. Set
// by the import notices package (D9b).
var ImportRunEnded = func(ctx context.Context, source string, importID id.ID) {}
