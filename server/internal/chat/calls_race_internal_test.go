package chat

import (
	"context"
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The join route moves the caller's device out of another workspace's call before its own transaction, under
// another workspace's lock. A device of the caller that joins over there in between is a conflict, not an error
// of the database.
func TestAJoinRacingADeviceInAnotherWorkspaceIsAConflict(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		s := NewStore(database)
		userID := testdb.User(t, database, "racer@example.com")
		channel := func(workspaceID id.ID) id.ID {
			written, err := s.CreateChannel(ctx, workspaceID, userID, ChannelCreate{Name: "room", Kind: KindPublic})
			if err != nil {
				t.Fatal(err)
			}
			return written.Value.ID
		}
		first, second := testdb.Workspace(t, database, userID, "First"), testdb.Workspace(t, database, userID, "Second")
		here, there := channel(first), channel(second)
		policy := JoinPolicy{P2PLimit: 4, MaxPeople: 10, Alive: func(string) bool { return true }}
		if _, err := s.joinCall(ctx, second, userID, there, "phone", callTarget{}, policy, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		_, err := s.joinCall(ctx, first, userID, here, "laptop", callTarget{}, policy, timestamp.Now())
		var conflict *ConflictError
		if !errors.As(err, &conflict) || conflict.Detail != "You are in a call on another device." {
			t.Fatalf("joined while the phone is in a call of another workspace: %v", err)
		}
	})
}
