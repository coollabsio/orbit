//go:build !webdist

package web

import "io/fs"

// Dist is empty without the webdist build tag (see embed.go).
var Dist fs.FS = empty{}

type empty struct{}

func (empty) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}
