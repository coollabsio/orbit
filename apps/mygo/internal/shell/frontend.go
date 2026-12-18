package shell

import (
	"embed"
	"io/fs"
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
