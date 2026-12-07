package linear

// The scan lists the Linear teams the key's user can see, with their issue counts.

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

// MaxTeams is the most teams one scan lists.
const MaxTeams = 1_000

// Team is LinearImportTeam: a Linear team in the scan tree; importing it makes one Orbit project.
type Team struct {
	// ID is what team_ids takes to import this team.
	ID string `json:"id"`
	// Key is the team's issue key prefix, e.g. ENG.
	Key  string `json:"key"`
	Name string `json:"name"`
	// IssueCount is the issues in the team, archived ones included.
	IssueCount uint64 `json:"issue_count"`
	Archived   bool   `json:"archived"`
}

// Tree is LinearImportTree: what the key can see.
type Tree struct {
	// Organization is the Linear workspace (organization) name.
	Organization string `json:"organization"`
	// Teams are sorted by name; archived teams last.
	Teams []Team `json:"teams"`
	// Truncated: the key sees more than 1,000 teams; only the first 1,000 are listed.
	Truncated bool `json:"truncated"`
}

func (t Tree) team(teamID string) (Team, bool) {
	for _, team := range t.Teams {
		if team.ID == teamID {
			return team, true
		}
	}
	return Team{}, false
}

// buildTree lists the tree; nil when the import left scanning (cancelled, expired) or ctx ended (server shutdown).
func buildTree(ctx context.Context, client *Client, database *db.Database, importID id.ID) (*Tree, error) {
	organization := "Linear workspace"
	found, err := client.Organization(ctx)
	if err == nil {
		organization = taskimport.NameOr(found.Name, "Linear workspace")
	} else if kind, _ := kindOf(err); kind != KindForbidden {
		// Some keys cannot read the organization (Forbidden); the name is only a label.
		return nil, err
	}
	if shouldStopScan(ctx, database, importID) {
		return nil, nil
	}
	// One more than fits tells whether the list was cut.
	listed, err := client.Teams(ctx, MaxTeams+1)
	if err != nil {
		return nil, err
	}
	truncated := len(listed) > MaxTeams
	listed = listed[:min(len(listed), MaxTeams)]
	teams := make([]Team, 0, len(listed))
	for _, team := range listed {
		key := ""
		if team.Key != nil {
			key = taskimport.Clamp(taskimport.TrimSpace(*team.Key), 20, 80)
		}
		teams = append(teams, Team{ID: team.ID, Key: key, Name: taskimport.NameOr(team.Name, "Untitled team"),
			IssueCount: team.IssueCount, Archived: team.ArchivedAt != nil})
	}
	sort.SliceStable(teams, func(i, j int) bool {
		if teams[i].Archived != teams[j].Archived {
			return !teams[i].Archived
		}
		return strings.ToLower(teams[i].Name) < strings.ToLower(teams[j].Name)
	})
	return &Tree{Organization: organization, Teams: teams, Truncated: truncated}, nil
}

func shouldStopScan(ctx context.Context, database *db.Database, importID id.ID) bool {
	if ctx.Err() != nil {
		return true
	}
	var status string
	err := database.Pool().QueryRowContext(context.WithoutCancel(ctx), "SELECT status FROM linear_imports WHERE id = $1",
		importID).Scan(&status)
	if err != nil {
		// No row: the import is gone. A database hiccup is not a reason to stop; the next check sees it again.
		return errors.Is(err, sql.ErrNoRows)
	}
	return status != "scanning"
}
