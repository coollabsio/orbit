package app

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const modulePrefix = "github.com/coollabsio/orbit/server/internal/"

// layers is the package order of server/PORTING.md. A package may import packages of its own layer or a lower
// one, never a higher one: a call up goes through server/internal/hooks. A package not listed is a domain
// (layer 4). The first matching prefix wins; a prefix ending in "/" matches the subtree, else the package and
// its subpackages.
var layers = []struct {
	prefix string
	layer  int
}{
	{"spike/", -1}, // throwaway P0 code, not checked
	{"platform/", 0},
	{"policy", 1},
	{"collab/doc", 1},
	{"mail", 1}, // mail data and transport are domains with their own names
	{"httpx", 2},
	{"webapp", 2},
	{"hooks", 3},
	{"audit", 3},
	{"access", 3},
	{"session", 3},
	{"live", 3},
	{"testdb", 3},
	{"app", 5},
}

func layerOf(pkg string) int {
	for _, l := range layers {
		if pkg == strings.TrimSuffix(l.prefix, "/") || strings.HasPrefix(pkg, strings.TrimSuffix(l.prefix, "/")+"/") {
			return l.layer
		}
	}
	return 4
}

func TestPackagesImportOnlyDownward(t *testing.T) {
	root := filepath.Join("..")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		pkg := filepath.ToSlash(filepath.Dir(must(filepath.Rel(root, path))))
		own := layerOf(pkg)
		if own < 0 {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			imported, ok := strings.CutPrefix(strings.Trim(spec.Path.Value, `"`), modulePrefix)
			if !ok || imported == pkg {
				continue
			}
			if layer := layerOf(imported); layer > own {
				t.Errorf("%s (layer %d) imports %s (layer %d): call up through server/internal/hooks instead",
					path, own, imported, layer)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}
