package app

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// settable lists every exported package-level function variable under server/internal: the hooks a higher
// package sets at mount (see PORTING.md). Key: the package's folder under internal, a dot, the name. A new hook
// fails TestEverythingIsWired until it is listed here.
var settable = map[string]func() any{
	"hooks.RevalidateDocs":             func() any { return hooks.RevalidateDocs },
	"hooks.CaptureTaskEvent":           func() any { return hooks.CaptureTaskEvent },
	"hooks.RememberTrial":              func() any { return hooks.RememberTrial },
	"hooks.EnqueueCustomerEmails":      func() any { return hooks.EnqueueCustomerEmails },
	"hooks.SwapAssigneeInTx":           func() any { return hooks.SwapAssigneeInTx },
	"hooks.JoinInvitedChannels":        func() any { return hooks.JoinInvitedChannels },
	"hooks.PurgeTaskInTx":              func() any { return hooks.PurgeTaskInTx },
	"hooks.CancelSubscriptionOnDelete": func() any { return hooks.CancelSubscriptionOnDelete },
	"hooks.FlushTaskDoc":               func() any { return hooks.FlushTaskDoc },
	"hooks.WriteTaskDoc":               func() any { return hooks.WriteTaskDoc },
	"hooks.VerifySocketTicket":         func() any { return hooks.VerifySocketTicket },
	"hooks.CollabReadOnly":             func() any { return hooks.CollabReadOnly },
	"hooks.WorkspaceReadOnly":          func() any { return hooks.WorkspaceReadOnly },
	"hooks.EnsureTrialCapacity":        func() any { return hooks.EnsureTrialCapacity },
	"hooks.CopyPageBody":               func() any { return hooks.CopyPageBody },
	"hooks.CopyTemplateIntoRow":        func() any { return hooks.CopyTemplateIntoRow },
	"hooks.PrepareCSVDatabasePage":     func() any { return hooks.PrepareCSVDatabasePage },
	"hooks.CreateCSVDatabasePage":      func() any { return hooks.CreateCSVDatabasePage },
	"hooks.PageNotFound":               func() any { return hooks.PageNotFound },
	"hooks.StorageChanged":             func() any { return hooks.StorageChanged },
	"hooks.CountTrials":                func() any { return hooks.CountTrials },
	"hooks.WriteAccess":                func() any { return hooks.WriteAccess },
	"hooks.ImportRunEnded":             func() any { return hooks.ImportRunEnded },
	"chat.PushChatMessage":             func() any { return chat.PushChatMessage },
	"chat.RingCall":                    func() any { return chat.RingCall },
	"chat.StopRing":                    func() any { return chat.StopRing },
	"chat.CheckRingToken":              func() any { return chat.CheckRingToken },
	"collab.ProjectPage":               func() any { return collab.ProjectPage },
	"collab.ProjectTask":               func() any { return collab.ProjectTask },
}

// inProgress names what may still be unwired after Build because its work package is not done. Delete a line
// when its owner wires it; the test fails on a line that is no longer needed, so this list only shrinks.
// Keys: a settable key, "job:<kind>" (a scheduled kind without a handler) or "steps:<kind>" (a shared
// maintenance job without steps).
var inProgress = map[string]string{
	"chat.RingCall":       "the calls port wires the ring pushes in mount_push (task 6)",
	"chat.StopRing":       "the calls port wires the ring pushes in mount_push (task 6)",
	"chat.CheckRingToken": "the calls port wires the ring pushes in mount_push (task 6)",
}

// TestEverythingIsWired builds the real server and fails for each hook that is still at its default, each
// scheduled job kind without a handler, and each shared maintenance job without steps: work that a finished
// domain must wire in its mount.
func TestEverythingIsWired(t *testing.T) {
	declared := settableVars(t)
	for _, key := range declared {
		if settable[key] == nil {
			t.Errorf("%s is a settable function variable: add it to settable in wiring_test.go", key)
		}
	}
	for key := range settable {
		if !slices.Contains(declared, key) {
			t.Errorf("settable lists %s, which no longer exists", key)
		}
	}

	// Every optional feature is on, so a mount that wires only when it is configured (billing: Orbit Cloud) is
	// checked too.
	cfg := testConfig(t)
	cfg.Billing = &config.BillingConfig{SecretKey: "sk_test", WebhookSecret: "whsec_test",
		Plans: []config.Plan{{Key: "team", PriceID: "price_team"}}, APIBase: "http://127.0.0.1:1",
		Trial: config.DefaultTrial()}
	server, err := Build(context.Background(), cfg, Options{Version: "0.0.0-test", Frontend: fstest.MapFS{}})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	unwired := map[string]string{}
	for key, get := range settable {
		if why := atDefault(key, get()); why != "" {
			unwired[key] = why
		}
	}
	for _, s := range schedules {
		if !server.worker.Handles(s.kind) {
			unwired["job:"+s.kind] = "no handler for this scheduled kind (Mount.Job)"
		}
	}
	for _, kind := range []string{WorkspaceRetention, ImportCleanup} {
		steps, err := server.mount.orderedSteps(kind)
		if err != nil {
			t.Error(err)
			continue
		}
		var got []string
		for _, step := range steps {
			got = append(got, step.failure)
		}
		if !slices.Equal(got, maintenanceOrder[kind]) {
			unwired["steps:"+kind] = fmt.Sprintf("steps %q, Rust runs %q", got, maintenanceOrder[kind])
		}
	}

	for key, why := range unwired {
		if _, ok := inProgress[key]; !ok {
			t.Errorf("%s is not wired after Build: %s", key, why)
		}
	}
	for key, owner := range inProgress {
		if _, ok := unwired[key]; !ok {
			t.Errorf("%s is wired now: delete its line (%s) from inProgress", key, owner)
		}
	}
}

// atDefault says why the hook's value is still its default: nil, or a function of the package that declares
// the variable (its default closure). A mount sets a function of another package.
func atDefault(key string, value any) string {
	v := reflect.ValueOf(value)
	if v.IsNil() {
		return "nil"
	}
	declaring := "github.com/coollabsio/orbit/server/internal/" + key[:strings.LastIndex(key, ".")] + "."
	name := runtime.FuncForPC(v.Pointer()).Name()
	if strings.HasPrefix(name, declaring) {
		return "still the default " + name
	}
	return ""
}

// settableVars finds the exported package-level variables of function type in the non-test Go files under
// server/internal.
func settableVars(t *testing.T) []string {
	t.Helper()
	root := ".."
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		dir, _ := filepath.Rel(root, filepath.Dir(path))
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				value := spec.(*ast.ValueSpec)
				_, funcType := value.Type.(*ast.FuncType)
				for i, name := range value.Names {
					funcLit := false
					if i < len(value.Values) {
						_, funcLit = value.Values[i].(*ast.FuncLit)
					}
					if name.IsExported() && (funcType || funcLit) {
						found = append(found, filepath.ToSlash(dir)+"."+name.Name)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	return found
}
