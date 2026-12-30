package orbitimport

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

// Attribute imported snapshots to the importer.
func (s *Service) importHistory(ctx context.Context, r *run, pageID id.ID, page *Page, urls map[string]string, pageIDs map[string]id.ID) error {
	if len(page.Versions) == 0 {
		return nil
	}
	if _, err := id.Parse(page.ID); err != nil {
		return taskimport.ItemFailure("Invalid page history.")
	}
	for index, version := range page.Versions {
		if index%100 == 0 {
			if stop, err := s.shouldStop(ctx, r); err != nil {
				return err
			} else if stop {
				return taskimport.Stopped(r.job)
			}
		}
		if _, err := id.Parse(version); err != nil {
			return taskimport.ItemFailure("Invalid page version.")
		}
		var snapshot struct {
			Title     string           `json:"title"`
			Icon      *string          `json:"icon"`
			Content   []any            `json:"content"`
			CreatedAt timestamp.Millis `json:"created_at"`
		}
		if err := r.archive.ReadJSON("history/"+page.ID+"/"+version+".json", &snapshot); err != nil {
			return taskimport.ItemFailure("Cannot read page history.")
		}
		if err := s.remapContent(ctx, r, snapshot.Content, urls, pageIDs); err != nil {
			return err
		}
		content := string(doc.Marshal(pages.SanitizeBlocks(snapshot.Content, r.workspaceID, pageID)))
		title := notion.Clamp(snapshot.Title, maxTitleChars, maxTitleBytes)
		if snapshot.Icon != nil && len(*snapshot.Icon) > 256 {
			snapshot.Icon = nil
		}
		if err := s.insertSnapshot(ctx, r, pageID, version, title, snapshot.Icon, content, snapshot.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

// The link and version commit together, so a restarted job cannot duplicate a snapshot.
func (s *Service) insertSnapshot(ctx context.Context, r *run, pageID id.ID, version, title string, icon *string, content string, created timestamp.Millis) error {
	tx, err := s.db.WorkspaceTransaction(ctx, r.workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, r.workspaceID, r.userID); err != nil {
		return err
	}
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM pages WHERE workspace_id = $1 AND id = $2 AND deleted_at IS NULL AND locked_at IS NULL AND "+pages.Visible(3), r.workspaceID, pageID, r.userID).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return taskimport.ItemFailure("The page is locked or unavailable.")
	}
	source := pageID.String() + "/" + version
	versionID := id.New()
	res, err := tx.ExecContext(ctx, "INSERT INTO orbit_import_links (workspace_id, source_workspace_id, scope, kind, source_id, orbit_id, created_at) "+
		"VALUES ($1,$2,$3,'page_version',$4,$5,$6) ON CONFLICT DO NOTHING", r.workspaceID, r.sourceWorkspaceID, r.linkScope, source, versionID, timestamp.Now())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_versions (id,workspace_id,page_id,title,icon,content_json,kind,created_by,created_at) VALUES ($1,$2,$3,$4,$5,$6,'import',$7,$8)", versionID, r.workspaceID, pageID, title, icon, content, r.userID, created); err != nil {
		return err
	}
	return tx.Commit()
}
