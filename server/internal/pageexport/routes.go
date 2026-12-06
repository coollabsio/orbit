package pageexport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth   *session.Authenticator
	loader *Loader
	files  *pagefiles.Store
	// Absolute links to pages and files outside the export use this origin.
	publicOrigin string
	limits       export.Limits
}

// Register mounts GET .../pages/{page_id}/export (export_router): a ZIP of Markdown files. Access follows the
// page's visibility.
func Register(r *httpx.Router, auth *session.Authenticator, loader *Loader, files *pagefiles.Store,
	publicOrigin string, limits export.Limits) {
	h := &routes{auth: auth, loader: loader, files: files, publicOrigin: publicOrigin, limits: limits}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/pages/{page_id}/export", h.exportPage)
}

// formatValue is the only format, markdown: one .md file per page with its files under assets/. Anything else
// is an invalid query.
type formatValue struct{}

func (*formatValue) UnmarshalText(text []byte) error {
	if string(text) != "markdown" {
		return errors.New("unknown export format")
	}
	return nil
}

type exportQuery struct {
	Format formatValue `json:"format"`
	// Also export the page's live sub-pages (in folders named after their parent). Defaults to false.
	Children bool `json:"children" default:""`
}

// exportPage is the ZIP archive of the page as Markdown (<Title>.md); with children=true its sub-pages go into
// the <Title>/ folder next to it, each page's files into <Title>/assets/. At most 500 pages and 200 MiB
// uncompressed (413 otherwise).
func (h *routes) exportPage(c *httpx.Ctx) error {
	var query exportQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	s, err := h.auth.Require(c)
	if err != nil {
		return err
	}
	actorID := s.User.ID
	workspaceID, err := httpx.ParseID(c.Path("workspace_id"), notFound())
	if err != nil {
		return err
	}
	pageID, err := httpx.ParseID(c.Path("page_id"), notFound())
	if err != nil {
		return err
	}
	ctx := c.Context()
	source, err := h.loader.Load(ctx, workspaceID, pageID, actorID, query.Children, h.limits.MaxPages)
	if err != nil {
		return problem(err)
	}
	exportedAt := timestamp.Now()
	plan, err := export.MakePlan(source, workspaceID, h.publicOrigin, exportedAt, h.limits)
	if err != nil {
		return problem(err)
	}
	name := plan.Name + ".zip"
	open := func(ctx context.Context, key export.FileKey) (io.ReadCloser, error) {
		download, err := h.files.Download(ctx, workspaceID, key.PageID, key.FileID, actorID)
		if errors.Is(err, pagefiles.ErrNotFound) || errors.Is(err, pagefiles.ErrLocked) {
			return nil, export.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return download.Reader, nil
	}
	file, err := export.WriteArchive(ctx, plan, open, exportedAt, h.limits)
	if err != nil {
		return problem(err)
	}
	defer file.Close()
	header := c.W.Header()
	header.Set("Content-Type", "application/zip")
	header.Set("Content-Disposition", "attachment; filename=\""+export.ASCIIFileName(name)+"\"; filename*="+
		export.RFC5987(name))
	if info, err := file.Stat(); err == nil {
		header.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	c.W.WriteHeader(http.StatusOK)
	_, _ = io.Copy(c.W, file)
	return nil
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "page_not_found", "Page not found", "The requested page was not found.")
}

func problem(err error) error {
	var tooMany *export.TooManyPagesError
	var tooLarge *export.TooLargeError
	switch {
	case errors.Is(err, export.ErrNotFound):
		return notFound()
	case errors.As(err, &tooMany):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "export_too_many_pages", "Export too large",
			"The page has too many sub-pages to export at once (at most 500). Export a smaller part of the tree.")
	case errors.As(err, &tooLarge):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "export_too_large", "Export too large",
			"The pages and their files exceed the export size limit (200 MiB uncompressed). Export fewer sub-pages.")
	}
	return httpx.Internal(err)
}
