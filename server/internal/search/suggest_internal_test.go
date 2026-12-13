package search

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// A token approved for a project that sorts after more than perPhrase other matches still gets it offered.
func TestProjectSuggestionsApplyTheApprovedProjectsBeforeTheLimit(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		ownerID := testdb.User(t, database, "owner@example.com")
		workspace, err := workspaces.NewStore(database, false).Create(ctx, ownerID, "Orbit", "test", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		now := timestamp.Now()
		ids := []id.ID{}
		for index := range perPhrase + 1 {
			projectID := id.New()
			ids = append(ids, projectID)
			if _, err := database.Pool().ExecContext(ctx, "INSERT INTO projects (id, workspace_id, name, project_key, "+
				"color, created_at, updated_at) VALUES ($1, $2, $3, $4, '#112233', $5, $6)", projectID, workspace.ID,
				fmt.Sprintf("Zebra %d", index), fmt.Sprintf("ZB%d", index), now, now); err != nil {
				t.Fatal(err)
			}
		}
		a := asker{db: database, workspaceID: workspace.ID, userID: ownerID}

		a.projects = []id.ID{ids[perPhrase]}
		want := [][2]string{{fmt.Sprintf("ZB%d", perPhrase), fmt.Sprintf("Zebra %d", perPhrase)}}
		if got := suggestProjects(ctx, a, "zebra"); !reflect.DeepEqual(got, want) {
			t.Fatalf("approved last project: %v", got)
		}
		a.projects = []id.ID{}
		if got := suggestProjects(ctx, a, "zebra"); got != nil {
			t.Fatalf("no approved project: %v", got)
		}
		a.projects = nil
		if got := suggestProjects(ctx, a, "zebra"); len(got) != perPhrase {
			t.Fatalf("every project: %v", got)
		}
	})
}
