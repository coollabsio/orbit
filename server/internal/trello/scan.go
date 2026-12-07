package trello

// The scan lists the boards the member can see, grouped by Trello Workspace, with the number of open
// cards on each.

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

// MaxBoards is the most boards one scan lists.
const MaxBoards = 1_000

// TreeBoard is TrelloImportBoard: a Trello board in the scan tree; importing it makes one Orbit project.
type TreeBoard struct {
	// ID is what board_ids takes to import this board.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Archived: the board is closed (archived in Trello).
	Archived bool `json:"archived"`
	// CardCount is the open cards on open lists; nil when Trello did not let the token count them.
	CardCount *uint64 `json:"card_count"`
}

// TreeWorkspace is TrelloImportWorkspace: a Trello Workspace, or the member's boards outside any Workspace they
// belong to (ID nil).
type TreeWorkspace struct {
	ID   *string `json:"id"`
	Name string  `json:"name"`
	// Boards are sorted by name; archived boards last.
	Boards []TreeBoard `json:"boards"`
}

// Tree is TrelloImportTree: what the key and token can see.
type Tree struct {
	// Workspaces are sorted by name; the boards outside a Workspace last.
	Workspaces []TreeWorkspace `json:"workspaces"`
	// Truncated: the member sees more than 1,000 boards; only the first 1,000 are listed.
	Truncated bool `json:"truncated"`
}

func (t Tree) board(boardID string) (TreeBoard, bool) {
	for _, workspace := range t.Workspaces {
		for _, board := range workspace.Boards {
			if board.ID == boardID {
				return board, true
			}
		}
	}
	return TreeBoard{}, false
}

// buildTree lists the tree; nil when the import left scanning (cancelled, expired) or ctx ended (server shutdown).
func buildTree(ctx context.Context, client *Client, database *db.Database, importID id.ID) (*Tree, error) {
	listed, err := client.Organizations(ctx)
	if err != nil {
		return nil, err
	}
	organizations := map[string]string{}
	for _, organization := range listed {
		name := organization.DisplayName
		if name == nil {
			name = organization.Name
		}
		organizations[organization.ID] = taskimport.NameOr(name, "Trello Workspace")
	}
	boards, err := client.Boards(ctx)
	if err != nil {
		return nil, err
	}
	truncated := len(boards) > MaxBoards
	boards = boards[:min(len(boards), MaxBoards)]
	groups := map[string][]TreeBoard{}
	// the order a group was first seen in (map order is arbitrary)
	var order []string
	const outside = "\x00"
	for _, board := range boards {
		if shouldStopScan(ctx, database, importID) {
			return nil, nil
		}
		var cardCount *uint64
		lists, err := client.OpenListsWithCards(ctx, board.ID)
		if err == nil {
			var count uint64
			for _, list := range lists {
				count += uint64(len(list.Cards))
			}
			cardCount = &count
		} else if kind, _ := kindOf(err); kind != KindForbidden && kind != KindNotFound {
			return nil, err
		}
		group := outside
		if board.IDOrganization != nil {
			if _, ok := organizations[*board.IDOrganization]; ok {
				group = *board.IDOrganization
			}
		}
		if _, ok := groups[group]; !ok {
			order = append(order, group)
		}
		groups[group] = append(groups[group], TreeBoard{ID: board.ID, Name: taskimport.NameOr(board.Name,
			"Untitled board"), Archived: board.Closed, CardCount: cardCount})
	}
	workspaces := make([]TreeWorkspace, 0, len(groups))
	for _, group := range order {
		boards := groups[group]
		sort.SliceStable(boards, func(i, j int) bool {
			if boards[i].Archived != boards[j].Archived {
				return !boards[i].Archived
			}
			return strings.ToLower(boards[i].Name) < strings.ToLower(boards[j].Name)
		})
		workspace := TreeWorkspace{Name: "Other boards", Boards: boards}
		if group != outside {
			workspace.ID = &group
			workspace.Name = organizations[group]
		}
		workspaces = append(workspaces, workspace)
	}
	sort.SliceStable(workspaces, func(i, j int) bool {
		if (workspaces[i].ID == nil) != (workspaces[j].ID == nil) {
			return workspaces[i].ID != nil
		}
		return strings.ToLower(workspaces[i].Name) < strings.ToLower(workspaces[j].Name)
	})
	return &Tree{Workspaces: workspaces, Truncated: truncated}, nil
}

func shouldStopScan(ctx context.Context, database *db.Database, importID id.ID) bool {
	if ctx.Err() != nil {
		return true
	}
	var status string
	err := database.Pool().QueryRowContext(context.WithoutCancel(ctx), "SELECT status FROM trello_imports WHERE id = $1",
		importID).Scan(&status)
	if err != nil {
		// No row: the import is gone. A database hiccup is not a reason to stop; the next check sees it again.
		return errors.Is(err, sql.ErrNoRows)
	}
	return status != "scanning"
}
