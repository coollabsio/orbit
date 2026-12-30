package workspaceexport

// What a workspace export ZIP holds and how it is written. Every query reads one table for the whole
// workspace and groups the rows in memory (text only); file bytes stream from the blob store into the archive.
// JSON entries are written as pretty JSON: sorted keys, two-space indent.

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/pageexport"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/views"
)

// README is the archive's README.txt: the layout of a workspace export, the format the Orbit import reads.
const README = `Orbit workspace export
======================

All JSON field names are snake_case and stable. Times are RFC 3339 in UTC. Every record has
the "id" it has in Orbit, so another Orbit instance can import the archive more than once
without duplicates. People appear as {"id", "name"}; their email and role are in
workspace.json. Chat and comment text keeps Orbit's mention tokens (<@user-id>,
<#channel-id>, <!channel>, <!here>).

manifest.json
    What the archive is: {"format": "orbit-workspace-export", "version": 1, "mode",
    "orbit_version", "exported_at", "workspace_id", "workspace_name",
    "exported_by": {"user_id", "email"}}. "mode" is "full" (the workspace as the
    member who started the export sees it) or "personal" (only that member's private pages,
    the private channels and direct messages they are in, and the people who appear in them;
    no tasks, projects, teamspaces or public channels).

workspace.json
    The workspace (id, name, created_at, exported_at, exported_by), its members (id, name,
    email, role, joined_at), teamspaces, projects with their statuses (workflow),
    labels, milestones, cycles and "fields" (the ids of the task fields the project shows,
    in its order), "task_fields": the workspace's task field gallery, each {"id",
    "name", "kind" (text, number, date, select, multi_select, checkbox, url or
    time_tracking, which has no values: its tasks' time entries are the time),
    "options": [{"id", "name", "color"}] (select kinds only), "created_at"},
    saved_views (visible task views), and custom_pages (the sidebar's web pages: id, slug, name, icon, url, admins_only,
    created_at, updated_at). In a personal export, members are only the people who appear
    in the archive, and there are no projects, task fields or custom pages.

tasks/<KEY>-<number>.json
    One file per task, also tasks in the trash ("deleted": true) and tasks of deleted
    projects: title, Markdown description, status, priority, dates, milestone, cycle,
    estimate, creator, assignees, labels, relations, comments, time entries, attachments,
    activity (the task's audit events) and "field_values": [{"field_id", "value"}], where
    value is a string (text, url, YYYY-MM-DD for a date, the option id for select), a number,
    true (checkbox) or a list of option ids (multi_select). A
    comment written with a service account's API token has "author_service_account"
    {"id", "name"} (else null); its "author" is the member the write was checked as.
    Each of "time_entries" has id, user (who worked), minutes, worked_on (a YYYY-MM-DD
    day), note (Markdown), billable, created_by (who logged it), comment_id (the comment it
    was logged with, else null), created_at and updated_at.

pages/<Teamspace>/<Page>.md, pages/Private/<Page>.md
    Every live page as Markdown, with its sub-pages in the folder <Page>/ next to it and its
    files in <Page>/assets/. Links between exported pages are relative. Private pages are
    only those of the member who started the export.
pages/.../<Page>.blocknote.json
    The same page without loss, next to its .md file: id, parent_id, teamspace_id (null for
    a private page), title, icon, cover_url, position, created_by, created_at, updated_at,
    content (Orbit's BlockNote document) and files. Database pages include database_columns.
    Their row pages include database_cells. Computed and linked values are display text. A file link in the content is
    /api/v1/workspaces/<workspace-id>/pages/<page-id>/files/<file-id>; "files" lists those
    files with their id, blob_id, name, media_type, size_bytes and path (the file in
    <Page>/assets/, or null when it could not be read from storage).
history/<page-id>/<version-id>.json
    Previous versions of the exported pages.
pages/comments.json
    The comment threads of the exported pages.

chat/<channel>.json, chat/DM - <names>.json
    One file per conversation: its members and messages, each with reactions, files and
    thread replies ("replies"). Public channels are all included. Private channels and
    direct messages are included only if the member who started the export is in them.

files/<blob-id>/<name>
    The files attached to tasks, comments and chat messages, once per stored blob. The JSON
    files refer to them by "path" and "blob_id". A file that was deleted from storage
    has "path": null.

Not included: trashed pages, notifications, API tokens,
integrations, custom emoji and stickers, and other members' private pages.
`

// object is a JSON object; encoding/json writes map keys sorted, as the archive needs.
type object = map[string]any

// source is what the export reads and as whom.
type source struct {
	db          *db.Database
	blobs       BlobOpener
	workspaceID id.ID
	actorID     id.ID
	mode        ExportMode
	origin      string
	version     string
	now         timestamp.Millis
}

// writeArchive writes the archive to path and returns its size in bytes.
func writeArchive(ctx context.Context, source *source, path string) (uint64, error) {
	file, err := os.Create(path)
	if err != nil {
		return 0, storageError(err)
	}
	defer file.Close()
	sink := &zipSink{zip: zip.NewWriter(file), modified: export.ZipTime(source.now)}
	if err := contents(ctx, source, sink); err != nil {
		return 0, err
	}
	if err := sink.zip.Close(); err != nil {
		return 0, storageError(err)
	}
	if err := file.Sync(); err != nil {
		return 0, storageError(err)
	}
	info, err := file.Stat()
	if err != nil {
		return 0, storageError(err)
	}
	return uint64(info.Size()), nil
}

type zipSink struct {
	zip      *zip.Writer
	modified time.Time
}

func (z *zipSink) start(path string, compress bool) (io.Writer, error) {
	header := &zip.FileHeader{Name: path, Method: zip.Store, Modified: z.modified}
	if compress {
		header.Method = zip.Deflate
	}
	header.SetMode(0o644)
	writer, err := z.zip.CreateHeader(header)
	if err != nil {
		return nil, storageError(err)
	}
	return writer, nil
}

func (z *zipSink) file(path string, data []byte) error {
	writer, err := z.start(path, true)
	if err != nil {
		return err
	}
	if _, err := writer.Write(data); err != nil {
		return storageError(err)
	}
	return nil
}

func (z *zipSink) json(path string, value any) error {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return storageError(err)
	}
	return z.file(path, bytes.TrimSuffix(buffer.Bytes(), []byte("\n")))
}

// blob streams a stored blob into the entry path; false when the blob is not in storage.
func (z *zipSink) blob(ctx context.Context, blobs BlobOpener, path, storageKey string, compress bool) (bool, error) {
	reader, err := blobs.Open(ctx, storageKey)
	var ioErr *files.IOError
	if errors.As(err, &ioErr) && errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, storageError(err)
	}
	defer reader.Close()
	writer, err := z.start(path, compress)
	if err != nil {
		return false, err
	}
	buffer := make([]byte, 256*1024)
	for {
		if ctx.Err() != nil {
			return false, ErrCancelled
		}
		count, err := reader.Read(buffer)
		if count > 0 {
			if _, err := writer.Write(buffer[:count]); err != nil {
				return false, storageError(err)
			}
		}
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, storageError(err)
		}
	}
}

// fileSet is the files of tasks, comments and chat messages, each blob once under files/.
type fileSet struct {
	paths map[string]string
	// The blobs in the order they were first referenced.
	order []fileEntry
}

type fileEntry struct {
	path, storageKey string
	compress         bool
}

// add is the archive path of the blob, nil for a deleted file.
func (f *fileSet) add(blobID, storageKey string, blobDeletedAt *int64, name, mediaType string) any {
	if blobDeletedAt != nil {
		return nil
	}
	if path, ok := f.paths[blobID]; ok {
		return path
	}
	stem, extension := export.SplitFileName(name)
	path := "files/" + blobID + "/" + export.WithExtension(stem, extension)
	f.paths[blobID] = path
	f.order = append(f.order, fileEntry{path: path, storageKey: storageKey, compress: !export.CompressedType(mediaType)})
	return path
}

func jsonTime(millis int64) any { return timestamp.Millis(millis) }

func optionalTime(millis *int64) any {
	if millis == nil {
		return nil
	}
	return jsonTime(*millis)
}

// optional is a nullable column as a JSON value.
func optional[T any](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

// people names user ids as {"id", "name"} and remembers whom it named, for the members of a personal export.
type people struct {
	names map[string]string
	named map[string]bool
}

func (p *people) of(userID *string) any {
	if userID == nil {
		return nil
	}
	var name any
	if value, ok := p.names[*userID]; ok {
		name = value
	}
	p.named[*userID] = true
	return object{"id": *userID, "name": name}
}

// mentionedIn remembers the members that the <@user-id> tokens in text mention.
func (p *people) mentionedIn(text string) {
	tokens := strings.Split(text, "<@")
	for _, token := range tokens[1:] {
		if userID, _, ok := strings.Cut(token, ">"); ok {
			if _, known := p.names[userID]; known {
				p.named[userID] = true
			}
		}
	}
}

type grouped map[string][]any

func (g grouped) push(key string, value any) { g[key] = append(g[key], value) }

// take removes and returns the values of key ([] when none).
func (g grouped) take(key string) []any {
	values, ok := g[key]
	if !ok {
		return []any{}
	}
	delete(g, key)
	return values
}

// each runs scan for every row of query.
func each(ctx context.Context, q db.Querier, query string, args []any, scan func(rows *sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return dbErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return dbErr(err)
		}
	}
	return dbErr(rows.Err())
}

func contents(ctx context.Context, source *source, zip *zipSink) error {
	workspace := source.workspaceID.String()
	people := &people{names: map[string]string{}, named: map[string]bool{}}
	if err := each(ctx, source.db.Pool(), "SELECT id, display_name FROM users WHERE id IN ( "+
		"SELECT user_id FROM memberships WHERE workspace_id = $1 "+
		"UNION SELECT creator_id FROM tasks WHERE workspace_id = $1 "+
		"UNION SELECT author_id FROM task_comments WHERE workspace_id = $1 "+
		"UNION SELECT user_id FROM task_time_entries WHERE workspace_id = $1 "+
		"UNION SELECT created_by FROM task_time_entries WHERE workspace_id = $1 "+
		"UNION SELECT author_id FROM page_comments WHERE workspace_id = $1 "+
		"UNION SELECT chat_messages.author_id FROM chat_messages JOIN chat_conversations "+
		"ON chat_conversations.id = chat_messages.conversation_id "+
		"WHERE chat_conversations.workspace_id = $1)", []any{workspace}, func(rows *sql.Rows) error {
		var userID, name string
		if err := rows.Scan(&userID, &name); err != nil {
			return err
		}
		people.names[userID] = name
		return nil
	}); err != nil {
		return err
	}
	set := &fileSet{paths: map[string]string{}}
	if source.mode == ModeFull {
		if err := taskEntries(ctx, source, zip, people, set); err != nil {
			return err
		}
	}
	if err := pageEntries(ctx, source, zip, people); err != nil {
		return err
	}
	if err := chatEntries(ctx, source, zip, people, set); err != nil {
		return err
	}
	// Last, so a personal export lists only the people that its content named.
	if err := workspaceJSON(ctx, source, zip, people); err != nil {
		return err
	}

	var missing []string
	for _, entry := range set.order {
		stored, err := zip.blob(ctx, source.blobs, entry.path, entry.storageKey, entry.compress)
		if err != nil {
			return err
		}
		if !stored {
			missing = append(missing, entry.path)
		}
	}
	readme := README
	if len(missing) > 0 {
		slog.Warn("export: files missing from storage", "count", len(missing), "workspace_id", workspace)
		readme += "\nFiles that could not be read from storage (not in this archive):\n"
		for _, path := range missing {
			readme += "    " + path + "\n"
		}
	}
	return zip.file("README.txt", []byte(readme))
}

func workspaceJSON(ctx context.Context, source *source, zip *zipSink, people *people) error {
	pool := source.db.Pool()
	workspace := source.workspaceID.String()
	var name string
	var createdAt int64
	if err := pool.QueryRowContext(ctx, "SELECT name, created_at FROM workspaces WHERE id = $1", workspace).
		Scan(&name, &createdAt); err != nil {
		return dbErr(err)
	}
	actor := source.actorID.String()
	exportedBy := people.of(&actor)
	var email *string
	err := pool.QueryRowContext(ctx, "SELECT email FROM users WHERE id = $1", actor).Scan(&email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return dbErr(err)
	}
	if err := zip.json("manifest.json", object{
		"format":         "orbit-workspace-export",
		"version":        1,
		"mode":           string(source.mode),
		"orbit_version":  source.version,
		"exported_at":    source.now,
		"workspace_id":   workspace,
		"workspace_name": name,
		"exported_by":    object{"user_id": actor, "email": optional(email)},
	}); err != nil {
		return err
	}
	personal := source.mode == ModePersonal
	members := []any{}
	if err := each(ctx, pool, "SELECT users.id, users.display_name, users.email, memberships.role, "+
		"memberships.created_at FROM memberships JOIN users ON users.id = memberships.user_id "+
		"WHERE memberships.workspace_id = $1 ORDER BY memberships.created_at, users.id", []any{workspace},
		func(rows *sql.Rows) error {
			var userID, displayName, email, role string
			var joinedAt int64
			if err := rows.Scan(&userID, &displayName, &email, &role, &joinedAt); err != nil {
				return err
			}
			if !personal || people.named[userID] {
				members = append(members, object{"id": userID, "name": displayName, "email": email, "role": role,
					"joined_at": jsonTime(joinedAt)})
			}
			return nil
		}); err != nil {
		return err
	}
	teamspaces, projects, taskFields, customPages := []any{}, []any{}, []any{}, []any{}
	if !personal {
		if teamspaces, projects, taskFields, err = structure(ctx, source); err != nil {
			return err
		}
		if customPages, err = customPageList(ctx, source); err != nil {
			return err
		}
	}
	var saved []any
	if !personal {
		list, err := views.NewStore(source.db).ListViews(ctx, source.workspaceID, source.actorID)
		if err != nil {
			return err
		}
		for _, view := range list {
			if view.State != nil {
				saved = append(saved, object{"id": view.ID, "name": view.Name, "description": view.Description, "icon": view.Icon, "color": view.Color, "visibility": view.Visibility, "state": view.State})
			}
		}
	}
	return zip.json("workspace.json", object{
		"saved_views":  saved,
		"id":           workspace,
		"name":         name,
		"created_at":   jsonTime(createdAt),
		"exported_at":  source.now,
		"exported_by":  exportedBy,
		"members":      members,
		"teamspaces":   teamspaces,
		"projects":     projects,
		"task_fields":  taskFields,
		"custom_pages": customPages,
	})
}

// customPageList is the sidebar's custom pages (a full export is only for owners and admins, who see them all).
func customPageList(ctx context.Context, source *source) ([]any, error) {
	list := []any{}
	err := each(ctx, source.db.Pool(), "SELECT id, slug, name, icon, url, admins_only, created_at, updated_at "+
		"FROM custom_pages WHERE workspace_id = $1 ORDER BY lower(name), id", []any{source.workspaceID.String()},
		func(rows *sql.Rows) error {
			var pageID, slug, name, url string
			var icon *string
			var adminsOnly, createdAt, updatedAt int64
			if err := rows.Scan(&pageID, &slug, &name, &icon, &url, &adminsOnly, &createdAt, &updatedAt); err != nil {
				return err
			}
			list = append(list, object{"id": pageID, "slug": slug, "name": name, "icon": optional(icon), "url": url,
				"admins_only": adminsOnly != 0, "created_at": jsonTime(createdAt), "updated_at": jsonTime(updatedAt)})
			return nil
		})
	return list, err
}

// structure is the teamspaces, the projects with their statuses, labels, milestones, cycles and fields, and the
// workspace's task field gallery.
func structure(ctx context.Context, source *source) (teamspaces, projects, taskFields []any, err error) {
	pool := source.db.Pool()
	args := []any{source.workspaceID.String()}
	teamspaces = []any{}
	if err = each(ctx, pool, "SELECT id, name, icon, created_at FROM teamspaces WHERE workspace_id = $1 "+
		"ORDER BY position, id", args, func(rows *sql.Rows) error {
		var teamspaceID, name string
		var icon *string
		var createdAt int64
		if err := rows.Scan(&teamspaceID, &name, &icon, &createdAt); err != nil {
			return err
		}
		teamspaces = append(teamspaces, object{"id": teamspaceID, "name": name, "icon": optional(icon),
			"created_at": jsonTime(createdAt)})
		return nil
	}); err != nil {
		return
	}
	statuses := grouped{}
	if err = each(ctx, pool, "SELECT id, project_id, name, description, color, category FROM task_statuses "+
		"WHERE workspace_id = $1 ORDER BY position, id", args, func(rows *sql.Rows) error {
		var statusID, projectID, name, description, color, category string
		if err := rows.Scan(&statusID, &projectID, &name, &description, &color, &category); err != nil {
			return err
		}
		statuses.push(projectID, object{"id": statusID, "name": name, "description": description, "color": color,
			"category": category})
		return nil
	}); err != nil {
		return
	}
	labels := grouped{}
	if err = each(ctx, pool, "SELECT id, project_id, name, color FROM labels WHERE workspace_id = $1 "+
		"ORDER BY name, id", args, func(rows *sql.Rows) error {
		var labelID, projectID, name, color string
		if err := rows.Scan(&labelID, &projectID, &name, &color); err != nil {
			return err
		}
		labels.push(projectID, object{"id": labelID, "name": name, "color": color})
		return nil
	}); err != nil {
		return
	}
	milestones := grouped{}
	if err = each(ctx, pool, "SELECT id, project_id, name, description, target_at FROM task_milestones "+
		"WHERE workspace_id = $1 ORDER BY position, id", args, func(rows *sql.Rows) error {
		var milestoneID, projectID, name string
		var description *string
		var targetAt *int64
		if err := rows.Scan(&milestoneID, &projectID, &name, &description, &targetAt); err != nil {
			return err
		}
		milestones.push(projectID, object{"id": milestoneID, "name": name, "description": optional(description),
			"target_at": optionalTime(targetAt)})
		return nil
	}); err != nil {
		return
	}
	cycles := grouped{}
	if err = each(ctx, pool, "SELECT id, project_id, number, name, starts_at, ends_at FROM task_cycles "+
		"WHERE workspace_id = $1 ORDER BY starts_at, id", args, func(rows *sql.Rows) error {
		var cycleID, projectID string
		var number, startsAt, endsAt int64
		var name *string
		if err := rows.Scan(&cycleID, &projectID, &number, &name, &startsAt, &endsAt); err != nil {
			return err
		}
		cycles.push(projectID, object{"id": cycleID, "number": number, "name": optional(name),
			"starts_at": jsonTime(startsAt), "ends_at": jsonTime(endsAt)})
		return nil
	}); err != nil {
		return
	}
	taskFields = []any{}
	if err = each(ctx, pool, "SELECT id, name, kind, options_json, created_at FROM task_fields "+
		"WHERE workspace_id = $1 ORDER BY lower(name), id", args, func(rows *sql.Rows) error {
		var fieldID, name, kind, optionsJSON string
		var createdAt int64
		if err := rows.Scan(&fieldID, &name, &kind, &optionsJSON, &createdAt); err != nil {
			return err
		}
		options, err := doc.Parse([]byte(optionsJSON))
		if err != nil {
			options = []any{}
		}
		taskFields = append(taskFields, object{"id": fieldID, "name": name, "kind": kind, "options": options,
			"created_at": jsonTime(createdAt)})
		return nil
	}); err != nil {
		return
	}
	projectFields := grouped{}
	if err = each(ctx, pool, "SELECT project_task_fields.project_id, project_task_fields.field_id "+
		"FROM project_task_fields JOIN task_fields ON task_fields.id = project_task_fields.field_id "+
		"WHERE task_fields.workspace_id = $1 "+
		"ORDER BY project_task_fields.position, project_task_fields.field_id", args, func(rows *sql.Rows) error {
		var projectID, fieldID string
		if err := rows.Scan(&projectID, &fieldID); err != nil {
			return err
		}
		projectFields.push(projectID, fieldID)
		return nil
	}); err != nil {
		return
	}
	projects = []any{}
	err = each(ctx, pool, "SELECT id, name, project_key, color, deleted_at, created_at FROM projects "+
		"WHERE workspace_id = $1 ORDER BY created_at, id", args, func(rows *sql.Rows) error {
		var projectID, name, key, color string
		var deletedAt *int64
		var createdAt int64
		if err := rows.Scan(&projectID, &name, &key, &color, &deletedAt, &createdAt); err != nil {
			return err
		}
		projects = append(projects, object{"id": projectID, "key": key, "name": name, "color": color,
			"deleted": deletedAt != nil, "created_at": jsonTime(createdAt), "statuses": statuses.take(projectID),
			"labels": labels.take(projectID), "milestones": milestones.take(projectID),
			"cycles": cycles.take(projectID), "fields": projectFields.take(projectID)})
		return nil
	})
	return
}

func taskEntries(ctx context.Context, source *source, zip *zipSink, people *people, set *fileSet) error {
	pool := source.db.Pool()
	args := []any{source.workspaceID.String()}
	fetch := func(query string, scan func(rows *sql.Rows) error) error {
		return each(ctx, pool, query, args, scan)
	}

	assignees := grouped{}
	if err := fetch("SELECT task_assignees.task_id, task_assignees.user_id FROM task_assignees "+
		"JOIN tasks ON tasks.id = task_assignees.task_id WHERE tasks.workspace_id = $1 "+
		"ORDER BY task_assignees.user_id", func(rows *sql.Rows) error {
		var taskID string
		var userID *string
		if err := rows.Scan(&taskID, &userID); err != nil {
			return err
		}
		assignees.push(taskID, people.of(userID))
		return nil
	}); err != nil {
		return err
	}
	labels := grouped{}
	if err := fetch("SELECT task_labels.task_id, labels.id, labels.name FROM task_labels "+
		"JOIN labels ON labels.id = task_labels.label_id WHERE labels.workspace_id = $1 "+
		"ORDER BY labels.name, labels.id", func(rows *sql.Rows) error {
		var taskID, labelID, name string
		if err := rows.Scan(&taskID, &labelID, &name); err != nil {
			return err
		}
		labels.push(taskID, object{"id": labelID, "name": name})
		return nil
	}); err != nil {
		return err
	}
	relations := grouped{}
	if err := fetch("SELECT task_id, related_task_id, type FROM task_relations WHERE workspace_id = $1 "+
		"ORDER BY created_at, id", func(rows *sql.Rows) error {
		var from, to, kind string
		if err := rows.Scan(&from, &to, &kind); err != nil {
			return err
		}
		relation := object{"type": kind, "task_id": from, "related_task_id": to}
		relations.push(from, relation)
		relations.push(to, relation)
		return nil
	}); err != nil {
		return err
	}
	// Attachments of a task (comment_id NULL) and of its comments.
	taskFiles, commentFiles := grouped{}, grouped{}
	if err := fetch("SELECT attachment_references.id, attachment_references.task_id, "+
		"attachment_references.comment_id, attachment_references.display_name, attachment_references.media_type, "+
		"attachment_references.inline, attachment_references.created_at, attachment_blobs.id AS blob_id, "+
		"attachment_blobs.byte_size, attachment_blobs.storage_key, attachment_blobs.deleted_at AS blob_deleted_at "+
		"FROM attachment_references JOIN attachment_blobs ON attachment_blobs.id = attachment_references.blob_id "+
		"WHERE attachment_references.workspace_id = $1 "+
		"ORDER BY attachment_references.created_at, attachment_references.id", func(rows *sql.Rows) error {
		var attachmentID, taskID, name, mediaType, blobID, storageKey string
		var commentID *string
		var inline, createdAt, byteSize int64
		var blobDeletedAt *int64
		if err := rows.Scan(&attachmentID, &taskID, &commentID, &name, &mediaType, &inline, &createdAt, &blobID,
			&byteSize, &storageKey, &blobDeletedAt); err != nil {
			return err
		}
		attachment := object{"id": attachmentID, "blob_id": blobID, "name": name, "media_type": mediaType,
			"size_bytes": byteSize, "inline": inline != 0, "created_at": jsonTime(createdAt),
			"path": set.add(blobID, storageKey, blobDeletedAt, name, mediaType)}
		if commentID != nil {
			commentFiles.push(*commentID, attachment)
		} else {
			taskFiles.push(taskID, attachment)
		}
		return nil
	}); err != nil {
		return err
	}
	comments := grouped{}
	if err := fetch("SELECT task_comments.id, task_comments.task_id, task_comments.parent_id, "+
		"task_comments.author_id, task_comments.author_service_account_id, "+
		"service_accounts.name AS author_service_account_name, task_comments.body, "+
		"task_comments.created_at, task_comments.updated_at FROM task_comments "+
		"LEFT JOIN service_accounts ON service_accounts.id = task_comments.author_service_account_id "+
		"WHERE task_comments.workspace_id = $1 ORDER BY task_comments.created_at, task_comments.id",
		func(rows *sql.Rows) error {
			var commentID, taskID, body string
			var parentID, authorID, accountID, accountName *string
			var createdAt, updatedAt int64
			if err := rows.Scan(&commentID, &taskID, &parentID, &authorID, &accountID, &accountName, &body,
				&createdAt, &updatedAt); err != nil {
				return err
			}
			var account any
			if accountID != nil {
				account = object{"id": *accountID, "name": optional(accountName)}
			}
			comments.push(taskID, object{"id": commentID, "parent_id": optional(parentID),
				"author": people.of(authorID), "author_service_account": account, "body": body,
				"created_at": jsonTime(createdAt), "updated_at": jsonTime(updatedAt),
				"attachments": commentFiles.take(commentID)})
			return nil
		}); err != nil {
		return err
	}
	timeEntries := grouped{}
	if err := fetch("SELECT id, task_id, user_id, minutes, worked_on, note, billable, created_by, comment_id, "+
		"created_at, updated_at FROM task_time_entries WHERE workspace_id = $1 ORDER BY worked_on, created_at, id",
		func(rows *sql.Rows) error {
			var entryID, taskID, workedOn, note string
			var userID, createdBy, commentID *string
			var minutes, billable, createdAt, updatedAt int64
			if err := rows.Scan(&entryID, &taskID, &userID, &minutes, &workedOn, &note, &billable, &createdBy,
				&commentID, &createdAt, &updatedAt); err != nil {
				return err
			}
			timeEntries.push(taskID, object{"id": entryID, "user": people.of(userID), "minutes": minutes,
				"worked_on": workedOn, "note": note, "billable": billable != 0, "created_by": people.of(createdBy),
				"comment_id": optional(commentID), "created_at": jsonTime(createdAt),
				"updated_at": jsonTime(updatedAt)})
			return nil
		}); err != nil {
		return err
	}
	activity := grouped{}
	if err := fetch("SELECT resource_id, action, actor_id, metadata_json, occurred_at FROM audit_events "+
		"WHERE workspace_id = $1 AND resource_type = 'task' AND resource_id IS NOT NULL "+
		"ORDER BY occurred_at, id", func(rows *sql.Rows) error {
		var resourceID, action, metadataJSON string
		var actorID *string
		var occurredAt int64
		if err := rows.Scan(&resourceID, &action, &actorID, &metadataJSON, &occurredAt); err != nil {
			return err
		}
		metadata, err := doc.Parse([]byte(metadataJSON))
		if err != nil {
			metadata = nil
		}
		activity.push(resourceID, object{"action": action, "actor": people.of(actorID),
			"occurred_at": jsonTime(occurredAt), "metadata": metadata})
		return nil
	}); err != nil {
		return err
	}

	type fieldSpec struct {
		kind    tasks.TaskFieldKind
		options []tasks.TaskFieldOption
	}
	specs := map[string]fieldSpec{}
	if err := fetch("SELECT id, kind, options_json FROM task_fields WHERE workspace_id = $1",
		func(rows *sql.Rows) error {
			var fieldID, kind, optionsJSON string
			if err := rows.Scan(&fieldID, &kind, &optionsJSON); err != nil {
				return err
			}
			if parsed, options, ok := tasks.FieldSpec(kind, optionsJSON); ok {
				specs[fieldID] = fieldSpec{kind: parsed, options: options}
			}
			return nil
		}); err != nil {
		return err
	}
	fieldValues := grouped{}
	if err := fetch("SELECT task_field_values.task_id, task_field_values.field_id, task_field_values.value_json "+
		"FROM task_field_values JOIN tasks ON tasks.id = task_field_values.task_id "+
		"WHERE tasks.workspace_id = $1 ORDER BY task_field_values.field_id", func(rows *sql.Rows) error {
		var taskID, fieldID, valueJSON string
		if err := rows.Scan(&taskID, &fieldID, &valueJSON); err != nil {
			return err
		}
		spec, ok := specs[fieldID]
		if !ok {
			return nil
		}
		value, err := doc.Parse([]byte(valueJSON))
		if err != nil {
			return nil
		}
		// As the app reads it: options removed from the field are left out.
		if value, ok := tasks.LiveValue(spec.kind, spec.options, value); ok {
			fieldValues.push(taskID, object{"field_id": fieldID, "value": value})
		}
		return nil
	}); err != nil {
		return err
	}

	// All task rows are read before the first is written, as one batch.
	var taskList []object
	names := export.NewNameSet()
	if err := fetch("SELECT tasks.id, tasks.number, projects.project_key, tasks.project_id, tasks.status_id, "+
		"task_statuses.name AS status_name, tasks.title, tasks.description, tasks.priority, "+
		"tasks.parent_task_id, tasks.creator_id, tasks.source_url, tasks.due_start_at, tasks.due_at, "+
		"tasks.completed_at, tasks.deleted_at, tasks.created_at, tasks.updated_at, "+
		"tasks.milestone_id, task_milestones.name AS milestone_name, tasks.cycle_id, "+
		"task_cycles.number AS cycle_number, tasks.estimate "+
		"FROM tasks JOIN projects ON projects.id = tasks.project_id "+
		"LEFT JOIN task_statuses ON task_statuses.id = tasks.status_id "+
		"LEFT JOIN task_milestones ON task_milestones.id = tasks.milestone_id "+
		"LEFT JOIN task_cycles ON task_cycles.id = tasks.cycle_id "+
		"WHERE tasks.workspace_id = $1 ORDER BY projects.project_key, tasks.number, tasks.id",
		func(rows *sql.Rows) error {
			var taskID, projectKey, projectID, statusID, title, description, priority string
			var number, dueStartAt, dueAt, completedAt, deletedAt, cycleNumber, estimate *int64
			var statusName, parentID, creatorID, sourceURL, milestoneID, milestoneName, cycleID *string
			var createdAt, updatedAt int64
			if err := rows.Scan(&taskID, &number, &projectKey, &projectID, &statusID, &statusName, &title,
				&description, &priority, &parentID, &creatorID, &sourceURL, &dueStartAt, &dueAt, &completedAt,
				&deletedAt, &createdAt, &updatedAt, &milestoneID, &milestoneName, &cycleID, &cycleNumber,
				&estimate); err != nil {
				return err
			}
			key := taskID
			if number != nil {
				key = fmt.Sprintf("%s-%d", projectKey, *number)
			}
			var milestone, cycle any
			if milestoneID != nil {
				milestone = object{"id": *milestoneID, "name": optional(milestoneName)}
			}
			if cycleID != nil {
				cycle = object{"id": *cycleID, "number": optional(cycleNumber)}
			}
			taskList = append(taskList, object{
				"file":           names.Claim(export.SanitizeSegment(key, export.StemMaxChars, "task"), "json"),
				"id":             taskID,
				"key":            key,
				"project_id":     projectID,
				"status":         object{"id": statusID, "name": optional(statusName)},
				"title":          title,
				"description":    description,
				"priority":       priority,
				"parent_task_id": optional(parentID),
				"creator":        people.of(creatorID),
				"source_url":     optional(sourceURL),
				"due_start_at":   optionalTime(dueStartAt),
				"due_at":         optionalTime(dueAt),
				"milestone":      milestone,
				"cycle":          cycle,
				"estimate":       optional(estimate),
				"completed_at":   optionalTime(completedAt),
				"deleted":        deletedAt != nil,
				"deleted_at":     optionalTime(deletedAt),
				"created_at":     jsonTime(createdAt),
				"updated_at":     jsonTime(updatedAt),
				"assignees":      assignees.take(taskID),
				"labels":         labels.take(taskID),
				"relations":      relations.take(taskID),
				"attachments":    taskFiles.take(taskID),
				"comments":       comments.take(taskID),
				"time_entries":   timeEntries.take(taskID),
				"activity":       activity.take(taskID),
				"field_values":   fieldValues.take(taskID),
			})
			return nil
		}); err != nil {
		return err
	}
	for _, task := range taskList {
		if ctx.Err() != nil {
			return ErrCancelled
		}
		file := task["file"].(string)
		delete(task, "file")
		if err := zip.json("tasks/"+file+".json", task); err != nil {
			return err
		}
	}
	return nil
}

// pageError is page_error: what loading the pages failed with.
func pageError(err error) error {
	switch {
	case errors.Is(err, export.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, export.ErrCorrupt):
		return &StorageError{Message: err.Error()}
	}
	return dbErr(err)
}

type pagePath struct{ path, title string }

func pageEntries(ctx context.Context, source *source, zip *zipSink, people *people) error {
	pages, err := pageexport.NewLoader(source.db).LoadWorkspace(ctx, source.workspaceID, source.actorID, "pages",
		source.mode == ModePersonal)
	if err != nil {
		return pageError(err)
	}
	if len(pages.Pages) == 0 {
		return nil
	}
	unlimited := export.Limits{MaxPages: math.MaxInt, MaxBytes: math.MaxUint64}
	plan, err := export.MakePlan(pages, source.workspaceID, source.origin, source.now, unlimited)
	if err != nil {
		return pageError(err)
	}
	markdown := map[id.ID]string{}
	for _, entry := range plan.Entries {
		if !entry.Page.IsZero() {
			markdown[entry.Page] = entry.Path
		}
	}
	paths := map[string]pagePath{}
	for _, page := range pages.Pages {
		if path, ok := markdown[page.ID]; ok {
			paths[page.ID.String()] = pagePath{path: path, title: page.Title}
		}
	}
	pageFiles := map[id.ID][]any{}
	for _, entry := range plan.Entries {
		if entry.Asset == nil {
			if err := zip.file(entry.Path, []byte(entry.Text)); err != nil {
				return err
			}
			continue
		}
		file := pages.Files[*entry.Asset]
		stored, err := zip.blob(ctx, source.blobs, entry.Path, file.StorageKey, entry.Compress)
		if err != nil {
			return err
		}
		var path any
		if stored {
			path = entry.Path
		}
		pageFiles[entry.Asset.PageID] = append(pageFiles[entry.Asset.PageID], object{"id": file.ID.String(),
			"blob_id": file.BlobID.String(), "name": file.FileName, "media_type": file.MimeType,
			"size_bytes": file.SizeBytes, "path": path})
	}

	pool := source.db.Pool()
	workspace := source.workspaceID.String()
	type pageDetails struct {
		teamspaceID, creatorID *string
		position               int64
		createdAt, updatedAt   int64
	}
	details := map[string]pageDetails{}
	if err := each(ctx, pool, "SELECT id, teamspace_id, position, creator_id, created_at, updated_at FROM pages "+
		"WHERE workspace_id = $1 AND deleted_at IS NULL", []any{workspace}, func(rows *sql.Rows) error {
		var pageID string
		var row pageDetails
		if err := rows.Scan(&pageID, &row.teamspaceID, &row.position, &row.creatorID, &row.createdAt,
			&row.updatedAt); err != nil {
			return err
		}
		details[pageID] = row
		return nil
	}); err != nil {
		return err
	}
	// Write one file per version to keep the size limit independent of the page's age.
	history := map[string][]string{}
	if err := each(ctx, pool, "SELECT v.page_id, v.id, v.title, v.icon, v.content_json, v.created_at "+
		"FROM page_versions v JOIN pages p ON p.id = v.page_id AND p.workspace_id = v.workspace_id "+
		"WHERE v.workspace_id = $1 AND p.deleted_at IS NULL AND (p.teamspace_id IS NOT NULL OR p.owner_id = $2) "+
		"ORDER BY v.created_at, v.id", []any{workspace, source.actorID}, func(rows *sql.Rows) error {
		var pageID, versionID, title, body string
		var icon *string
		var created int64
		if err := rows.Scan(&pageID, &versionID, &title, &icon, &body, &created); err != nil {
			return err
		}
		if _, ok := paths[pageID]; !ok {
			return nil
		}
		history[pageID] = append(history[pageID], versionID)
		return zip.json("history/"+pageID+"/"+versionID+".json", object{"title": title, "icon": icon, "content": json.RawMessage(body), "created_at": jsonTime(created)})
	}); err != nil {
		return err
	}
	// Store cells on the row page so its body, comments and files keep the same identity.
	columns := map[id.ID][]databases.DatabaseProperty{}
	cells := map[id.ID][]any{}
	for databaseID, data := range pages.Databases {
		table, ok := data.(*databases.ExportDatabase)
		if !ok || markdown[databaseID] == "" {
			continue
		}
		for _, prop := range table.Properties {
			col := prop.Output()
			switch col.Type {
			case databases.TypeRelation, databases.TypeRollup, databases.TypeFormula, databases.TypeFiles,
				databases.TypeUniqueID, databases.TypeButton, databases.TypeCreatedBy, databases.TypeCreatedTime, databases.TypeLastEditedBy, databases.TypeLastEditedTime:
				col.Type, col.Config = databases.TypeText, object{}
			}
			columns[databaseID] = append(columns[databaseID], col)
		}
		for _, record := range table.Rows {
			values := []any{}
			for index, prop := range table.Properties {
				col := columns[databaseID][index]
				var value any
				if col.Type != prop.Kind.Type {
					value = databases.ExportCellText(prop, record, pages.Members)
				} else if cell, ok := record.Values[prop.ID]; ok {
					value = cell.ToJSON()
					for _, member := range cell.People {
						people.named[member.String()] = true
					}
				}
				if value != nil && value != "" {
					values = append(values, object{"property_id": col.ID, "value": value})
				}
			}
			cells[record.ID] = values
		}
	}
	for _, page := range pages.Pages {
		pageID := page.ID.String()
		location, ok := paths[pageID]
		row, found := details[pageID]
		if !ok || !found {
			continue
		}
		var parentID any
		if page.ParentID != nil {
			parentID = page.ParentID.String()
		}
		filesOfPage := pageFiles[page.ID]
		if filesOfPage == nil {
			filesOfPage = []any{}
		}
		delete(pageFiles, page.ID)
		entry := object{
			"id":           pageID,
			"parent_id":    parentID,
			"teamspace_id": optional(row.teamspaceID),
			"title":        page.Title,
			"icon":         optional(page.Icon),
			"cover_url":    optional(page.CoverURL),
			"position":     row.position,
			"created_by":   people.of(row.creatorID),
			"created_at":   jsonTime(row.createdAt),
			"updated_at":   jsonTime(row.updatedAt),
			"content":      page.Content,
			"files":        filesOfPage,
		}
		if versions := history[pageID]; len(versions) > 0 {
			entry["versions"] = versions
		}
		if cols, ok := columns[page.ID]; ok {
			entry["database_columns"] = cols
		}
		if rowCells, ok := cells[page.ID]; ok {
			entry["database_cells"] = rowCells
		}
		if err := zip.json(strings.TrimSuffix(location.path, ".md")+".blocknote.json", entry); err != nil {
			return err
		}
	}

	// Threads first, so only the comments of exported pages name their authors.
	type thread struct {
		id    string
		value object
	}
	threads := map[string][]thread{}
	var order []string
	exported := map[string]bool{}
	if err := each(ctx, pool, "SELECT id, page_id, created_by, quote, resolved_at, resolved_by, created_at "+
		"FROM page_threads WHERE workspace_id = $1 ORDER BY created_at, id", []any{workspace},
		func(rows *sql.Rows) error {
			var threadID, pageID string
			var createdBy, quote, resolvedBy *string
			var resolvedAt *int64
			var createdAt int64
			if err := rows.Scan(&threadID, &pageID, &createdBy, &quote, &resolvedAt, &resolvedBy,
				&createdAt); err != nil {
				return err
			}
			if _, ok := paths[pageID]; !ok {
				return nil
			}
			if _, seen := threads[pageID]; !seen {
				order = append(order, pageID)
			}
			exported[threadID] = true
			threads[pageID] = append(threads[pageID], thread{id: threadID, value: object{"id": threadID,
				"quote": optional(quote), "created_by": people.of(createdBy), "created_at": jsonTime(createdAt),
				"resolved_at": optionalTime(resolvedAt), "resolved_by": people.of(resolvedBy)}})
			return nil
		}); err != nil {
		return err
	}
	if len(order) == 0 {
		return nil
	}
	comments := grouped{}
	if err := each(ctx, pool, "SELECT id, thread_id, author_id, body_text, created_at, edited_at, deleted_at "+
		"FROM page_comments WHERE workspace_id = $1 ORDER BY created_at, id", []any{workspace},
		func(rows *sql.Rows) error {
			var commentID, threadID, body string
			var authorID *string
			var createdAt int64
			var editedAt, deletedAt *int64
			if err := rows.Scan(&commentID, &threadID, &authorID, &body, &createdAt, &editedAt,
				&deletedAt); err != nil {
				return err
			}
			if !exported[threadID] {
				return nil
			}
			comments.push(threadID, object{"id": commentID, "author": people.of(authorID), "body": body,
				"created_at": jsonTime(createdAt), "edited_at": optionalTime(editedAt), "deleted": deletedAt != nil})
			return nil
		}); err != nil {
		return err
	}
	list := make([]any, 0, len(order))
	for _, pageID := range order {
		location := paths[pageID]
		items := make([]any, 0, len(threads[pageID]))
		for _, thread := range threads[pageID] {
			thread.value["comments"] = comments.take(thread.id)
			items = append(items, thread.value)
		}
		list = append(list, object{"page_id": pageID, "title": location.title, "path": location.path,
			"threads": items})
	}
	return zip.json("pages/comments.json", list)
}

type conversation struct {
	id, kind, name   string
	topic, createdBy *string
	isDefault        int64
	archivedAt       *int64
	createdAt        int64
}

func chatEntries(ctx context.Context, source *source, zip *zipSink, people *people, set *fileSet) error {
	pool := source.db.Pool()
	personal := int64(0)
	if source.mode == ModePersonal {
		personal = 1
	}
	var conversations []conversation
	if err := each(ctx, pool, "SELECT id, kind, name, topic, is_default, archived_at, created_by, created_at "+
		"FROM chat_conversations WHERE workspace_id = $1 AND ((kind = 'public' AND $3 = 0) "+
		"OR (kind <> 'public' AND EXISTS (SELECT 1 FROM chat_members "+
		"WHERE chat_members.conversation_id = chat_conversations.id AND chat_members.user_id = $2))) "+
		"ORDER BY kind DESC, name, id", []any{source.workspaceID.String(), source.actorID.String(), personal},
		func(rows *sql.Rows) error {
			var c conversation
			if err := rows.Scan(&c.id, &c.kind, &c.name, &c.topic, &c.isDefault, &c.archivedAt, &c.createdBy,
				&c.createdAt); err != nil {
				return err
			}
			conversations = append(conversations, c)
			return nil
		}); err != nil {
		return err
	}
	names := export.NewNameSet()
	for _, c := range conversations {
		if ctx.Err() != nil {
			return ErrCancelled
		}
		args := []any{c.id}
		var memberIDs []string
		if err := each(ctx, pool, "SELECT user_id FROM chat_members WHERE conversation_id = $1 "+
			"ORDER BY joined_at, user_id", args, func(rows *sql.Rows) error {
			var userID string
			if err := rows.Scan(&userID); err != nil {
				return err
			}
			memberIDs = append(memberIDs, userID)
			return nil
		}); err != nil {
			return err
		}
		type reaction struct{ emoji, user string }
		reactions := map[string][]reaction{}
		if err := each(ctx, pool, "SELECT chat_reactions.message_id, chat_reactions.emoji, chat_reactions.user_id "+
			"FROM chat_reactions JOIN chat_messages ON chat_messages.id = chat_reactions.message_id "+
			"WHERE chat_messages.conversation_id = $1 ORDER BY chat_reactions.created_at, chat_reactions.user_id",
			args, func(rows *sql.Rows) error {
				var messageID string
				var r reaction
				if err := rows.Scan(&messageID, &r.emoji, &r.user); err != nil {
					return err
				}
				reactions[messageID] = append(reactions[messageID], r)
				return nil
			}); err != nil {
			return err
		}
		messageFiles := grouped{}
		if err := each(ctx, pool, "SELECT chat_message_files.id, chat_message_files.message_id, "+
			"chat_message_files.file_name, chat_message_files.mime_type, chat_message_files.size_bytes, "+
			"chat_message_files.created_at, attachment_blobs.id AS blob_id, attachment_blobs.storage_key, "+
			"attachment_blobs.deleted_at AS blob_deleted_at FROM chat_message_files "+
			"JOIN attachment_blobs ON attachment_blobs.id = chat_message_files.blob_id "+
			"WHERE chat_message_files.conversation_id = $1 AND chat_message_files.message_id IS NOT NULL "+
			"ORDER BY chat_message_files.created_at, chat_message_files.id", args, func(rows *sql.Rows) error {
			var fileID, messageID, name, mediaType, blobID, storageKey string
			var size, createdAt int64
			var blobDeletedAt *int64
			if err := rows.Scan(&fileID, &messageID, &name, &mediaType, &size, &createdAt, &blobID, &storageKey,
				&blobDeletedAt); err != nil {
				return err
			}
			messageFiles.push(messageID, object{"id": fileID, "blob_id": blobID, "name": name,
				"media_type": mediaType, "size_bytes": size,
				"path": set.add(blobID, storageKey, blobDeletedAt, name, mediaType)})
			return nil
		}); err != nil {
			return err
		}
		messages := []any{}
		roots := map[string]int{}
		if err := each(ctx, pool, "SELECT id, thread_root_id, kind, author_id, body, reply_to_id, forward_of_id, "+
			"pinned_at, edited_at, deleted_at, created_at, bot_name, blocks FROM chat_messages "+
			"WHERE conversation_id = $1 ORDER BY id", args, func(rows *sql.Rows) error {
			var messageID, kind, body string
			var threadRoot, authorID, replyTo, forwardOf, botName, blocks *string
			var pinnedAt, editedAt, deletedAt *int64
			var createdAt int64
			if err := rows.Scan(&messageID, &threadRoot, &kind, &authorID, &body, &replyTo, &forwardOf, &pinnedAt,
				&editedAt, &deletedAt, &createdAt, &botName, &blocks); err != nil {
				return err
			}
			var emojis []string
			users := map[string][]any{}
			for _, r := range reactions[messageID] {
				if _, seen := users[r.emoji]; !seen {
					emojis = append(emojis, r.emoji)
				}
				user := r.user
				users[r.emoji] = append(users[r.emoji], people.of(&user))
			}
			delete(reactions, messageID)
			grouped := make([]any, 0, len(emojis))
			for _, emoji := range emojis {
				grouped = append(grouped, object{"emoji": emoji, "users": users[emoji]})
			}
			message := object{"id": messageID, "kind": kind, "author": people.of(authorID)}
			// Set when an integration (an incoming webhook) posted it; author set the webhook up.
			if botName != nil {
				message["bot_name"] = *botName
			}
			// An integration's card, as it was posted (body is its plain text).
			if blocks != nil {
				if parsed, err := doc.Parse([]byte(*blocks)); err == nil {
					message["blocks"] = parsed
				}
			}
			people.mentionedIn(body)
			message["body"] = body
			message["created_at"] = jsonTime(createdAt)
			message["edited_at"] = optionalTime(editedAt)
			message["deleted"] = deletedAt != nil
			message["pinned"] = pinnedAt != nil
			message["reply_to_id"] = optional(replyTo)
			message["forward_of_id"] = optional(forwardOf)
			message["reactions"] = grouped
			message["files"] = messageFiles.take(messageID)
			if threadRoot != nil {
				if index, ok := roots[*threadRoot]; ok {
					root := messages[index].(object)
					root["replies"] = append(root["replies"].([]any), message)
					return nil
				}
			}
			message["replies"] = []any{}
			roots[messageID] = len(messages)
			messages = append(messages, message)
			return nil
		}); err != nil {
			return err
		}
		title := c.name
		if c.kind == "dm" {
			var others []string
			for _, member := range memberIDs {
				if name, ok := people.names[member]; ok {
					others = append(others, name)
				}
			}
			title = "DM - " + strings.Join(others, ", ")
		}
		file := names.Claim(export.SanitizeSegment(title, export.StemMaxChars, "conversation"), "json")
		members := make([]any, 0, len(memberIDs))
		for _, member := range memberIDs {
			members = append(members, people.of(&member))
		}
		if err := zip.json("chat/"+file+".json", object{
			"id":         c.id,
			"kind":       c.kind,
			"name":       c.name,
			"topic":      optional(c.topic),
			"default":    c.isDefault != 0,
			"archived":   c.archivedAt != nil,
			"created_by": people.of(c.createdBy),
			"created_at": jsonTime(c.createdAt),
			"members":    members,
			"messages":   messages,
		}); err != nil {
			return err
		}
	}
	return nil
}
