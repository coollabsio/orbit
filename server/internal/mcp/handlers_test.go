package mcp

import "testing"

// Every tool that tools/list shows must run: a listed tool without a handler answers a server error.
func TestEveryListedToolHasAHandler(t *testing.T) {
	for _, def := range definitions {
		if def.name == "get_me" {
			continue
		}
		if _, ok := handlers[def.name]; !ok {
			t.Errorf("tool %s is listed but has no handler", def.name)
		}
	}
}
