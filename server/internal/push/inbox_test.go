package push

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// notification inserts an inbox notification from the owner to recipient.
func (f *fixture) notification(recipient id.ID, kind string, taskID *id.ID, github ...any) id.ID {
	f.t.Helper()
	notificationID := id.New()
	repository, number, login, state := any(nil), any(nil), any(nil), any(nil)
	if len(github) == 4 {
		repository, number, login, state = github[0], github[1], github[2], github[3]
	}
	f.exec("INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, task_id, dedupe_key, "+
		"created_at, github_repository, github_pull_number, github_actor_login, github_review_state) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8, $9, $10, $11)",
		notificationID, f.ws, recipient, f.owner, kind, taskID, id.New().String(), repository, number, login, state)
	return notificationID
}

// task inserts a task in a new project, private or not.
func (f *fixture) task(title string, private bool) id.ID {
	f.t.Helper()
	project, status, task, now := id.New(), id.New(), id.New(), timestamp.Now()
	key := strings.ToUpper(project.String()[len(project.String())-4:])
	f.exec("INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at) "+
		"VALUES ($1, $2, 'Project', $3, '#112233', $4, $5, $6)", project, f.ws, "P"+key, flag(private), now, now)
	f.exec("INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'Todo', '', '#000000', 'unstarted', 0, $4, $5)",
		status, f.ws, project, now, now)
	f.exec("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8)", task, f.ws, project, status, title, f.owner, now, now)
	return task
}

func (f *fixture) pushedAt(notificationID id.ID) *int64 {
	f.t.Helper()
	var pushed *int64
	if err := f.database.Pool().QueryRow("SELECT pushed_at FROM notifications WHERE id = $1", notificationID).Scan(&pushed); err != nil {
		f.t.Fatal(err)
	}
	return pushed
}

func TestInboxNotificationsArePushedOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		f.subscribe(adaTok, "https://web.push.apple.com/ada")
		task := f.task("Ship the parser", false)
		f.notification(ada, "task_assigned", &task)
		// A task in a private project ada is not in: claimed and dropped.
		hidden := f.notification(ada, "task_assigned", id.Ptr(f.task("Secret", true)))

		// Every server runs the inbox loop: two passes at once push the notification once.
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				if _, err := f.push.PushInbox(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		sent := f.sender.take()
		if len(sent) != 1 {
			t.Fatalf("sent %v", sent)
		}
		payload := sent[0].payload
		if payload["title"] != "Owner assigned you a task" || payload["body"] != "Ship the parser" ||
			payload["url"] != "/activity" || payload["icon"] != nil || payload["sound"] != "mention" ||
			!strings.HasPrefix(payload["tag"].(string), "inbox:") {
			t.Fatalf("payload %v", payload)
		}
		if f.pushedAt(hidden) == nil {
			t.Fatal("the hidden notification was not claimed")
		}
		if n, err := f.push.PushInbox(ctx); err != nil || n != 0 {
			t.Fatalf("second pass: %d %v", n, err)
		}
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed again")
		}
	})
}

func TestGithubNoticesArePushedWithALinkToThePullRequestAndCanBeTurnedOff(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		f.subscribe(adaTok, "https://web.push.apple.com/ada")
		cases := []struct{ kind, state, title string }{
			{"github_review", "approved", "octo approved your pull request"},
			{"github_review", "changes_requested", "octo requested changes"},
			{"github_review", "commented", "octo commented on your pull request"},
			{"github_review_requested", "", "octo asked for your review"},
			{"github_merged", "", "octo merged your pull request"},
		}
		for _, c := range cases {
			var state any
			if c.state != "" {
				state = c.state
			}
			f.notification(ada, c.kind, nil, "acme/repo", int64(12), "octo", state)
			if _, err := f.push.PushInbox(ctx); err != nil {
				t.Fatal(err)
			}
			sent := f.sender.take()
			if len(sent) != 1 || sent[0].payload["title"] != c.title || sent[0].payload["body"] != "acme/repo#12" ||
				sent[0].payload["url"] != "/tasks/pulls/acme/repo/12" {
				t.Fatalf("%s %s: %v", c.kind, c.state, sent)
			}
		}
		prefs := map[string]any{"direct_messages": true, "chat_mentions": true, "thread_replies": true,
			"channel_messages": true, "task_assigned": true, "mentions": true, "github": false}
		if status, _ := f.call("PUT", "/api/v1/notification-preferences", adaTok, prefs); status != 200 {
			t.Fatalf("prefs %d", status)
		}
		f.notification(ada, "github_merged", nil, "acme/repo", int64(12), "octo", nil)
		if _, err := f.push.PushInbox(ctx); err != nil {
			t.Fatal(err)
		}
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed a GitHub notice that is off")
		}
	})
}

// Several servers on one Postgres database each run the inbox loop: every notification is pushed exactly once.
func TestTwoServersOnOnePostgresPushEachNotificationOnce(t *testing.T) {
	server := os.Getenv("ORBIT_TEST_POSTGRES_URL")
	if server == "" {
		t.Skip("needs ORBIT_TEST_POSTGRES_URL: two servers share a Postgres database")
	}
	t.Run("postgres", func(t *testing.T) {
		first, second := sharedPostgres(t, server)
		f := newFixture(t, first)
		other := WithSender(second, f.sender)
		if other == f.push {
			t.Fatal("one service for both servers")
		}
		users := make([]id.ID, 5)
		for i := range users {
			var token string
			users[i], token = f.member(fmt.Sprintf("user%d", i))
			f.subscribe(token, fmt.Sprintf("https://fcm.googleapis.com/fcm/send/%d", i))
		}
		const count = 230 // more than two batches
		for i := range count {
			f.notification(users[i%len(users)], "github_merged", nil, "acme/repo", int64(i), "octo", nil)
		}
		var wg sync.WaitGroup
		for _, service := range []*Service{f.push, other} {
			wg.Go(func() {
				for {
					n, err := service.PushInbox(context.Background())
					if err != nil {
						t.Error(err)
						return
					}
					if n == 0 {
						return
					}
				}
			})
		}
		wg.Wait()
		sent := f.sender.take()
		tags := map[string]int{}
		for _, s := range sent {
			tags[s.payload["tag"].(string)]++
		}
		if len(sent) != count || len(tags) != count {
			t.Fatalf("%d pushes for %d notifications (%d distinct)", len(sent), count, len(tags))
		}
	})
}

// The inbox loop logs a database error and tries again on its next round: it never stops the server.
func TestTheInboxLoopSurvivesDatabaseErrors(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		previous := inboxInterval
		inboxInterval = 20 * time.Millisecond
		defer func() { inboxInterval = previous }()
		ada, adaTok := f.member("ada")
		f.subscribe(adaTok, "https://web.push.apple.com/ada")
		f.exec("ALTER TABLE user_avatars RENAME TO user_avatars_away")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- f.push.RunInboxService(ctx) }()
		f.notification(ada, "github_merged", nil, "acme/repo", int64(1), "octo", nil)
		time.Sleep(100 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("the loop ended: %v", err)
		default:
		}
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed while the query fails")
		}
		f.exec("ALTER TABLE user_avatars_away RENAME TO user_avatars")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			f.sender.mu.Lock()
			n := len(f.sender.sent)
			f.sender.mu.Unlock()
			if n > 0 {
				break
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("the loop ended with %v", err)
		}
		if sent := f.sender.take(); len(sent) != 1 {
			t.Fatalf("after the repair: %v", sent)
		}
	})
}

// chatFixture adds a channel with members to a fixture, as rows.
type chatFixture struct {
	*fixture
	conversation id.ID
}

func (f *fixture) conversation(kind, name string, members map[id.ID]string) chatFixture {
	f.t.Helper()
	conversationID, now := id.New(), timestamp.Now()
	var dmKey any
	if kind == "dm" {
		dmKey = conversationID.String()
	}
	f.exec("INSERT INTO chat_conversations (id, workspace_id, kind, name, dm_key, created_by, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", conversationID, f.ws, kind, name, dmKey, f.owner, now, now)
	for userID, notify := range members {
		f.exec("INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, joined_at) VALUES ($1, $2, $3, $4, $5)",
			conversationID, userID, f.ws, notify, now)
	}
	return chatFixture{f, conversationID}
}

// message inserts a message by author with these mentions and returns its record.
func (c chatFixture) message(author id.ID, body string, mentioned ...id.ID) *chat.MessageRecord {
	c.t.Helper()
	messageID := id.New()
	c.exec("INSERT INTO chat_messages (id, conversation_id, kind, author_id, body, created_at) VALUES ($1, $2, 'message', $3, $4, $5)",
		messageID, c.conversation, author, body, timestamp.Now())
	for _, userID := range mentioned {
		c.exec("INSERT INTO chat_message_mentions (message_id, user_id, conversation_id, in_main) VALUES ($1, $2, $3, 1)",
			messageID, userID, c.conversation)
	}
	return &chat.MessageRecord{ID: messageID, ConversationID: c.conversation, AuthorID: author, Body: body,
		Mentions: chat.MentionsRecord{UserIDs: mentioned}}
}

func (f *fixture) pushedTo(endpoint string, sent []sent) map[string]any {
	for _, s := range sent {
		if s.endpoint == endpoint {
			return s.payload
		}
	}
	return nil
}

func TestAChatMessageIsPushedToTheMembersItIsFor(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		bob, bobTok := f.member("bob")
		guest := testdb.User(t, database, "guest@example.com")
		f.exec("UPDATE users SET display_name = 'guest' WHERE id = $1", guest)
		testdb.Member(t, database, f.ws, guest, "guest")
		guestTok := testdb.Session(t, database, guest)
		endpoint := func(userID id.ID) string { return "https://fcm.googleapis.com/fcm/send/" + userID.String() }
		for userID, token := range map[id.ID]string{ada: adaTok, bob: bobTok, guest: guestTok, f.owner: f.ownerTok} {
			f.subscribe(token, endpoint(userID))
		}
		f.exec("INSERT INTO user_avatars (user_id, mime_type, bytes, updated_at) VALUES ($1, 'image/png', $2, 7)", f.owner, []byte{0x89})
		general := f.conversation("public", "town", map[id.ID]string{f.owner: "mentions", ada: "mentions", bob: "mentions"})
		secret := f.conversation("private", "secret", map[id.ID]string{f.owner: "mentions"})
		send := func(message *chat.MessageRecord) []sent {
			t.Helper()
			if err := f.push.ChatMessageNow(ctx, message); err != nil {
				t.Fatal(err)
			}
			return f.sender.take()
		}

		// A plain channel message at the default level ("mentions"): nobody.
		if sent := send(general.message(f.owner, "hello")); len(sent) != 0 {
			t.Fatalf("plain: %v", sent)
		}
		// A mention: that member only, with the name in place of the token; never the author.
		body := fmt.Sprintf("<@%s> can you check\nthe <#%s> import?", ada, general.conversation)
		sent := send(general.message(f.owner, body, ada))
		want := fmt.Sprintf(`{"body":"@ada can you check the #town import?","icon":"/api/v1/users/%s/avatar?v=7",`+
			`"sound":"mention","tag":"chat:%s","title":"Owner in #town","url":"/chat/%s"}`, f.owner, general.conversation,
			general.conversation)
		if len(sent) != 1 || sent[0].endpoint != endpoint(ada) || jsonText(sent[0].payload) != want {
			t.Fatalf("mention: %v", sent)
		}
		// A token gets a name only for a member the message mentions and a public channel of the workspace.
		body = fmt.Sprintf("<@%s> see <#%s> and <#%s>, ask <@%s> <!here> <x>", ada, secret.conversation, general.conversation, id.New())
		if sent := send(general.message(f.owner, body, ada)); len(sent) != 1 ||
			sent[0].payload["body"] != "@ada see #channel and #town, ask @someone @here <x>" {
			t.Fatalf("names: %v", sent)
		}

		// Bob set the channel to "all": every message. Ada muted it: not even a mention.
		f.exec("UPDATE chat_members SET notify = 'all' WHERE user_id = $1", bob)
		f.exec("UPDATE chat_members SET notify = 'muted' WHERE user_id = $1", ada)
		sent = send(general.message(f.owner, fmt.Sprintf("<@%s> again", ada), ada))
		if len(sent) != 1 || sent[0].endpoint != endpoint(bob) || sent[0].payload["sound"] != "message" {
			t.Fatalf("levels: %v", sent)
		}
		// A sticker alone has a text all the same; a file alone too.
		sticker := general.message(f.owner, "")
		sticker.StickerID = id.Ptr(id.New())
		if sent := send(sticker); len(sent) != 1 || sent[0].payload["body"] != "Sticker" {
			t.Fatalf("sticker: %v", sent)
		}
		klipySticker := general.message(f.owner, "")
		klipySticker.Media = &chat.MessageMediaRecord{Kind: klipy.Sticker, URL: "https://static.klipy.com/s.webp",
			Width: 64, Height: 64}
		if sent := send(klipySticker); len(sent) != 1 || sent[0].payload["body"] != "Sticker" {
			t.Fatalf("KLIPY sticker: %v", sent)
		}
		gif := general.message(f.owner, "")
		gif.Media = &chat.MessageMediaRecord{Kind: klipy.Gif, URL: "https://static.klipy.com/g.webp", Width: 64,
			Height: 64}
		if sent := send(gif); len(sent) != 1 || sent[0].payload["body"] != "Sent a GIF" {
			t.Fatalf("gif: %v", sent)
		}
		file := general.message(f.owner, " ")
		file.Attachments = []chat.ChatFileRecord{{}}
		if sent := send(file); len(sent) != 1 || sent[0].payload["body"] != "Sent a file" {
			t.Fatalf("file: %v", sent)
		}

		// A reply in a thread: its followers, not a channel set to "all".
		root := general.message(ada, "root")
		f.exec("UPDATE chat_members SET notify = 'mentions' WHERE user_id = $1", ada)
		f.exec("INSERT INTO chat_thread_members (root_id, user_id, workspace_id, conversation_id, following) VALUES ($1, $2, $3, $4, 1)",
			root.ID, ada, f.ws, general.conversation)
		reply := general.message(f.owner, "reply")
		reply.ThreadRootID = &root.ID
		sent = send(reply)
		if len(sent) != 1 || sent[0].endpoint != endpoint(ada) ||
			sent[0].payload["url"] != fmt.Sprintf("/chat/%s?thread=%s", general.conversation, root.ID) ||
			sent[0].payload["sound"] != "message" {
			t.Fatalf("reply: %v", sent)
		}
		// A deleted message notifies nobody.
		deleted := general.message(f.owner, fmt.Sprintf("<@%s>", bob), bob)
		deleted.Deleted = true
		f.push.ChatMessage(deleted)
		time.Sleep(50 * time.Millisecond)
		if sent := f.sender.take(); len(sent) != 0 {
			t.Fatalf("deleted: %v", sent)
		}

		// A guest does not see public channels: its push names none.
		shared := f.conversation("private", "shared", map[id.ID]string{f.owner: "mentions", ada: "mentions", guest: "mentions"})
		sent = send(shared.message(f.owner, fmt.Sprintf("<@%s> <@%s> see <#%s>", ada, guest, general.conversation), ada, guest))
		if f.pushedTo(endpoint(ada), sent)["body"] != "@ada @guest see #town" ||
			f.pushedTo(endpoint(guest), sent)["body"] != "@ada @guest see #channel" {
			t.Fatalf("guest: %v", sent)
		}

		// A DM is titled with the author; an integration's message names it, has no picture and reaches the author.
		dm := f.conversation("dm", "", map[id.ID]string{f.owner: "mentions", ada: "mentions"})
		if sent := send(dm.message(f.owner, "hi")); len(sent) != 1 || sent[0].payload["title"] != "Owner" ||
			sent[0].endpoint != endpoint(ada) {
			t.Fatalf("dm: %v", sent)
		}
		bot := dm.message(f.owner, "deployed")
		bot.Bot = &chat.BotRecord{Kind: chat.BotWebhook, WebhookID: new(id.New()), Name: "CI"}
		sent = send(bot)
		if len(sent) != 2 || f.pushedTo(endpoint(f.owner), sent)["title"] != "CI" || f.pushedTo(endpoint(ada), sent)["icon"] != nil {
			t.Fatalf("bot: %v", sent)
		}
		// The assistant's answer is news for its asker, who is its author.
		answer := dm.message(f.owner, "Two tasks are due")
		answer.Bot = &chat.BotRecord{Kind: chat.BotAssistant, Name: chat.AssistantName}
		sent = send(answer)
		if len(sent) != 2 || f.pushedTo(endpoint(f.owner), sent)["title"] != "Orbit" {
			t.Fatalf("assistant: %v", sent)
		}
	})
}

// receiver is a browser's subscription keys, and the decryption of what the server sends to it (RFC 8291).
type receiver struct {
	key  *ecdh.PrivateKey
	auth []byte
}

func (r receiver) decrypt(t *testing.T, body []byte) []byte {
	t.Helper()
	if len(body) < 86 || binary.BigEndian.Uint32(body[16:20]) != 4096 || body[20] != 65 {
		t.Fatalf("header of %x", body[:min(len(body), 86)])
	}
	salt, senderPublic, sealed := body[:16], body[21:86], body[86:]
	sender, err := ecdh.P256().NewPublicKey(senderPublic)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := r.key.ECDH(sender)
	info := append(append([]byte("WebPush: info\x00"), r.key.PublicKey().Bytes()...), senderPublic...)
	input, _ := hkdf.Key(sha256.New, shared, r.auth, string(info), 32)
	key, _ := hkdf.Key(sha256.New, input, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, input, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	record, err := gcm.Open(nil, nonce, sealed, nil)
	if err != nil || record[len(record)-1] != 2 {
		t.Fatalf("open: %v", err)
	}
	return record[:len(record)-1]
}

// The real sender against a local push service: the browser can read the message, and the push service sees
// who sends it.
func TestTheWebPushSenderEncryptsForTheBrowserAndSignsForThePushService(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		type request struct {
			path   string
			header http.Header
			body   []byte
		}
		var mu sync.Mutex
		var requests []request
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			requests = append(requests, request{r.URL.Path, r.Header.Clone(), body})
			mu.Unlock()
			switch r.URL.Path {
			case "/gone":
				w.WriteHeader(http.StatusGone)
			case "/busy":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/moved":
				http.Redirect(w, r, "/ok", http.StatusMovedPermanently)
			default:
				w.WriteHeader(http.StatusCreated)
			}
		}))
		defer server.Close()
		sender := NewWebPushSender()
		sender.allowed = func(endpoint string) bool { return strings.HasPrefix(endpoint, server.URL+"/") }
		service := WithSender(database, sender)
		owner := testdb.User(t, database, "owner@example.com")
		testdb.Session(t, database, owner)
		ctx := context.Background()
		var sessionID id.ID
		_ = database.Pool().QueryRow("SELECT id FROM sessions WHERE user_id = $1", owner).Scan(&sessionID)
		browser, _ := ecdh.P256().GenerateKey(rand.Reader)
		auth := make([]byte, 16)
		_, _ = rand.Read(auth)
		r := receiver{browser, auth}
		subscribe := func(path string) {
			if _, err := service.Subscribe(ctx, owner, sessionID, server.URL+path, base64URL.EncodeToString(browser.PublicKey().Bytes()),
				base64URL.EncodeToString(auth), "Browser", timestamp.Now()); err != nil {
				t.Fatal(err)
			}
		}
		subscribe("/ok")
		notice := testNotice()
		if n, err := service.Push(ctx, owner, notice); err != nil || n != 1 {
			t.Fatalf("push: %d %v", n, err)
		}
		mu.Lock()
		got := requests[0]
		mu.Unlock()
		if string(r.decrypt(t, got.body)) != `{"title":"Ada","body":"Hello","url":"/chat/1","tag":"chat:1","sound":"mention","icon":"/api/v1/users/1/avatar?v=2"}` {
			t.Fatalf("payload %s", r.decrypt(t, got.body))
		}
		if got.header.Get("TTL") != "86400" || got.header.Get("Content-Encoding") != "aes128gcm" ||
			got.header.Get("Content-Type") != "application/octet-stream" {
			t.Fatalf("headers %v", got.header)
		}
		publicKey, _ := service.PublicKey(ctx)
		token, named, _ := strings.Cut(strings.TrimPrefix(got.header.Get("Authorization"), "vapid t="), ", k=")
		key := storedKey(t, database)
		_, claims := verifyES256(t, token, &key.PublicKey)
		expires := claims["exp"].(float64) - float64(time.Now().Unix())
		if named != publicKey || claims["aud"] != server.URL || claims["sub"] != "mailto:orbit@localhost.invalid" ||
			expires < 12*3600-60 || expires > 12*3600+1 {
			t.Fatalf("vapid %s claims %v", named, claims)
		}

		// An ended subscription goes; a busy service gets the push twice and counts one failure; a redirect is not
		// followed.
		for _, path := range []string{"/gone", "/busy", "/moved"} {
			subscribe(path)
		}
		mu.Lock()
		requests = nil
		mu.Unlock()
		if n, err := service.Push(ctx, owner, notice); err != nil || n != 1 {
			t.Fatalf("second push: %d %v", n, err)
		}
		paths := map[string]int{}
		mu.Lock()
		defer mu.Unlock()
		for _, request := range requests {
			paths[request.path]++
		}
		if paths["/ok"] != 1 || paths["/gone"] != 1 || paths["/busy"] != 2 || paths["/moved"] != 1 {
			t.Fatalf("requests %v", paths)
		}
		rows := map[string]int64{}
		list, _ := database.Pool().Query("SELECT endpoint, failures FROM push_subscriptions")
		for list.Next() {
			var endpoint string
			var failures int64
			_ = list.Scan(&endpoint, &failures)
			rows[strings.TrimPrefix(endpoint, server.URL)] = failures
		}
		list.Close()
		if _, ok := rows["/gone"]; ok || rows["/busy"] != 1 || rows["/moved"] != 1 || rows["/ok"] != 0 {
			t.Fatalf("rows %v", rows)
		}
	})
}

// sharedPostgres is one new migrated Postgres database opened twice with shared access, as two servers of a
// cluster open it; it is dropped when the test ends.
func sharedPostgres(t *testing.T, server string) (*db.Database, *db.Database) {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("go_d6_push_shared_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' "+
		"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"); err != nil {
		t.Fatal(err)
	}
	var opened []*db.Database
	t.Cleanup(func() {
		for _, database := range opened {
			database.Close()
		}
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	for range 2 {
		config := db.NewConfig(t.TempDir() + "/orbit.sqlite")
		config.PostgresURL = server[:strings.LastIndex(server, "/")+1] + name
		config.Access = db.Shared
		database, err := db.Open(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		opened = append(opened, database)
	}
	runner, err := db.Embedded("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(ctx, opened[0]); err != nil {
		t.Fatal(err)
	}
	return opened[0], opened[1]
}

// An automation's notices go to its owner (who is also their actor), with the automation's name, and open its
// run's conversation in the assistant. They follow the mentions switch.
func TestAutomationNoticesArePushedToTheirOwner(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		f.subscribe(adaTok, "https://web.push.apple.com/ada")
		conv := id.New()
		f.exec("INSERT INTO assistant_conversations (id, workspace_id, user_id, title, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'Weekly summary — 21 Dec 2026', 1, 1)", conv, f.ws, ada)
		cases := []struct {
			notice string
			conv   any
			detail any
			title  string
			body   string
			url    string
		}{
			{"answered", conv, "You finished 4 tasks.", "Weekly summary", "You finished 4 tasks.", "/activity?assistant=" + conv.String()},
			{"approval", conv, "Waiting for your approval to send mail.", "Weekly summary needs your approval",
				"Waiting for your approval to send mail.", "/activity?assistant=" + conv.String()},
			{"question", conv, nil, "Weekly summary has a question", "Open it to answer.", "/activity?assistant=" + conv.String()},
			{"turned_off", nil, "The AI key was refused.", "Weekly summary was turned off", "The AI key was refused.",
				"/profile/assistant"},
		}
		for _, c := range cases {
			f.exec("INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, dedupe_key, created_at, "+
				"assistant_conversation_id, assistant_notice, assistant_title, assistant_detail) "+
				"VALUES ($1, $2, $3, $3, 'assistant', $4, 1, $5, $6, 'Weekly summary', $7)",
				id.New(), f.ws, ada, id.New().String(), c.conv, c.notice, c.detail)
			if _, err := f.push.PushInbox(ctx); err != nil {
				t.Fatal(err)
			}
			sent := f.sender.take()
			if len(sent) != 1 || sent[0].payload["title"] != c.title || sent[0].payload["body"] != c.body ||
				sent[0].payload["url"] != c.url {
				t.Fatalf("%s: %v", c.notice, sent)
			}
		}
	})
}
