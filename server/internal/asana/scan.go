package asana

// The scan lists the workspaces of the token's user and the projects in each, with their team.

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

// MaxProjects is the most projects one scan lists.
const MaxProjects = 5_000

// TreeProject is AsanaImportProject: an Asana project in the scan tree.
type TreeProject struct {
	// GID is what project_gids takes to import this project.
	GID      string `json:"gid"`
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
	// TeamGID is null in workspaces without teams (Asana teams exist only in organizations).
	TeamGID  *string `json:"team_gid"`
	TeamName *string `json:"team_name"`
}

// TreeWorkspace is AsanaImportWorkspace.
type TreeWorkspace struct {
	GID  string `json:"gid"`
	Name string `json:"name"`
	// Projects are sorted by team, then by name.
	Projects []TreeProject `json:"projects"`
}

// Tree is AsanaImportTree: what the token can see.
type Tree struct {
	Workspaces []TreeWorkspace `json:"workspaces"`
	// Truncated: the token sees more than 5,000 projects; only the first 5,000 are listed.
	Truncated bool `json:"truncated"`
}

func (t Tree) project(gid string) (TreeProject, bool) {
	for _, workspace := range t.Workspaces {
		for _, project := range workspace.Projects {
			if project.GID == gid {
				return project, true
			}
		}
	}
	return TreeProject{}, false
}

// lessOptionString orders optional strings: nil first.
func lessOptionString(a, b *string) bool {
	if a == nil {
		return b != nil
	}
	return b != nil && *a < *b
}

func lowerOption(value *string) *string {
	if value == nil {
		return nil
	}
	lower := strings.ToLower(*value)
	return &lower
}

// buildTree lists the tree; nil when the import left scanning (cancelled, expired) or ctx ended (server
// shutdown).
func buildTree(ctx context.Context, client *Client, database *db.Database, importID id.ID) (*Tree, error) {
	tree := Tree{Workspaces: []TreeWorkspace{}}
	listed := 0
	workspaces, err := client.Workspaces(ctx)
	if err != nil {
		return nil, err
	}
	for _, workspace := range workspaces {
		if shouldStopScan(ctx, database, importID) {
			return nil, nil
		}
		room := MaxProjects - listed
		if room == 0 {
			tree.Truncated = true
			break
		}
		// One more than fits tells whether the list was cut.
		found, err := client.Projects(ctx, workspace.GID, room+1)
		if err != nil {
			return nil, err
		}
		if len(found) > room {
			found = found[:room]
			tree.Truncated = true
		}
		listed += len(found)
		projects := make([]TreeProject, 0, len(found))
		for _, project := range found {
			item := TreeProject{GID: project.GID, Name: taskimport.NameOr(project.Name, "Untitled project"),
				Archived: project.Archived}
			if project.Team != nil {
				item.TeamGID = &project.Team.GID
				if project.Team.Name != nil {
					name := taskimport.Clamp(*project.Team.Name, 200, 800)
					item.TeamName = &name
				}
			}
			projects = append(projects, item)
		}
		sort.SliceStable(projects, func(i, j int) bool {
			a, b := lowerOption(projects[i].TeamName), lowerOption(projects[j].TeamName)
			if lessOptionString(a, b) {
				return true
			}
			if lessOptionString(b, a) {
				return false
			}
			return strings.ToLower(projects[i].Name) < strings.ToLower(projects[j].Name)
		})
		tree.Workspaces = append(tree.Workspaces, TreeWorkspace{GID: workspace.GID,
			Name: taskimport.NameOr(workspace.Name, "Asana workspace"), Projects: projects})
	}
	return &tree, nil
}

func shouldStopScan(ctx context.Context, database *db.Database, importID id.ID) bool {
	if ctx.Err() != nil {
		return true
	}
	var status string
	err := database.Pool().QueryRowContext(context.WithoutCancel(ctx), "SELECT status FROM asana_imports WHERE id = $1",
		importID).Scan(&status)
	if err != nil {
		// No row: the import is gone. A database hiccup is not a reason to stop; the next check sees it again.
		return errors.Is(err, sql.ErrNoRows)
	}
	return status != "scanning"
}
