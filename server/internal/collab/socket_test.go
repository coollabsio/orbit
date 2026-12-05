package collab

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ygo "github.com/Deln0r/ygo"
	"github.com/gorilla/websocket"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type fixture struct {
	database *db.Database
	server   *httptest.Server
	ws, page id.ID
	tokens   []string
	names    []string
	hub      *Hub
}

func setup(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	config := DefaultConfig()
	config.Tick = 10 * time.Millisecond
	config.FlushAfter = 10 * time.Millisecond
	config.ProjectIdle = 30 * time.Millisecond
	hub := Install(database, config)
	t.Cleanup(func() { hub.Shutdown(context.Background()) })
	ProjectPage = func(ctx context.Context, tx *sql.Tx, pageID, _ id.ID, blocks []any, _ *id.ID, _ bool,
		_ timestamp.Millis) (bool, error) {
		result, err := tx.ExecContext(ctx, "UPDATE pages SET content_json = $1 WHERE id = $2 AND content_json <> $1",
			string(doc.Marshal(blocks)), pageID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n > 0, err
	}
	owner := testdb.User(t, database, "owner@example.com")
	other := testdb.User(t, database, "other@example.com")
	ws := testdb.Workspace(t, database, owner, "W")
	testdb.Member(t, database, ws, other, "member")
	teamspace := id.New()
	page := id.New()
	now := timestamp.Now()
	exec := func(q string, args ...any) {
		if _, err := database.Pool().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO teamspaces (id, workspace_id, name, created_at, updated_at) VALUES ($1, $2, 'T', $3, $3)",
		teamspace, ws, now)
	exec("INSERT INTO pages (id, workspace_id, teamspace_id, title, content_json, creator_id, updated_by, created_at, "+
		"updated_at) VALUES ($1, $2, $3, 'P', $4, $5, $5, $6, $6)", page, ws, teamspace,
		`[{"id":"b1","type":"paragraph","props":{},"content":[{"type":"text","text":"start","styles":{}}],"children":[]}]`,
		owner, now)
	auth := session.NewAuthenticator(database, session.SecureCookies())
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/workspaces/{workspace_id}/pages/{page_id}/collab", Socket(database, auth, KindPage, "page_id"))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &fixture{database: database, server: server, ws: ws, page: page, hub: hub,
		tokens: []string{testdb.Session(t, database, owner), testdb.Session(t, database, other)},
		names:  []string{"owner@example.com", "other@example.com"}}
}

func (f *fixture) epoch(t *testing.T) string {
	t.Helper()
	var epoch string
	err := f.database.Pool().QueryRow("SELECT COALESCE((SELECT epoch FROM page_collab_docs WHERE page_id = $1), "+
		"(SELECT generation FROM page_collab_meta WHERE id = 1))", f.page).Scan(&epoch)
	if err != nil {
		t.Fatal(err)
	}
	return epoch
}

func (f *fixture) dial(t *testing.T, user int, query string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(f.server.URL, "http") + "/api/v1/workspaces/" + f.ws.String() + "/pages/" +
		f.page.String() + "/collab?" + query
	header := http.Header{"Authorization": {"Bearer " + f.tokens[user]}}
	conn, response, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("dial: %v (status %d)", err, status)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// read returns the next binary frame, or the close code.
func read(t *testing.T, conn *websocket.Conn) ([]byte, int) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		if closeErr, ok := err.(*websocket.CloseError); ok {
			return nil, closeErr.Code
		}
		t.Fatalf("read: %v", err)
	}
	return data, 0
}

// closeCode reads frames until the server closes.
func closeCode(t *testing.T, conn *websocket.Conn) int {
	t.Helper()
	for {
		if _, code := read(t, conn); code != 0 {
			return code
		}
	}
}

// client is a browser's document: it syncs with the server and makes edits.
type client struct {
	t    *testing.T
	conn *websocket.Conn
	doc  *ygo.Doc
}

func (f *fixture) connect(t *testing.T, user int) *client {
	conn := f.dial(t, user, "v=1&epoch="+f.epoch(t))
	c := &client{t: t, conn: conn, doc: doc.NewDoc(0)}
	frame, code := read(t, conn) // step 1 of the server
	if code != 0 || frame[0] != msgSync || frame[1] != syncStep1 {
		t.Fatalf("greeting: %v %d", frame, code)
	}
	c.send(syncFrame(syncStep1, ygo.EncodeStateVector(c.doc)))
	c.receiveUpdate()
	return c
}

func (c *client) send(frame []byte) {
	if err := c.conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		c.t.Fatal(err)
	}
}

// receiveUpdate applies the next sync frame (skipping awareness frames).
func (c *client) receiveUpdate() {
	for {
		frame, code := read(c.t, c.conn)
		if code != 0 {
			c.t.Fatalf("closed %d", code)
		}
		messages, ok := readMessages(frame)
		if !ok || len(messages) != 1 {
			c.t.Fatalf("frame %v", frame)
		}
		if messages[0].kind == msgSync && messages[0].sync != syncStep1 {
			if err := ygo.ApplyUpdate(c.doc, messages[0].payload); err != nil {
				c.t.Fatal(err)
			}
			return
		}
	}
}

func (c *client) edit(blocks []any) {
	var delta []byte
	stop := c.doc.OnUpdate(func(update []byte, _ any) { delta = update })
	txn := c.doc.WriteTxn()
	doc.ReconcileBlocks(txn, ygo.XmlFragmentIn(txn, doc.Fragment), blocks)
	txn.Commit()
	stop()
	c.send(syncFrame(syncUpdate, delta))
}

func paragraph(text string) []any {
	var blocks []any
	_ = json.Unmarshal([]byte(`[{"id":"b1","type":"paragraph","props":{},"content":[{"type":"text","text":"`+text+
		`","styles":{}}],"children":[]}]`), &blocks)
	return blocks
}

func text(d *ygo.Doc) string { return string(doc.Marshal(doc.DocToBlocks(d))) }

func TestCoEditing(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d4_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		a := f.connect(t, 0)
		if !strings.Contains(text(a.doc), `"start"`) {
			t.Fatalf("A did not get the stored content: %s", text(a.doc))
		}
		b := f.connect(t, 1)
		a.edit(paragraph("hello"))
		b.receiveUpdate()
		if !strings.Contains(text(b.doc), `"hello"`) {
			t.Fatalf("B did not get A's edit: %s", text(b.doc))
		}

		// A's cursor reaches B with A's own name, whatever A claims.
		a.send(encodeAwareness([]awarenessEntry{{client: 7, clock: 1, json: `{"cursor":1,"user":{"name":"mallory"}}`}}))
		for {
			frame, code := read(t, b.conn)
			if code != 0 {
				t.Fatalf("closed %d", code)
			}
			messages, _ := readMessages(frame)
			if messages[0].kind != msgAwareness {
				continue
			}
			state := messages[0].awareness[0].json
			if !strings.Contains(state, `"name":"owner@example.com"`) || strings.Contains(state, "mallory") {
				t.Fatalf("awareness not rewritten: %s", state)
			}
			break
		}

		// The projection reaches pages.content_json.
		deadline := time.Now().Add(5 * time.Second)
		for {
			var content string
			if err := database.Pool().QueryRow("SELECT content_json FROM pages WHERE id = $1", f.page).Scan(&content); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(content, "hello") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("not projected: %s", content)
			}
			time.Sleep(20 * time.Millisecond)
		}

		// After the server restarts, the stored document holds the edit.
		f.hub.Shutdown(context.Background())
		if code := closeCode(t, a.conn); code != CloseRestart {
			t.Fatalf("shutdown close %d", code)
		}
		hubs.Delete(database)
		f.hub = Install(database, f.hub.config)
		c := f.connect(t, 1)
		if !strings.Contains(text(c.doc), `"hello"`) {
			t.Fatalf("reloaded document lost the edit: %s", text(c.doc))
		}
	})
}

func TestSocketRefusals(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d4_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		if _, code := read(t, f.dial(t, 0, "v=2&epoch="+f.epoch(t))); code != CloseProtocol {
			t.Fatalf("protocol: %d", code)
		}
		if code := closeCode(t, f.dial(t, 0, "v=1&epoch=stale")); code != CloseReset {
			t.Fatalf("epoch: %d", code)
		}
		a := f.connect(t, 0)
		a.send([]byte{0, 9, 0})
		if code := closeCode(t, a.conn); code != CloseBadMessage {
			t.Fatalf("bad message: %d", code)
		}
		// Not a member of the workspace: 404 before the upgrade.
		stranger := testdb.User(t, database, "stranger@example.com")
		f.tokens = append(f.tokens, testdb.Session(t, database, stranger))
		url := "ws" + strings.TrimPrefix(f.server.URL, "http") + "/api/v1/workspaces/" + f.ws.String() + "/pages/" +
			f.page.String() + "/collab?v=1"
		_, response, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": {"Bearer " + f.tokens[2]}})
		if err == nil || response == nil || response.StatusCode != http.StatusNotFound {
			t.Fatalf("stranger: %v %v", err, response)
		}
	})
}
