package publicapi_test

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

func TestAgentChatWrite(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx, now := context.Background(), timestamp.Now()
		store := apitokens.NewStore(database)
		scopes := []apitokens.Scope{apitokens.ChatWrite}
		for _, service := range []bool{false, true} {
			if _, err := store.Create(ctx, f.workspace, f.owner, "Forbidden", apitokens.Projects{}, scopes, service, nil, "test", now); err == nil {
				t.Fatal("non-agent chat write grant")
			}
		}
		agent, err := workspaces.NewStore(database, false).CreateAgent(ctx, f.workspace, f.owner, workspaces.AgentProfile{DisplayName: "Worker"}, "test", now)
		if err != nil {
			t.Fatal(err)
		}
		issued, err := store.CreateForAgent(ctx, f.workspace, f.owner, agent.UserID, "Worker", apitokens.Projects{}, scopes, nil, "test", now)
		if err != nil {
			t.Fatal(err)
		}
		caller := client{f: f, token: issued.Token}
		dm := func(user id.ID) string {
			c, err := chat.NewStore(database).OpenDm(ctx, f.workspace, f.owner, []id.ID{user})
			if err != nil {
				t.Fatal(err)
			}
			return f.base + "/chat/conversations/" + c.Value.ID.String() + "/messages"
		}
		channel, err := chat.NewStore(database).CreateChannel(ctx, f.workspace, f.owner, chat.ChannelCreate{Name: "replies", Kind: chat.KindPrivate, MemberIDs: []id.ID{agent.UserID}})
		if err != nil {
			t.Fatal(err)
		}
		channelPath := f.base + "/chat/conversations/" + channel.Value.ID.String() + "/messages"
		if r := caller.call("POST", channelPath, `{"body":"Ready","nonce":"1"}`); r.status != 200 || r.body["author_id"] != agent.UserID.String() {
			t.Fatal(r.raw)
		}
		if _, err := database.Pool().ExecContext(ctx, "UPDATE instance_settings SET chat_message_max_chars = 5 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		if r := caller.call("POST", channelPath, `{"body":"Too long","nonce":"long"}`); r.status != 400 {
			t.Fatalf("too long %d %s", r.status, r.raw)
		}
		if _, err := database.Pool().ExecContext(ctx, "UPDATE instance_settings SET chat_message_max_chars = 20000 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		path := dm(agent.UserID)
		body := `{"body":"Working","nonce":"1"}`
		if r := caller.call("POST", dm(f.member), body); r.status != 404 {
			t.Fatalf("private DM %d", r.status)
		}
		if r := f.token(f.owner, nil, apitokens.ChatRead).call("POST", path, body); r.status != 403 {
			t.Fatalf("read-only %d", r.status)
		}
		sent := caller.call("POST", path, body)
		if sent.status != 200 || sent.body["author_id"] != agent.UserID.String() {
			t.Fatal(sent.raw)
		}
		if retry := caller.call("POST", path, body); retry.body["id"] != sent.body["id"] {
			t.Fatal(retry.raw)
		}
		reply := caller.call("POST", path, `{"body":"Done","nonce":"2","thread_root_id":"`+sent.body["id"].(string)+`"}`)
		if reply.status != 200 || reply.body["thread_root_id"] != sent.body["id"] {
			t.Fatal(reply.raw)
		}
	})
}
