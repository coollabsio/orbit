//go:build webdist

// Package web holds the built web app (apps/web/dist) for the Go server. Build the server with
// `-tags webdist` after `bun run build`; go:embed cannot embed a folder that does not exist, and dist is not in
// git. Without the tag Dist is empty: a development server then serves the API only (Vite serves the web app),
// and a production server refuses to start.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// Dist is the content of apps/web/dist.
var Dist, _ = fs.Sub(dist, "dist")
