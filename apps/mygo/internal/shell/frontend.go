package shell

import (
	"embed"
	"io/fs"
	"strings"
)

// dist is apps/web's build, which scripts/frontend.sh copies here (mygo.json's buildCommand). A checkout has only
// .gitkeep, and the handler then says that the web app is missing.
//
//go:embed all:dist
var dist embed.FS

// Frontend is the embedded build of apps/web.
func Frontend() fs.FS {
	sub, _ := fs.Sub(dist, "dist")
	return sub
}

// WebVersion is the Orbit version of the embedded web app (scripts/version.sh, which scripts/frontend.sh writes
// to orbit-version), or "" when the build has none.
func WebVersion(frontend fs.FS) string {
	b, err := fs.ReadFile(frontend, "orbit-version")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
