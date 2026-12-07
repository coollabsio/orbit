package app

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	api "github.com/coollabsio/orbit/packages/api"
	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// pendingFile lists the operations of openapi.json that no Go route serves yet, one "METHOD /path" per line.
// It only shrinks: a domain that registers a route deletes its line (or runs the test with -update-pending).
const pendingFile = "openapi_pending.txt"

var updatePending = flag.Bool("update-pending", false, "rewrite "+pendingFile+" from the registered routes")

// The committed OpenAPI document is the HTTP contract (C11): every documented Go route is in it, and every
// operation in it is a Go route or listed as pending.
func TestRoutesMatchOpenAPI(t *testing.T) {
	cfg := testConfig(t)
	// Orbit Cloud also mounts the billing routes, which the document lists (D1b).
	cfg.Billing = &config.BillingConfig{SecretKey: "sk_test", WebhookSecret: "whsec_test",
		Plans: []config.Plan{{Key: "team", PriceID: "price_test"}}, APIBase: config.StripeAPIBase, Trial: config.DefaultTrial()}
	server, err := Build(context.Background(), cfg, Options{Version: "0.0.0-test", Frontend: fstest.MapFS{}})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	registered := map[string]bool{}
	for _, route := range server.mount.Router.Routes() {
		if !route.Undocumented {
			registered[route.Method+" "+route.Path] = true
		}
	}

	var document struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(api.OpenAPI, &document); err != nil {
		t.Fatal(err)
	}
	spec := map[string]bool{}
	for path, operations := range document.Paths {
		for method := range operations {
			switch method {
			case "get", "put", "post", "delete", "options", "head", "patch", "trace":
				spec[strings.ToUpper(method)+" "+path] = true
			}
		}
	}

	var missing []string
	for operation := range spec {
		if !registered[operation] {
			missing = append(missing, operation)
		}
	}
	slices.Sort(missing)
	if *updatePending {
		if err := os.WriteFile(pendingFile, []byte(strings.Join(missing, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	for operation := range registered {
		if !spec[operation] {
			t.Errorf("%s is registered but not in openapi.json; register it with HandleUndocumented if Rust leaves it "+
				"out of the document", operation)
		}
	}
	text, err := os.ReadFile(pendingFile)
	if err != nil {
		t.Fatal(err)
	}
	pending := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
		if line != "" {
			pending[line] = true
		}
	}
	for _, operation := range missing {
		if !pending[operation] {
			t.Errorf("%s is in openapi.json but no route serves it and %s does not list it", operation, pendingFile)
		}
	}
	for operation := range pending {
		if registered[operation] {
			t.Errorf("%s is registered now: delete its line from %s", operation, pendingFile)
		} else if !spec[operation] {
			t.Errorf("%s in %s is not in openapi.json", operation, pendingFile)
		}
	}
}
