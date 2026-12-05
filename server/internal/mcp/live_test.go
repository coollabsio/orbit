package mcp

import (
	"context"
	"net/http"
	"os"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// TestLiveServer drives a running server with the official Go SDK client: it lists projects and creates a task.
// Set ORBIT_MCP_LIVE_URL (the /mcp URL) and ORBIT_MCP_LIVE_TOKEN (an API token with tasks:write).
func TestLiveServer(t *testing.T) {
	url, token := os.Getenv("ORBIT_MCP_LIVE_URL"), os.Getenv("ORBIT_MCP_LIVE_TOKEN")
	if url == "" {
		t.Skip("ORBIT_MCP_LIVE_URL is not set")
	}
	ctx := context.Background()
	client := sdk.NewClient(&sdk.Implementation{Name: "live-check", Version: "1"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: url,
		HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	projects, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "list_projects", Arguments: map[string]any{}})
	if err != nil || projects.IsError {
		t.Fatalf("list_projects: %v %+v", err, projects)
	}
	items := projects.StructuredContent.(map[string]any)["items"].([]any)
	project := items[0].(map[string]any)
	t.Logf("list_projects: %d projects, first %v (%v)", len(items), project["name"], project["id"])
	statuses, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "list_task_statuses",
		Arguments: map[string]any{"project_id": project["id"]}})
	if err != nil || statuses.IsError {
		t.Fatalf("list_task_statuses: %v %+v", err, statuses)
	}
	status := statuses.StructuredContent.(map[string]any)["items"].([]any)[0].(map[string]any)["id"]
	task, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "create_task", Arguments: map[string]any{
		"project_id": project["id"], "status_id": status, "title": "Created by the live MCP check"}})
	if err != nil || task.IsError {
		t.Fatalf("create_task: %v %+v", err, task)
	}
	created := task.StructuredContent.(map[string]any)
	t.Logf("create_task: %v %v %q", created["identifier"], created["id"], created["title"])
}
