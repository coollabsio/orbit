package live

import (
	"context"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// A browser rings only when its user is not at Orbit in that workspace: an active tab there counts, an idle tab,
// a silent one or a tab in another workspace does not.
func TestUserActiveInCountsOnlyAnActiveTabOfThatWorkspace(t *testing.T) {
	database := testdb.Sqlite(t) // one hub of one server; the two-server case is below
	hub := WithHeardWindow(database, 60*time.Millisecond)
	workspace, other, ada := id.New(), id.New(), id.New()
	if hub.UserActiveIn(workspace, ada) {
		t.Fatal("active without a tab")
	}
	tab := hub.Connect(workspace, ada, false, DefaultStatus())
	if !hub.UserActiveIn(workspace, ada) {
		t.Fatal("a new tab is active")
	}
	if hub.UserActiveIn(other, ada) {
		t.Fatal("a tab of another workspace counts")
	}
	hub.SetIdle(workspace, tab.ID, ada, true)
	if hub.UserActiveIn(workspace, ada) {
		t.Fatal("an idle tab counts")
	}
	hub.SetIdle(workspace, tab.ID, ada, false)
	time.Sleep(120 * time.Millisecond)
	if hub.UserActiveIn(workspace, ada) {
		t.Fatal("a silent tab counts")
	}
	hub.Heard(workspace, tab.ID)
	if !hub.UserActiveIn(workspace, ada) {
		t.Fatal("a tab heard again does not count")
	}
}

func TestUserActiveInSeesATabOnAnotherServer(t *testing.T) {
	first, second := twoServers(t)
	hubA, hubB := Of(first), Of(second)
	workspace, ada := id.New(), id.New()
	hubA.Connect(workspace, ada, false, DefaultStatus())
	hubA.StartDelivery(context.Background(), workspace, 0)
	waitFor(t, "B learns that Ada is active", func() bool { return hubB.UserActiveIn(workspace, ada) })
}

// An SFU node is alive when it is this server, or another one heard from within the server timeout.
func TestClusterAliveIsThisServerOrOneHeardLately(t *testing.T) {
	first, second := twoServers(t)
	a, b := cluster.Of(first), cluster.Of(second)
	if !a.Alive(a.Server()) {
		t.Fatal("this server is not alive")
	}
	if !a.Alive(b.Server()) {
		t.Fatal("a server heard lately is not alive")
	}
	if a.Alive(id.New().String()) {
		t.Fatal("a server never heard from is alive")
	}
}

func TestClusterAliveWithoutOtherServers(t *testing.T) {
	c := cluster.Of(testdb.Sqlite(t)) // SQLite has one server
	if !c.Alive(c.Server()) || c.Alive("gone") {
		t.Fatal("alive")
	}
}
