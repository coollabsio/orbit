// Package api holds the committed OpenAPI document for the Go server. The document is the source of truth of the
// HTTP contract: `orbit openapi` writes it, and a test in server/internal/app checks that the Go router has
// exactly its routes. The file lives in src/generated, which `bun run api:generate` rewrites, so this file sits
// outside that folder.
package api

import _ "embed"

// OpenAPI is packages/api/src/generated/openapi.json.
//
//go:embed src/generated/openapi.json
var OpenAPI []byte
