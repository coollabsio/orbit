package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/assistant/catalog"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func uiToolbox() *mcp.Toolbox {
	box := mcp.NewTools(nil).Toolbox()
	registerUITools(box)
	return box
}

func testPrincipal(scopes ...apitokens.Scope) *apitokens.Principal {
	return &apitokens.Principal{TokenID: id.New(), WorkspaceID: id.New(), ProjectIDs: []id.ID{}, Scopes: scopes}
}

const validSpec = `{"root":"card","elements":{
	"card":{"type":"Card","props":{"title":"Blocked"},"children":["task","more"]},
	"task":{"type":"TaskRef","props":{"taskId":"01937a1e-0000-7000-8000-000000000001"},
		"on":{"press":{"action":"open","params":{"kind":"task","id":"01937a1e-0000-7000-8000-000000000001"}}}},
	"more":{"type":"Button","props":{"label":"Pick these"},
		"on":{"press":{"action":"reply","params":{"text":"Use these","data":{"ids":["a"]}}}}}}}`

func TestShowUIRejectsInvalidSpec(t *testing.T) {
	box := uiToolbox()
	p := testPrincipal(apitokens.TasksRead)
	out, isError, err := box.Call(context.Background(), p, "show_ui", json.RawMessage(`{"spec":`+validSpec+`}`))
	if err != nil || isError || !bytes.Contains(out, []byte(`"ok":true`)) {
		t.Fatalf("valid spec: %s, %v, %v", out, isError, err)
	}
	for name, spec := range map[string]string{
		"unknown component": `{"root":"a","elements":{"a":{"type":"Iframe","props":{}}}}`,
		"state action": `{"root":"a","elements":{"a":{"type":"Button","props":{"label":"x"},` +
			`"on":{"press":{"action":"setState","params":{"statePath":"/x","value":1}}}}}}`,
		"bad props":          `{"root":"a","elements":{"a":{"type":"Progress","props":{"value":150}}}}`,
		"missing child":      `{"root":"a","elements":{"a":{"type":"Card","props":{},"children":["b"]}}}`,
		"missing root":       `{"root":"z","elements":{"a":{"type":"Separator","props":{}}}}`,
		"children of leaf":   `{"root":"a","elements":{"a":{"type":"Text","props":{"content":"x"},"children":["a"]}}}`,
		"state":              `{"root":"a","elements":{"a":{"type":"Separator","props":{}}},"state":{}}`,
		"expression in prop": `{"root":"a","elements":{"a":{"type":"Text","props":{"content":{"$state":"/x"}}}}}`,
	} {
		if err := catalog.Validate(json.RawMessage(spec)); err == nil {
			t.Errorf("%s: Validate accepts it", name)
		}
		out, isError, err := box.Call(context.Background(), p, "show_ui", json.RawMessage(`{"spec":`+spec+`}`))
		if err != nil || !isError {
			t.Errorf("%s: show_ui = %s, %v, %v", name, out, isError, err)
		}
	}
	if !strings.Contains(catalog.Prompt, "TaskRef") || !strings.Contains(catalog.Prompt, "never invent data") {
		t.Error("the catalog prompt lacks the components or the rules")
	}
}

// A chart of tool output passes the server's check; more than 200 rows or a color from the model do not.
func TestShowUIChecksCharts(t *testing.T) {
	rows := func(n int) string {
		out := make([]string, n)
		for i := range out {
			out[i] = `{"status":"s","tasks":1}`
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	chart := func(series, rows string) json.RawMessage {
		return json.RawMessage(`{"root":"c","elements":{"c":{"type":"Chart","props":{"kind":"bar","title":"Tasks","x":"status",` +
			`"series":` + series + `,"rows":` + rows + `}}}}`)
	}
	tasks := `[{"key":"tasks","label":"Tasks"}]`
	if err := catalog.Validate(chart(tasks, rows(200))); err != nil {
		t.Fatalf("200 rows: %v", err)
	}
	if err := catalog.Validate(chart(tasks, rows(201))); err == nil {
		t.Error("201 rows accepted")
	}
	if err := catalog.Validate(chart(`[{"key":"tasks","label":"Tasks","color":"#f00"}]`, rows(2))); err == nil {
		t.Error("a series color accepted")
	}
	if !strings.Contains(catalog.Prompt, "aggregate_tasks") {
		t.Error("the prompt does not say where chart numbers come from")
	}
}

// A count from a tool result can go into a Stat or a KeyValue as a number; the free models do that.
func TestShowUITakesFiguresAsNumbers(t *testing.T) {
	spec := `{"root":"c","elements":{"c":{"type":"Card","props":{"title":"Tasks"},"children":["s","k"]},` +
		`"s":{"type":"Stat","props":{"label":"Total tasks","value":4}},` +
		`"k":{"type":"KeyValue","props":{"items":[{"label":"Done","value":1}]}}}}`
	if err := catalog.Validate(json.RawMessage(spec)); err != nil {
		t.Fatalf("numeric figures: %v", err)
	}
}

const askInput = `{"title":"New task","fields":[
	{"name":"title","label":"Title","kind":"text","required":true},
	{"name":"priority","label":"Priority","kind":"priority"},
	{"name":"size","label":"Size","kind":"select","options":[{"value":"s","label":"Small"}]},
	{"name":"labels","label":"Labels","kind":"label","projectId":"01937a1e-0000-7000-8000-000000000002"},
	{"name":"sure","label":"Sure","kind":"confirm","required":true},
	{"name":"due","label":"Due","kind":"date"}]}`

func TestAskUserAnswerValidation(t *testing.T) {
	input := json.RawMessage(askInput)
	if err := ValidateAskUserInput(input); err != nil {
		t.Fatalf("input: %v", err)
	}
	// two fields of one name would give one answer for both
	if err := ValidateAskUserInput(json.RawMessage(`{"title":"x","fields":[{"name":"a","label":"A","kind":"text"},` +
		`{"name":"a","label":"Again","kind":"date"}]}`)); err == nil {
		t.Error("two fields named a passed")
	}
	if err := ValidateAskUserInput(json.RawMessage(`{"title":"x","fields":[{"name":"a","label":"A","kind":"colour"}]}`)); err == nil {
		t.Error("an unknown kind is accepted")
	}
	if err := ValidateAnswer(input, json.RawMessage(`{"title":"Ship","priority":"high","size":"s","labels":[],"sure":false,"due":"2026-12-20"}`)); err != nil {
		t.Errorf("complete answer: %v", err)
	}
	for answer, want := range map[string]string{
		`{"priority":"high","sure":true}`:             "Title is required",
		`{"title":"  ","sure":true}`:                  "Title is required",
		`{"title":"x"}`:                               "Sure is required",
		`{"title":"x","sure":true,"priority":"asap"}`: "Priority has an invalid value",
		`{"title":"x","sure":true,"size":"xl"}`:       "Size has an invalid value",
		`{"title":"x","sure":true,"labels":"one"}`:    "Labels has an invalid value",
		`{"title":"x","sure":true,"due":"tomorrow"}`:  "Due has an invalid value",
		`{"title":"x","sure":"yes"}`:                  "Sure has an invalid value",
		`{"title":"x","sure":true,"extra":1}`:         "extra is not a field",
		`[1]`:                                         "The answer is not an object",
	} {
		if err := ValidateAnswer(input, json.RawMessage(answer)); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", answer, err, want)
		}
	}
	box := uiToolbox()
	if _, isError, err := box.Call(context.Background(), testPrincipal(apitokens.TasksRead), "ask_user", input); err != nil || !isError {
		t.Error("the server runs ask_user")
	}
}

func TestFindToolsByGroupAndQuery(t *testing.T) {
	box := uiToolbox()
	find := func(p *apitokens.Principal, args string) (struct {
		Tools []struct {
			Name, Description string
		} `json:"tools"`
		Loaded []string `json:"loaded"`
	}, bool) {
		t.Helper()
		out, isError, err := box.Call(context.Background(), p, "find_tools", json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Structured struct {
				Tools []struct {
					Name, Description string
				} `json:"tools"`
				Loaded []string `json:"loaded"`
			} `json:"structuredContent"`
		}
		if !isError {
			if err := json.Unmarshal(out, &result); err != nil {
				t.Fatal(err)
			}
		}
		return result.Structured, isError
	}
	all := testPrincipal(apitokens.TasksWrite, apitokens.DocsWrite, apitokens.MailWrite, apitokens.ChatRead)
	mail, _ := find(all, `{"group":"mail"}`)
	if len(mail.Tools) < 30 || !slices.Equal(mail.Loaded, []string{"mail"}) {
		t.Errorf("mail group = %d tools, loaded %v", len(mail.Tools), mail.Loaded)
	}
	for _, tool := range mail.Tools {
		if strings.Contains(tool.Description, "\n") || len(tool.Description) > 200 || tool.Description == "" {
			t.Errorf("%s description %q", tool.Name, tool.Description)
		}
	}
	none, _ := find(testPrincipal(apitokens.TasksRead), `{"group":"mail"}`)
	if len(none.Tools) != 0 {
		t.Errorf("a principal without mail scopes finds %d mail tools", len(none.Tools))
	}
	labels, _ := find(all, `{"query":"Label"}`)
	names := []string{}
	for _, tool := range labels.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, "create_label") || !slices.Contains(names, "create_mail_label") ||
		!slices.Contains(labels.Loaded, "planning") || !slices.Contains(labels.Loaded, "mail") {
		t.Errorf("query label = %v, loaded %v", names, labels.Loaded)
	}
	if slices.Contains(names, "ask_user") || slices.Contains(labels.Loaded, "ui") {
		t.Error("find_tools lists the UI tools")
	}
	if _, isError := find(all, `{"group":"weather"}`); !isError {
		t.Error("an unknown group is no tool error")
	}
	if _, isError := find(all, `{}`); !isError {
		t.Error("no group and no query is no tool error")
	}
}

// The embedded catalog files are what packages/assistant generates; `just assistant-catalog-check` is the gate
// in CI, this test runs it where bun is installed.
func TestCatalogFilesMatchGenerator(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun is not installed")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	cmd := exec.Command(bun, filepath.Join(root, "packages/assistant/scripts/generate.ts"), out)
	cmd.Dir = filepath.Join(root, "packages/assistant")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("generate: %v: %s", err, output)
	}
	for _, name := range []string{"catalog.schema.json", "catalog.prompt.md", "ask_user.schema.json"} {
		want, _ := os.ReadFile(filepath.Join(out, name))
		got, _ := os.ReadFile(filepath.Join("catalog", name))
		if !bytes.Equal(got, want) {
			t.Errorf("catalog/%s is stale: run bun run generate in packages/assistant", name)
		}
	}
}
