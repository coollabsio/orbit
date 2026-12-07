package tasks

// GitHub links of a task and GET /tasks/{task_id}/github-links.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// GithubLinks is the GitHub issues and pull requests of a task (github_links). The caller checks first that the
// actor sees the task.
func (s *Store) GithubLinks(ctx context.Context, workspaceID, taskID id.ID) ([]GithubLink, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT kind, repository || '#' || issue_number AS title, "+
		"'https://github.com/' || repository || CASE kind WHEN 'pull_request' THEN '/pull/' ELSE '/issues/' END "+
		"|| issue_number AS url, CASE WHEN sync_paused = 1 THEN 'paused' WHEN kind = 'pull_request' THEN pull_state "+
		"ELSE 'active' END AS state, 1 AS source FROM github_issue_links WHERE workspace_id = $1 AND task_id = $2 "+
		"UNION ALL SELECT 'pull_request' AS kind, title, url, state, 0 AS source FROM github_pull_links "+
		"WHERE workspace_id = $3 AND task_id = $4 ORDER BY kind, title", workspaceID, taskID, workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := []GithubLink{}
	for rows.Next() {
		var (
			link   GithubLink
			source db.Flag
		)
		if err := rows.Scan(&link.Kind, &link.Title, &link.URL, &link.State, &source); err != nil {
			return nil, err
		}
		link.Source = bool(source)
		links = append(links, link)
	}
	return links, rows.Err()
}

// listGithubLinks is list_github_links: 404 unless the actor sees the task.
func (h *routes) listGithubLinks(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	if _, err := h.store.GetTask(c.Context(), workspaceID, taskID, actorID); err != nil {
		return Problem(err)
	}
	links, err := h.store.GithubLinks(c.Context(), workspaceID, taskID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(links)
}
