package chat_test

// c2_apps_test.go: two-way integrations on a channel webhook: message events sent to the
// request URL, replies in a thread with thread_ts, and reads of the channel with the webhook's secret.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// c2Received is one request the integration's receiver got.
type c2Received struct {
	header http.Header
	body   []byte
}

// c2Receiver is a local receiver on 127.0.0.1 that answers 200 and passes on each request; it returns the
// request URL.
func c2Receiver(t *testing.T) (string, chan c2Received) {
	t.Helper()
	received := make(chan c2Received, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method == "POST" && r.URL.Path == "/events" {
			received <- c2Received{r.Header.Clone(), body}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/events", received
}

// c2NextEvent is the next event the receiver got, after a check of its signature.
func c2NextEvent(t *testing.T, received chan c2Received, signingSecret string) map[string]any {
	t.Helper()
	var got c2Received
	select {
	case got = <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5 seconds")
	}
	if got.header.Get("Content-Type") != "application/json" {
		t.Fatalf("content type %q", got.header.Get("Content-Type"))
	}
	timestamp := got.header.Get("X-Slack-Request-Timestamp")
	mac := hmac.New(sha256.New, []byte(signingSecret))
	mac.Write([]byte("v0:" + timestamp + ":"))
	mac.Write(got.body)
	if want := "v0=" + hex.EncodeToString(mac.Sum(nil)); got.header.Get("X-Slack-Signature") != want {
		t.Fatalf("signature %q, want %q", got.header.Get("X-Slack-Signature"), want)
	}
	var event map[string]any
	if err := json.Unmarshal(got.body, &event); err != nil {
		t.Fatal(err)
	}
	return event
}

// c2Webhook makes a webhook named name in the conversation: (webhook id, URL path with the secret, secret).
func (u user) c2Webhook(conversation, name string) (string, string, string) {
	u.w.t.Helper()
	created := u.must(http.StatusCreated, "POST", "/chat/conversations/"+conversation+"/webhooks",
		map[string]any{"name": name})
	url := created["url"].(string)
	secret := url[strings.LastIndex(url, "/")+1:]
	return created["webhook"].(map[string]any)["id"].(string), c2Path(u.w.t, url), secret
}

func (u user) c2SetEvents(conversation, webhook string, requestURL any, events bool) map[string]any {
	u.w.t.Helper()
	return u.must(http.StatusOK, "PUT", "/chat/conversations/"+conversation+"/webhooks/"+webhook+"/interactivity",
		map[string]any{"request_url": requestURL, "events": events})
}

// c2PostHook posts payload to an incoming webhook path, with no session.
func (w *world) c2PostHook(path string, payload any) int {
	w.t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		w.t.Fatal(err)
	}
	request, err := http.NewRequest("POST", w.server.URL+path, strings.NewReader(string(encoded)))
	if err != nil {
		w.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	status, _, _ := c2Do(w.t, request)
	return status
}

// c2ReadHook reads the channel of a webhook with its secret.
func (w *world) c2ReadHook(webhook, secret, query string) (int, map[string]any) {
	w.t.Helper()
	request, err := http.NewRequest("GET", w.server.URL+"/api/v1/hooks/chat/"+webhook+"/messages"+query, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	status, _, body := c2Do(w.t, request)
	decoded := map[string]any{}
	_ = json.Unmarshal(body, &decoded)
	return status, decoded
}

func c2Find(items []map[string]any, field string, value any) map[string]any {
	for _, item := range items {
		if item[field] == value {
			return item
		}
	}
	return nil
}

func TestC2AnAppGetsMentionsAndAnswersInTheThread(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ana := w.c2Join("Ana", "member")
		general := a1General(owner)
		webhook, url, secret := owner.c2Webhook(general, "Assistant")
		requestURL, received := c2Receiver(t)
		record := owner.c2SetEvents(general, webhook, requestURL, true)
		a1Eq(t, "events", record["events"], true)
		signingSecret := owner.must(http.StatusOK, "GET",
			"/chat/conversations/"+general+"/webhooks/"+webhook+"/signing-secret", nil)["signing_secret"].(string)

		root := ana.send(general, "@assistant sum up the launch")["id"].(string)
		event := c2NextEvent(t, received, signingSecret)
		a1Eq(t, "type", event["type"], "event_callback")
		a1Eq(t, "api_app_id", event["api_app_id"], webhook)
		a1Eq(t, "team_id", event["team_id"], w.workspace.String())
		inner := event["event"].(map[string]any)
		a1Eq(t, "event type", inner["type"], "app_mention")
		a1Eq(t, "channel", inner["channel"], general)
		a1Eq(t, "user", inner["user"], ana.id.String())
		a1Eq(t, "user name", inner["user_profile"].(map[string]any)["name"], "Ana")
		a1Eq(t, "ts", inner["ts"], root)
		if _, ok := inner["thread_ts"]; ok {
			t.Fatalf("a root has a thread_ts: %v", inner)
		}

		reply := ana.send(general, "also the budget", map[string]any{"thread_root_id": root})["id"].(string)
		inner = c2NextEvent(t, received, signingSecret)["event"].(map[string]any)
		a1Eq(t, "reply type", inner["type"], "message")
		a1Eq(t, "reply ts", inner["ts"], reply)
		a1Eq(t, "reply thread_ts", inner["thread_ts"], root)

		// The integration reads the thread, then answers in it.
		status, thread := w.c2ReadHook(webhook, secret, "?thread_ts="+root)
		a1Eq(t, "thread status", status, http.StatusOK)
		messages := objects(thread["messages"])
		a1Eq(t, "thread length", len(messages), 1)
		a1Eq(t, "thread text", messages[0]["text"], "also the budget")
		a1Eq(t, "thread username", messages[0]["username"], "Ana")

		a1Eq(t, "bot reply", w.c2PostHook(url, map[string]any{"text": "Here is the summary", "thread_ts": root}),
			http.StatusOK)
		_, thread = w.c2ReadHook(webhook, secret, "?thread_ts="+root)
		replies := objects(thread["messages"])
		a1Eq(t, "replies", len(replies), 2)
		a1Eq(t, "bot text", replies[1]["text"], "Here is the summary")
		a1Eq(t, "bot_id", replies[1]["bot_id"], webhook)
		a1Eq(t, "bot username", replies[1]["username"], "Assistant")
		a1Eq(t, "bot thread_ts", replies[1]["thread_ts"], root)

		// The channel shows the root with two replies, and the bot's reply is not a channel message.
		_, channel := w.c2ReadHook(webhook, secret, "")
		rows := objects(channel["messages"])
		rootRow := c2Find(rows, "ts", root)
		if rootRow == nil {
			t.Fatalf("the root is not in the channel: %v", rows)
		}
		a1Eq(t, "reply_count", rootRow["reply_count"], float64(2))
		a1Eq(t, "root thread_ts", rootRow["thread_ts"], root)
		if c2Find(rows, "text", "Here is the summary") != nil {
			t.Fatalf("the bot's reply is a channel message: %v", rows)
		}

		// The thread summary under the root names the bot, not the member who set it up.
		page := ana.must(http.StatusOK, "GET", "/chat/conversations/"+general+"/messages", nil)
		summary := c2Find(objects(page["items"]), "id", root)
		a1Eq(t, "last reply bot", summary["last_reply"].(map[string]any)["bot_name"], "Assistant")
		a1Eq(t, "last reply bot kind", summary["last_reply"].(map[string]any)["bot_kind"], "webhook")
		a1Eq(t, "reply_user_ids", summary["reply_user_ids"], []any{ana.id.String()})

		// The member who set the webhook up does not follow the thread the bot answered in; the root's author
		// does.
		if followed := owner.list("GET", "/chat/threads"); len(followed) != 0 {
			t.Fatalf("the owner follows %v", followed)
		}
		if followed := ana.list("GET", "/chat/threads"); len(followed) != 1 {
			t.Fatalf("Ana follows %v", followed)
		}

		// The integration's own message sends no event.
		select {
		case got := <-received:
			t.Fatalf("an event for the bot's message: %s", got.body)
		case <-time.After(300 * time.Millisecond):
		}
	})
}

func TestC2OnlyAWebhookWithEventsReadsItsChannel(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ana := w.c2Join("Ana", "member")
		general := a1General(owner)
		webhook, url, secret := owner.c2Webhook(general, "CI")
		root := ana.send(general, "hello")["id"].(string)

		// A post-only webhook: its URL may sit in a CI config, so it reads nothing.
		status, body := w.c2ReadHook(webhook, secret, "")
		a1Eq(t, "post-only read", status, http.StatusNotFound)
		a1Eq(t, "post-only code", body["code"], "webhook_not_found")

		// Buttons alone do not let it read either.
		requestURL, _ := c2Receiver(t)
		record := owner.c2SetEvents(general, webhook, requestURL, false)
		a1Eq(t, "events off", record["events"], false)
		status, _ = w.c2ReadHook(webhook, secret, "")
		a1Eq(t, "buttons-only read", status, http.StatusNotFound)

		owner.c2SetEvents(general, webhook, requestURL, true)
		status, channel := w.c2ReadHook(webhook, secret, "")
		a1Eq(t, "events read", status, http.StatusOK)
		if c2Find(objects(channel["messages"]), "ts", root) == nil {
			t.Fatalf("the root is not read: %v", channel)
		}
		status, _ = w.c2ReadHook(webhook, "wrong-secret", "")
		a1Eq(t, "wrong secret", status, http.StatusNotFound)
		// The secret counts only after "Bearer ".
		bare, err := http.NewRequest("GET", w.server.URL+"/api/v1/hooks/chat/"+webhook+"/messages", nil)
		if err != nil {
			t.Fatal(err)
		}
		bare.Header.Set("Authorization", secret)
		status, _, _ = c2Do(t, bare)
		a1Eq(t, "secret without Bearer", status, http.StatusNotFound)
		status, _ = w.c2ReadHook(webhook, secret, "?thread_ts="+id.New().String())
		a1Eq(t, "unknown thread", status, http.StatusUnprocessableEntity)

		// A reply to a message that is no root of this channel is refused.
		a1Eq(t, "unknown root", w.c2PostHook(url, map[string]any{"text": "hi", "thread_ts": id.New().String()}),
			http.StatusUnprocessableEntity)
		a1Eq(t, "slack ts", w.c2PostHook(url, map[string]any{"text": "hi", "thread_ts": "1700000000.000100"}),
			http.StatusUnprocessableEntity)

		// Turning the request URL off turns events off, and the secret reads nothing again.
		record = owner.c2SetEvents(general, webhook, nil, true)
		a1Eq(t, "events without a URL", record["events"], false)
		status, _ = w.c2ReadHook(webhook, secret, "")
		a1Eq(t, "read after off", status, http.StatusNotFound)
	})
}
