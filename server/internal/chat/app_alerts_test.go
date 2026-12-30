package chat_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

func TestAppAlertDecision(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		member := w.join("member", "member")
		channel := owner.channel("alerts", "public", member)
		member.must(403, "GET", "/apps", nil)
		pushes := 0
		previous := chat.PushChatMessage
		chat.PushChatMessage = func(*db.Database, *chat.MessageRecord) { pushes++ }
		t.Cleanup(func() { chat.PushChatMessage = previous })
		project, err := tasks.NewStore(database).CreateProject(context.Background(), w.workspace, owner.id, "Errors", "ERR", "#123456", true, "test", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		var status string
		if err = database.Pool().QueryRow("SELECT id FROM task_statuses WHERE project_id=$1 ORDER BY position LIMIT 1", project.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		endpoint := map[string]any{"id": "", "account_id": "", "channel_id": channel, "mode": "review", "title_field": "issue.title", "id_field": "issue.id", "url_field": "issue.url", "event_filter": "issue.new", "status_id": status, "assignee_id": "", "enabled": true, "sample": ""}
		command := func(action string, want int) map[string]any {
			return owner.must(want, "POST", "/apps", map[string]any{"action": action, "name": "Owlee", "endpoint": endpoint})
		}
		app := command("create", 200)
		command("create", 409)
		endpoint["account_id"] = app["id"]
		hook := command("incoming", 200)
		endpoint["id"] = hook["id"]
		send := func(secret, raw string, want int) {
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write([]byte(raw))
			req, err := http.NewRequest("POST", w.server.URL+"/api/v1/hooks/apps/"+hook["id"].(string), strings.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Owlee-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != want {
				t.Fatalf("send: got %d want %d", res.StatusCode, want)
			}
		}
		raw := `{"event":"issue.new","issue":{"title":"Bad image","id":123,"url":"https://example.com/error"}}`
		secret := hook["secret"].(string)
		send("bad", raw, 403)
		send(secret, raw+strings.Repeat(" ", 65536), 413)
		command("pause", 200)
		send(secret, raw, 404)
		command("resume", 200)
		command("listen", 200)
		send(secret, raw, 200)
		directory := owner.must(200, "GET", "/apps", nil)
		sample := objects(directory["incoming"])[0]["sample"].(string)
		if !strings.Contains(sample, "issue.title") || strings.Contains(sample, "Bad image") {
			t.Fatalf("sample: %s", sample)
		}
		send(secret, raw, 200)
		send(secret, raw, 200)
		send(secret, raw+" ", 200)
		send(secret, raw+" ", 200)
		send(secret, raw+"  ", 200)
		var occurrences int
		if err = database.Pool().QueryRow("SELECT occurrences FROM app_alerts WHERE hook_id=$1", hook["id"]).Scan(&occurrences); err != nil || occurrences != 2 {
			t.Fatalf("expected two distinct deliveries after sample capture, got %d: %v", occurrences, err)
		}
		// The new alert message notifies once; an occurrence update rewrites it in silence.
		if pushes != 1 {
			t.Fatalf("pushes: got %d want 1", pushes)
		}
		var message string
		if err = database.Pool().QueryRow("SELECT message_id FROM app_alerts WHERE hook_id=$1", hook["id"]).Scan(&message); err != nil {
			t.Fatal(err)
		}
		action := map[string]string{"block_id": "orbit-alert", "action_id": "create"}
		path := "/chat/messages/" + message + "/actions"
		member.must(403, "POST", path, action)
		done := make(chan int, 2)
		for range 2 {
			go func() { code, _ := owner.call("POST", path, action); done <- code }()
		}
		for range 2 {
			if code := <-done; code != 200 {
				t.Fatalf("click: %d", code)
			}
		}
		for _, query := range []string{"SELECT COUNT(*) FROM app_alerts WHERE state='created'", "SELECT COUNT(*) FROM tasks WHERE title='Bad image'"} {
			var count int
			if err = database.Pool().QueryRow(query).Scan(&count); err != nil || count != 1 {
				t.Fatalf("%s: %d %v", query, count, err)
			}
		}
		rotated := command("rotate", 200)
		send(secret, raw, 403)
		command("revoke", 200)
		send(rotated["secret"].(string), raw, 404)
	})
}

// A legacy service token remains a task-only credential after its app
// gets a default agent. A name match must not create another account.
func TestAppLinkKeepsServiceIdentity(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ctx, now := context.Background(), timestamp.Now()
		store := apitokens.NewStore(database)
		issued, err := store.Create(ctx, w.workspace, owner.id, "Existing sync", apitokens.Projects{All: true}, []apitokens.Scope{apitokens.TasksRead}, true, nil, "test", now)
		if err != nil {
			t.Fatal(err)
		}
		directory := owner.must(200, "GET", "/apps", nil)
		accounts := objects(directory["accounts"])
		if len(accounts) != 1 || accounts[0]["id"] != issued.ServiceAccountID.String() {
			t.Fatal("existing account missing")
		}
		agent, err := workspaces.NewStore(database, false).CreateAgent(ctx, w.workspace, owner.id, workspaces.AgentProfile{DisplayName: "Worker"}, "test", now)
		if err != nil {
			t.Fatal(err)
		}
		endpoint := map[string]any{"id": "", "account_id": issued.ServiceAccountID.String(), "channel_id": "", "mode": "review", "title_field": "", "id_field": "", "url_field": "", "event_filter": "", "status_id": "", "assignee_id": owner.id.String(), "enabled": true, "sample": ""}
		body := map[string]any{"action": "link", "name": "", "endpoint": endpoint}
		owner.must(422, "POST", "/apps", body)
		endpoint["assignee_id"] = agent.UserID.String()
		owner.must(200, "POST", "/apps", body)
		principal, err := store.Authenticate(ctx, issued.Token, nil, now)
		if err != nil || principal == nil || principal.ServiceAccount == nil || principal.ServiceAccount.ID != *issued.ServiceAccountID || principal.TokenID != issued.ID || principal.Allows(apitokens.TasksWrite) || principal.Allows(apitokens.DocsRead) {
			t.Fatalf("identity or scopes changed: %v", err)
		}
		if err = store.Revoke(ctx, w.workspace, issued.ID, owner.id, "test", now); err != nil {
			t.Fatal(err)
		}
		directory = owner.must(200, "GET", "/apps", nil)
		if objects(directory["accounts"])[0]["group"] != "Tokens disabled" {
			t.Fatal("disabled account missing")
		}
	})
}

func TestAppTaskOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		project, err := tasks.NewStore(database).CreateProject(context.Background(), w.workspace, owner.id, "Ops", "OPS", "#123456", true, "test", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		var status string
		if err = database.Pool().QueryRow("SELECT id FROM task_statuses WHERE project_id=$1 ORDER BY position LIMIT 1", project.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		endpoint := map[string]any{"id": "", "account_id": "", "channel_id": "", "mode": "automatic", "title_field": "[{{env}}] {{alerts.0.title}}", "description_template": "From {{origin}}", "id_field": "", "url_field": "", "filter_field": "alerts.0.active", "event_filter": "true", "status_id": status, "assignee_id": "", "enabled": true, "sample": "", "auth": "header", "header": "Cookie"}
		command := func(action string, want int) map[string]any {
			return owner.must(want, "POST", "/apps", map[string]any{"action": action, "name": "Monitor", "endpoint": endpoint})
		}
		endpoint["account_id"] = command("create", 200)["id"]
		command("incoming", 422)
		endpoint["header"] = "X-Request-ID"
		command("incoming", 422)
		endpoint["header"] = "X-Alert-Secret"
		for index, auth := range []string{"header", "bearer"} {
			endpoint["auth"] = auth
			hook := command("capture", 200)
			endpoint["id"] = hook["id"]
			send := func(raw string, valid bool, want int) {
				req, err := http.NewRequest("POST", w.server.URL+"/api/v1/hooks/apps/"+hook["id"].(string), strings.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				secret := hook["secret"].(string)
				if !valid {
					secret = "bad"
				}
				if auth == "bearer" {
					req.Header.Set("Authorization", "Bearer "+secret)
				} else {
					req.Header.Set("X-Alert-Secret", secret)
				}
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != want {
					t.Fatalf("%s status %d want %d", auth, res.StatusCode, want)
				}
			}
			raw := `{"alerts":[{"active":true,"title":"Down"}],"env":"prod","origin":"monitor"}`
			send(raw, false, 403)
			send(raw, true, 200)
			send(raw+" ", true, 404)
			directory := owner.must(200, "GET", "/apps", nil)
			first := objects(directory["incoming"])[0]
			if first["enabled"] != false || !strings.Contains(first["sample"].(string), "alerts.0.title") || len(objects(directory["activity"])) != index*2 {
				t.Fatal("capture must pause without creating tasks")
			}
			command("mapping", 200)
			command("resume", 200)
			send(strings.Replace(raw, "true", "false", 1), true, 200)
			send(raw+" ", true, 200)
			send(raw+" ", true, 200)
			send(raw+"  ", true, 200)
			var count int
			if err = database.Pool().QueryRow("SELECT count(*) FROM app_alerts a JOIN tasks t ON t.id=a.task_id WHERE a.hook_id=$1 AND a.message_id IS NULL AND t.title='[prod] Down' AND t.description LIKE '%From monitor%' AND t.creator_service_account_id=$2", hook["id"], endpoint["account_id"]).Scan(&count); err != nil || count != 2 {
				t.Fatalf("expected 2 distinct tasks, got %d: %v", count, err)
			}
			if len(objects(owner.must(200, "GET", "/apps", nil)["activity"])) != (index+1)*2 {
				t.Fatal("filter or deduplication failed")
			}
			command("revoke", 200)
			send(raw, true, 404)

		}
	})
}
