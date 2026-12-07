// Package cluster is for Postgres only: the servers of one database tell each other about live
// sockets and co-editing over LISTEN/NOTIFY on one channel. Every message is JSON with the sending server's id:
//
//	{"server":"<uuid>","kind":"beat"}
//	{"server":"<uuid>","kind":"live","body":{…}}
//	{"server":"<uuid>","kind":"collab","body":{…}}
//	{"server":"<uuid>","kind":"storage_changed"}
//
// Orbit 0.5.1 servers use the same JSON, so old and new servers can share one database during an upgrade.
//
// A message is at most maxPayload bytes (Postgres refuses 8000 or more); a longer one is not sent. Messages can
// be lost (a dropped listener connection): the receivers then read the database again (Subscriber.Lost), and
// Send callers keep the database as the truth.
//
// The packages that use the cluster (live, collab, storage) add a Subscriber for their message kind, before
// the member runs.
package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

const (
	Channel = "orbit_cluster"
	// Messages that may wait to be sent.
	queuedMessages = 10_000
	maxPayload     = 7_900
	// How often a server beats, tells what changed with time and reads what it may have missed.
	Tick = 5 * time.Second
	// ServerTimeout: a server not heard from for this long stopped.
	ServerTimeout = 20 * time.Second
)

// The message kinds (cluster::Message variants).
const (
	KindBeat           = "beat"
	KindLive           = "live"
	KindCollab         = "collab"
	KindStorageChanged = "storage_changed"
)

// Subscriber is a package's part of the cluster. Every function is optional. They run one at a time on the
// member's loop, so a slow one delays the others: do no long work there.
type Subscriber struct {
	// Kind is the message kind Receive gets (KindLive, KindCollab, KindStorageChanged).
	Kind string
	// Receive gets a message of Kind from another server; body is nil for a kind without one.
	Receive func(ctx context.Context, server string, body json.RawMessage)
	// Joined runs when the member starts, after it listens.
	Joined func()
	// Heard runs for every message from another server, before Receive.
	Heard func(server string)
	// Tick runs every Tick while the member runs.
	Tick func(ctx context.Context)
	// Lost runs when the listener lost its connection: messages since then are lost; read the database again.
	Lost func(ctx context.Context)
}

// Cluster is this server among the servers of its database.
type Cluster struct {
	server string

	mu sync.Mutex
	// While Member.Run runs: messages for the other servers.
	outgoing chan outgoingMessage
	// The other servers, and when each was last heard from.
	heard       map[string]time.Time
	subscribers []Subscriber
}

type outgoingMessage struct {
	kind string
	body any
}

var clusters sync.Map // *db.Database → *Cluster

// Of is the cluster member of this database (one for each open database).
func Of(database *db.Database) *Cluster {
	if c, ok := clusters.Load(database); ok {
		return c.(*Cluster)
	}
	c, _ := clusters.LoadOrStore(database, &Cluster{server: id.New().String(), heard: map[string]time.Time{}})
	return c.(*Cluster)
}

// Server is this server's id in the messages.
func (c *Cluster) Server() string { return c.server }

// Subscribe adds a package's part. Call it before the member runs (at mount).
func (c *Cluster) Subscribe(s Subscriber) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subscribers = append(c.subscribers, s)
}

func (c *Cluster) subscribed() []Subscriber {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Subscriber(nil), c.subscribers...)
}

// Others is how many other servers of the database were heard from lately.
func (c *Cluster) Others() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, heard := range c.heard {
		if time.Since(heard) <= ServerTimeout {
			n++
		}
	}
	return n
}

// Alive is whether server is this one, or another one heard from within ServerTimeout. A call whose SFU node is not
// alive moves to the SFU of this server.
func (c *Cluster) Alive(server string) bool {
	if server == c.server {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	heard, ok := c.heard[server]
	return ok && time.Since(heard) <= ServerTimeout
}

// Running is whether other servers can hear this one (Member.Run runs).
func (c *Cluster) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.outgoing != nil
}

// Send queues a message for the other servers, while Member.Run runs. body is nil for a kind without one
// (KindStorageChanged), else a value that encodes to the JSON of that kind. A full queue loses the message.
func (c *Cluster) Send(kind string, body any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.outgoing == nil {
		return
	}
	select {
	case c.outgoing <- outgoingMessage{kind: kind, body: body}:
	default:
		slog.Warn("cluster queue full: a message for the other servers is lost")
	}
}

type envelope struct {
	Server string          `json:"server"`
	Kind   string          `json:"kind"`
	Body   json.RawMessage `json:"body,omitempty"`
}

// Member is this server's part of the cluster, subscribed and ready to run.
type Member struct {
	database *db.Database
	cluster  *Cluster
	// Postgres: the connection that listens; nil on SQLite (one server).
	listener *listener
}

// Join subscribes to the other servers' messages (Postgres). The server does this before it accepts
// connections, so it misses nothing that its first clients do.
func Join(ctx context.Context, database *db.Database) (*Member, error) {
	m := &Member{database: database, cluster: Of(database)}
	if database.Backend() != db.Postgres {
		return m, nil
	}
	l, err := listen(ctx, database)
	if err != nil {
		return nil, err
	}
	m.listener = l
	return m, nil
}

type heardItem struct {
	envelope *envelope
	// lost: the listener lost its connection; messages since then are lost.
	lost bool
}

// Run tells the other servers of the database about this server's live sockets and co-editing, and hears
// theirs, until ctx ends. On SQLite it only waits.
func (m *Member) Run(ctx context.Context) error {
	if m.listener == nil {
		<-ctx.Done()
		return nil
	}
	c := m.cluster
	outgoing := make(chan outgoingMessage, queuedMessages)
	heard := make(chan heardItem, queuedMessages)
	listenCtx, stopListening := context.WithCancel(context.Background())
	listenerDone := make(chan struct{})
	go func() {
		defer close(listenerDone)
		m.listener.run(listenCtx, m.database, heard)
	}()
	c.mu.Lock()
	c.outgoing = outgoing
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.outgoing = nil
		c.mu.Unlock()
		stopListening()
		<-listenerDone
	}()

	send := func(kind string, body any) {
		e := envelope{Server: c.server, Kind: kind}
		if body != nil {
			raw, err := jsonx.Marshal(body)
			if err != nil {
				slog.Warn("cluster message", "error", err.Error())
				return
			}
			e.Body = raw
		}
		payload, err := jsonx.Marshal(e)
		if err != nil {
			slog.Warn("cluster message", "error", err.Error())
			return
		}
		if len(payload) > maxPayload {
			slog.Warn("cluster message too long; not sent")
			return
		}
		if _, err := m.database.Pool().ExecContext(ctx, "SELECT pg_notify($1, $2)", Channel, string(payload)); err != nil {
			slog.Warn("cluster send", "error", err.Error())
		}
	}
	// This server tells what it has, and the others tell it what they have.
	for _, s := range c.subscribed() {
		if s.Joined != nil {
			s.Joined()
		}
	}
	tick := time.NewTicker(Tick)
	defer tick.Stop()
	// The first tick comes at once.
	first := make(chan struct{}, 1)
	first <- struct{}{}
	onTick := func() {
		send(KindBeat, nil)
		for _, s := range c.subscribed() {
			if s.Tick != nil {
				s.Tick(ctx)
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case message := <-outgoing:
			send(message.kind, message.body)
		case item := <-heard:
			if item.lost {
				for _, s := range c.subscribed() {
					if s.Lost != nil {
						s.Lost(ctx)
					}
				}
				continue
			}
			e := item.envelope
			if e.Server == c.server {
				continue
			}
			c.mu.Lock()
			c.heard[e.Server] = time.Now()
			c.mu.Unlock()
			subscribers := c.subscribed()
			for _, s := range subscribers {
				if s.Heard != nil {
					s.Heard(e.Server)
				}
			}
			for _, s := range subscribers {
				if s.Kind == e.Kind && s.Receive != nil {
					s.Receive(ctx, e.Server, e.Body)
				}
			}
		case <-first:
			onTick()
		case <-tick.C:
			onTick()
		case <-listenerDone:
			return errors.New("cluster listener stopped")
		}
	}
}

// listener is a connection of the pool that LISTENs. It holds the connection while the member runs.
type listener struct {
	conn *sql.Conn
}

func listen(ctx context.Context, database *db.Database) (*listener, error) {
	conn, err := database.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "LISTEN "+Channel); err != nil {
		conn.Close()
		return nil, err
	}
	return &listener{conn: conn}, nil
}

// run receives notifications until ctx ends; it reconnects by itself after a lost connection, and reports
// each loss.
func (l *listener) run(ctx context.Context, database *db.Database, heard chan<- heardItem) {
	report := func(item heardItem) bool {
		select {
		case heard <- item:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		err := l.conn.Raw(func(driverConn any) error {
			pgxConn := driverConn.(*stdlib.Conn).Conn()
			for {
				notification, err := pgxConn.WaitForNotification(ctx)
				if err != nil {
					// The connection is closed by database/sql when Raw returns ErrBadConn.
					return errors.Join(driver.ErrBadConn, err)
				}
				var e envelope
				if err := json.Unmarshal([]byte(notification.Payload), &e); err != nil {
					slog.Warn("cluster message", "error", err.Error())
					continue
				}
				if !report(heardItem{envelope: &e}) {
					return nil
				}
			}
		})
		l.conn.Close()
		if ctx.Err() != nil {
			return
		}
		slog.Warn("cluster listener", "error", errString(err))
		// Reconnect, then report the loss (a reconnected listener hears what comes next).
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			next, err := listen(ctx, database)
			if err == nil {
				l.conn = next.conn
				break
			}
			slog.Warn("cluster listener", "error", err.Error())
		}
		if !report(heardItem{lost: true}) {
			return
		}
	}
}

func errString(err error) string {
	if err == nil {
		return "connection closed"
	}
	return err.Error()
}
