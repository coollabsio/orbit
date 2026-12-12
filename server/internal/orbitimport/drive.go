package orbitimport

// The Drive side of an import. A shared drive is created again with its members (matched by email; a person without
// an account here, a guest or a suspended member is left out, and the importer becomes a manager). A My Drive goes to
// the member it belongs to (the importer, in a personal import); when that member has a My Drive already (there is
// only one), the items go into a new folder named after the import. Folders and files get new ids, parents before
// children (the archive lists them in that order); names are validated and made unique among the items already
// there. An item deeper than drive.MaxDepth is moved up into the deepest folder that fits instead of being left
// out. Shares are matched by email like members.
//
// The file bytes are copied out of the archive to a temporary file, staged and hashed outside any write
// transaction; rows go in with multi-row inserts, about driveBatchRows to a transaction. Each source drive and item
// records a link in orbit_import_links in the same transaction as its row, so a run that stops can run again and
// finds what is done. Nothing is announced: no notice, no live event.

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

const (
	// driveBatchRows is the rows of one write transaction.
	driveBatchRows = 200
	// driveBatchFiles is the files of one write transaction: the staged bytes of a batch wait on disk until it
	// commits.
	driveBatchFiles = 16
	// driveBatchBytes is the staged bytes of one write transaction.
	driveBatchBytes uint64 = 1024 * 1024 * 1024
	// maxSkippedListed is the files left out that the report names.
	maxSkippedListed = 200
	// driveInsertRows is the rows of one multi-row statement of shares or links.
	driveInsertRows = 500
	itemNameChars   = 255
	driveNameChars  = 100
	drivesIndex     = "drive/drives.json"
)

func itemsPrefix(driveID string) string { return "drive/" + driveID + "/items-" }

// driveTree is the drives of the archive with their item counts.
func driveTree(archive *Archive, mode workspaceexport.ExportMode) ([]TreeDrive, error) {
	drives := []TreeDrive{}
	if _, ok := archive.Size(drivesIndex); !ok {
		return drives, nil
	}
	var index DriveIndex
	if err := archive.ReadJSON(drivesIndex, &index); err != nil {
		return nil, err
	}
	for _, source := range index.Drives {
		// A personal archive holds only the member's My Drive; a crafted one does not bring a shared drive.
		if source.ID == "" || mode == workspaceexport.ModePersonal && source.Kind != "personal" {
			continue
		}
		var itemCount uint64
		for _, path := range archive.Paths(itemsPrefix(source.ID), ".json") {
			var items []DriveItem
			if err := archive.ReadJSON(path, &items); err != nil {
				return nil, err
			}
			itemCount += uint64(len(items))
		}
		name := "My Drive"
		var ownerName *string
		if source.Kind == "personal" {
			if source.Owner != nil && source.Owner.Name != nil {
				if owner := notion.Clamp(*source.Owner.Name, driveNameChars, 400); strings.TrimSpace(owner) != "" {
					ownerName = &owner
				}
			}
		} else {
			name = ""
			if source.Name != nil {
				name = notion.Clamp(*source.Name, driveNameChars, 400)
			}
		}
		drives = append(drives, TreeDrive{ID: source.ID, Kind: source.Kind, Name: name, OwnerName: ownerName,
			ItemCount: itemCount})
	}
	return drives, nil
}

// slot is where the children of a source folder go.
type slot struct {
	// id is nil for the top of the drive.
	id *id.ID
	// depth is the folders from the top of the drive to this one; 0 for the top itself.
	depth int64
	// parent is the folder this one sits in, for items that no longer fit below it.
	parent *id.ID
}

type driveState struct {
	driveID id.ID
	// owner is the member whose My Drive this is.
	owner   *id.ID
	root    slot
	folders map[string]slot
}

type driveShareRow struct {
	itemID, userID, sharedBy id.ID
	role                     string
}

// pendingItem is one folder or file waiting for its transaction.
type pendingItem struct {
	sourceID             string
	id                   id.ID
	parent               *id.ID
	folder               bool
	name                 string
	declaredType         *string
	createdBy, updatedBy id.ID
	createdAt, updatedAt timestamp.Millis
	staged               *files.StagedUpload
	shares               []driveShareRow
}

type driveInsert struct {
	id                   id.ID
	parent               *id.ID
	folder               bool
	name                 string
	blobID, mediaType    *string
	size                 int64
	createdBy, updatedBy id.ID
	createdAt, updatedAt timestamp.Millis
}

func (s *Service) importDrives(ctx context.Context, r *run) error {
	if len(r.selection.DriveIDs) == 0 {
		return nil
	}
	selected := map[string]bool{}
	for _, driveID := range r.selection.DriveIDs {
		selected[driveID] = true
	}
	var index DriveIndex
	if _, ok := r.archive.Size(drivesIndex); ok {
		if err := r.archive.ReadJSON(drivesIndex, &index); err != nil {
			return err
		}
	}
	manifest, err := r.archive.Manifest()
	if err != nil {
		return err
	}
	var maxFileBytes int64
	if err := s.db.Pool().QueryRowContext(ctx, "SELECT drive_max_file_bytes FROM instance_settings WHERE id = 1").
		Scan(&maxFileBytes); err != nil {
		return err
	}
	maxFile := uint64(max(maxFileBytes, 0))
	// The items count toward the progress once, not again when the job runs after a stop.
	if r.report.DriveItemsPlanned == 0 {
		counts, err := driveTree(r.archive, r.mode)
		if err != nil {
			return err
		}
		var planned uint64
		for _, counted := range counts {
			if selected[counted.ID] {
				planned += counted.ItemCount
			}
		}
		r.report.DriveItemsPlanned = max(planned, 1)
		if _, err := s.exec(ctx, "UPDATE orbit_imports SET total = total + $1, updated_at = $2 WHERE id = $3",
			int64(min(planned, uint64(1)<<63-1)), timestamp.Now(), r.importID); err != nil {
			return err
		}
		if err := s.saveReport(ctx, r); err != nil {
			return err
		}
	}
	for i := range index.Drives {
		source := &index.Drives[i]
		if !selected[source.ID] || r.mode == workspaceexport.ModePersonal && source.Kind != "personal" {
			continue
		}
		stop, err := s.shouldStop(ctx, r)
		if err != nil {
			return err
		}
		if !stop {
			stop, err = s.importDrive(ctx, r, source, manifest.WorkspaceName, maxFile)
		}
		if err != nil {
			if failure := failureOf(err); failure.Kind == taskimport.Item {
				slog.Warn("a drive could not be imported", "drive", source.ID, "error", failure.Message)
				continue
			}
			return err
		}
		if stop {
			if err := s.saveReport(ctx, r); err != nil {
				return err
			}
			return taskimport.Stopped(r.job)
		}
	}
	return nil
}

// importDrive imports the items of one drive; true when the import stopped.
func (s *Service) importDrive(ctx context.Context, r *run, source *Drive, workspaceName string,
	maxFile uint64) (bool, error) {
	state, err := s.ensureDrive(ctx, r, source, workspaceName)
	if err != nil || state == nil {
		return false, err
	}
	var pending []pendingItem
	// The staged files of rows that never reach a transaction are given up.
	giveUp := func(err error) (bool, error) {
		s.discardPending(ctx, pending)
		return false, err
	}
	for _, path := range r.archive.Paths(itemsPrefix(source.ID), ".json") {
		var items []DriveItem
		if err := r.archive.ReadJSON(path, &items); err != nil {
			return giveUp(taskimport.ItemFailure(err.Error()))
		}
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.ID)
		}
		existing, err := s.existingDriveItems(ctx, r, state.driveID, ids)
		if err != nil {
			return giveUp(err)
		}
		for i := range items {
			item := &items[i]
			stop, err := s.shouldStop(ctx, r)
			if err != nil {
				return giveUp(err)
			}
			if stop {
				return true, s.flushDrive(ctx, r, state, &pending)
			}
			parentSlot, ok := state.root, true
			if item.ParentID != nil {
				parentSlot, ok = state.folders[*item.ParentID]
			}
			if !ok {
				slog.Warn("a drive item was left out: its folder was not imported", "item", item.ID)
				continue
			}
			folder := item.Kind == "folder"
			if item.ID == "" || !folder && item.Kind != "file" {
				continue
			}
			if found, ok := existing[item.ID]; ok {
				// Trashed or moved to another drive since an earlier run: left there, with what was in it.
				if folder && found.here {
					depth := parentSlot.depth
					if sameID(found.parent, parentSlot.id) {
						depth++
					}
					folderID := found.id
					state.folders[item.ID] = slot{id: &folderID, depth: depth, parent: found.parent}
				}
				continue
			}
			name, ok := validName(item.Name, itemNameChars)
			if !ok {
				slog.Warn("a drive item was left out: its name is not valid", "item", item.ID)
				continue
			}
			parent, depth := parentSlot.id, parentSlot.depth+1
			if parentSlot.depth+1 > drive.MaxDepth {
				parent, depth = parentSlot.parent, parentSlot.depth
			}
			var staged *files.StagedUpload
			if !folder {
				staged, err = s.stageDriveFile(ctx, r, item, name, maxFile)
				if err != nil {
					return giveUp(err)
				}
				if staged == nil {
					continue
				}
			}
			itemID := id.New()
			if folder {
				state.folders[item.ID] = slot{id: &itemID, depth: depth, parent: parent}
			}
			createdBy := r.drivePerson(item.CreatedBy)
			updatedBy := createdBy
			if item.UpdatedBy != nil {
				updatedBy = r.drivePerson(item.UpdatedBy)
			}
			var shares []driveShareRow
			for _, share := range item.Shares {
				if share.User == nil {
					continue
				}
				user := r.member(share.User.ID, share.User.Name)
				if user == nil {
					continue
				}
				role, ok := driveRole(share.Role, false)
				if !ok {
					continue
				}
				if !sameID(user, state.owner) {
					shares = append(shares, driveShareRow{itemID: itemID, userID: *user, role: role,
						sharedBy: r.drivePerson(share.SharedBy)})
				}
			}
			pending = append(pending, pendingItem{sourceID: item.ID, id: itemID, parent: parent, folder: folder,
				name: name, declaredType: item.MediaType, createdBy: createdBy, updatedBy: updatedBy,
				createdAt: sourceTime(item.CreatedAt), updatedAt: sourceTime(item.UpdatedAt), staged: staged,
				shares: shares})
			stagedFiles, stagedBytes := 0, uint64(0)
			for _, row := range pending {
				if row.staged != nil {
					stagedFiles++
					stagedBytes += row.staged.SizeBytes
				}
			}
			if len(pending) >= driveBatchRows || stagedFiles >= driveBatchFiles || stagedBytes >= driveBatchBytes {
				if err := s.flushDrive(ctx, r, state, &pending); err != nil {
					return false, err
				}
			}
		}
		if err := s.flushDrive(ctx, r, state, &pending); err != nil {
			return false, err
		}
	}
	return false, nil
}

func sameID(a, b *id.ID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// driveRole is a role of the archive as the stored name; never the owner, and a manager only where manager is
// allowed.
func driveRole(value string, manager bool) (string, bool) {
	role := drive.ParseRole(value)
	if role == drive.RoleNone || role == drive.Owner || !manager && role == drive.Manager {
		return "", false
	}
	return role.String(), true
}

// drivePerson is who an imported record names: the member here with that person's email, else the importer. In a
// personal import the archive is the importer's own upload, so the importer is everyone.
func (r *run) drivePerson(person *Person) id.ID {
	if r.mode == workspaceexport.ModePersonal || person == nil {
		return r.userID
	}
	if member := r.member(person.ID, person.Name); member != nil {
		return *member
	}
	return r.userID
}

// validName is the name as an item name: valid as it is, else with "/" and control characters replaced and cut to
// limit characters.
func validName(name string, limit int) (string, bool) {
	if valid, err := drive.ItemName(name); err == nil {
		return valid, true
	}
	var cleaned strings.Builder
	count := 0
	for _, c := range name {
		if count == limit {
			break
		}
		if c == '/' || unicode.IsControl(c) {
			c = '_'
		}
		cleaned.WriteRune(c)
		count++
	}
	valid, err := drive.ItemName(cleaned.String())
	return valid, err == nil
}

type existingItem struct {
	id     id.ID
	parent *id.ID
	// here: still in the drive and not in the trash.
	here bool
}

// existingDriveItems is the new ids of the page's items that an earlier run imported, with the folder each sits in
// and whether it is still in driveID and not in the trash.
func (s *Service) existingDriveItems(ctx context.Context, r *run, driveID id.ID,
	ids []string) (map[string]existingItem, error) {
	found := map[string]existingItem{}
	if len(ids) == 0 {
		return found, nil
	}
	query := db.NewSqlBuilder("SELECT orbit_import_links.source_id, drive_items.id, drive_items.drive_id, " +
		"drive_items.parent_id, drive_items.trashed_at FROM orbit_import_links " +
		"JOIN drive_items ON drive_items.id = orbit_import_links.orbit_id WHERE orbit_import_links.workspace_id = ")
	query.PushBind(r.workspaceID.String()).Push(" AND orbit_import_links.source_workspace_id = ").
		PushBind(r.sourceWorkspaceID).Push(" AND orbit_import_links.scope = ").PushBind(r.linkScope).
		Push(" AND orbit_import_links.kind = 'drive_item' AND orbit_import_links.source_id IN (")
	list := query.Separated(", ")
	for _, value := range ids {
		list.PushBind(value)
	}
	query.Push(")")
	rows, err := s.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sourceID, rawID, rawDrive string
		var rawParent *string
		var trashedAt *int64
		if err := rows.Scan(&sourceID, &rawID, &rawDrive, &rawParent, &trashedAt); err != nil {
			return nil, err
		}
		itemID, err := id.Parse(rawID)
		if err != nil {
			continue
		}
		var parent *id.ID
		if rawParent != nil {
			if parsed, err := id.Parse(*rawParent); err == nil {
				parent = &parsed
			}
		}
		found[sourceID] = existingItem{id: itemID, parent: parent,
			here: trashedAt == nil && rawDrive == driveID.String()}
	}
	return found, rows.Err()
}

// ensureDrive is the drive the items go to, created (with its members) the first time. nil when the drive is left
// out.
func (s *Service) ensureDrive(ctx context.Context, r *run, source *Drive, workspaceName string) (*driveState, error) {
	personal := source.Kind == "personal"
	if !personal && source.Kind != "shared" {
		return nil, nil
	}
	var owner *id.ID
	switch {
	case !personal:
	case r.mode == workspaceexport.ModePersonal:
		owner = &r.userID
	case source.Owner != nil:
		owner = r.member(source.Owner.ID, source.Owner.Name)
	}
	if personal && owner == nil {
		slog.Warn("a My Drive was left out: its owner has no account here", "drive", source.ID)
		return nil, nil
	}
	rootSource := source.ID + "#root"
	// A drive that was deleted since an earlier run is made again; it gets nothing from this run otherwise.
	linked, err := s.linked(ctx, r, "drive", source.ID)
	if err != nil {
		return nil, err
	}
	if linked != nil {
		var live int64
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM drives WHERE id = $1 AND deleted_at IS NULL",
			linked.String()).Scan(&live); err != nil {
			return nil, err
		}
		if live == 0 {
			linked = nil
		}
	}
	if linked != nil {
		root := slot{}
		folder, err := s.linked(ctx, r, "drive_item", rootSource)
		if err != nil {
			return nil, err
		}
		if folder != nil {
			// The folder of a merge that was trashed or moved to another drive since: the drive is left alone, not
			// filled again.
			var live int64
			if err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM drive_items WHERE id = $1 "+
				"AND drive_id = $2 AND trashed_at IS NULL", folder.String(), linked.String()).Scan(&live); err != nil {
				return nil, err
			}
			if live == 0 {
				slog.Warn("a drive was left out: its import folder is in the trash or another drive", "drive",
					source.ID)
				return nil, nil
			}
			root = slot{id: folder, depth: 1}
		}
		return &driveState{driveID: *linked, owner: owner, root: root, folders: map[string]slot{}}, nil
	}

	now := timestamp.Now()
	// Members are matched before the transaction: the lookup records unmatched people in the report.
	type driveMember struct {
		userID id.ID
		role   string
	}
	var members []driveMember
	if !personal {
		for _, member := range source.Members {
			if member.User == nil {
				continue
			}
			user := r.member(member.User.ID, member.User.Name)
			if user == nil {
				continue
			}
			role, ok := driveRole(member.Role, true)
			if !ok {
				continue
			}
			if *user != r.userID {
				members = append(members, driveMember{*user, role})
			}
		}
	}
	var project *id.ID
	if source.ProjectID != nil && !personal {
		if project, err = s.linked(ctx, r, "project", *source.ProjectID); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.WorkspaceTransaction(ctx, r.workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	root := slot{}
	var driveID id.ID
	if owner != nil {
		driveID = id.New()
		result, err := tx.ExecContext(ctx, "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, "+
			"created_at, updated_at, version) VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0) ON CONFLICT DO NOTHING",
			driveID.String(), r.workspaceID.String(), owner.String(), now)
		if err != nil {
			return nil, err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if inserted != 1 {
			// The member has a My Drive: the items go into a folder of it.
			var existing string
			if err := tx.QueryRowContext(ctx, "SELECT id FROM drives WHERE workspace_id = $1 AND kind = 'personal' "+
				"AND owner_user_id = $2 AND deleted_at IS NULL", r.workspaceID.String(), owner.String()).
				Scan(&existing); err != nil {
				return nil, err
			}
			if driveID, err = id.Parse(existing); err != nil {
				return nil, taskimport.FatalFailure("Stored drive data is invalid.")
			}
			wanted, ok := validName("Imported from "+notion.Clamp(workspaceName, 80, 320), itemNameChars)
			if !ok {
				wanted = "Imported drive"
			}
			name, err := drive.UniqueName(ctx, tx, driveID, nil, wanted, false)
			if err != nil {
				return nil, err
			}
			folder := id.New()
			if err := insertDriveRows(ctx, tx, r, driveID, []driveInsert{{id: folder, folder: true, name: name,
				createdBy: *owner, updatedBy: *owner, createdAt: now, updatedAt: now}}); err != nil {
				return nil, err
			}
			if err := recordLinkIn(ctx, tx, r.workspaceID, r.sourceWorkspaceID, r.linkScope, "drive_item",
				rootSource, folder); err != nil {
				return nil, err
			}
			root = slot{id: &folder, depth: 1}
		}
	} else {
		driveID = id.New()
		// The Drive API's limit of a drive name.
		name, ok := "", false
		if source.Name != nil {
			name, ok = validName(firstChars(*source.Name, driveNameChars), driveNameChars)
		}
		if !ok {
			name = "Imported drive"
		}
		// A project has at most one drive.
		if project != nil {
			var taken int64
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM drives WHERE project_id = $1 "+
				"AND deleted_at IS NULL", project.String()).Scan(&taken); err != nil {
				return nil, err
			}
			if taken > 0 {
				project = nil
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO drives (id, workspace_id, kind, name, project_id, created_by, "+
			"created_at, updated_at, version) VALUES ($1, $2, 'shared', $3, $4, $5, $6, $6, 0)", driveID.String(),
			r.workspaceID.String(), name, idText(project), r.userID.String(), now); err != nil {
			return nil, err
		}
		members = append([]driveMember{{r.userID, "manager"}}, members...)
		query := db.NewSqlBuilder("INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) VALUES ")
		for index, member := range members {
			if index > 0 {
				query.Push(", ")
			}
			query.Push("(").PushBind(driveID.String()).Push(", ").PushBind(member.userID.String()).Push(", ").
				PushBind(member.role).Push(", ").PushBind(r.userID.String()).Push(", ").PushBind(now.Int64()).Push(")")
		}
		query.Push(" ON CONFLICT (drive_id, user_id) DO NOTHING")
		if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
			return nil, err
		}
	}
	if err := recordLinkIn(ctx, tx, r.workspaceID, r.sourceWorkspaceID, r.linkScope, "drive", source.ID,
		driveID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.report.Created.Drives++
	return &driveState{driveID: driveID, owner: owner, root: root, folders: map[string]slot{}}, nil
}

// skipFile logs a file that is left out and lists it in the report (the first maxSkippedListed).
func (r *run) skipFile(title, sourceID, reason string) {
	slog.Warn("a drive file was left out", "item", sourceID, "reason", reason)
	if len(r.report.SkippedDriveFiles) < maxSkippedListed {
		r.report.SkippedDriveFiles = append(r.report.SkippedDriveFiles,
			storedFailure{Title: notion.Clamp(title, 255, 1_000), Error: reason})
	}
}

// stageDriveFile copies the file out of the archive and stages it with its exact bytes. nil when it is left out: no
// bytes in the archive, too large or unreadable.
func (s *Service) stageDriveFile(ctx context.Context, r *run, item *DriveItem, name string,
	maxFile uint64) (*files.StagedUpload, error) {
	if item.Path == nil || !strings.HasPrefix(*item.Path, "files/") {
		r.skipFile(item.Name, item.ID, "The archive has no bytes for this file.")
		return nil, nil
	}
	path := *item.Path
	size, ok := r.archive.Size(path)
	switch {
	case !ok:
		r.skipFile(item.Name, item.ID, "The file is not in the archive.")
		return nil, nil
	case size > maxFile:
		r.skipFile(item.Name, item.ID, "The file is larger than the Drive file size limit.")
		return nil, nil
	}
	temporary, err := s.uploads.TemporaryPathFor(id.New())
	if err != nil {
		return nil, taskimport.TransientFailure(err.Error())
	}
	if _, err := r.archive.Extract(path, temporary, maxFile); err != nil {
		if isSkippableArchiveError(err) {
			r.skipFile(item.Name, item.ID, "The file could not be read: "+err.Error())
			return nil, nil
		}
		return nil, err
	}
	staged, err := s.uploads.StageExistingFile(ctx, r.workspaceID, r.userID, name, temporary)
	if err != nil {
		// A name the store refuses is not worth losing the file for.
		staged, err = s.uploads.StageExistingFile(ctx, r.workspaceID, r.userID, "file", temporary)
	}
	_ = os.Remove(temporary)
	if err != nil {
		r.skipFile(item.Name, item.ID, "The file could not be stored: "+err.Error())
		return nil, nil
	}
	return staged, nil
}

func (s *Service) discardPending(ctx context.Context, pending []pendingItem) {
	for _, row := range pending {
		if row.staged != nil {
			_ = s.uploads.Discard(ctx, row.staged)
		}
	}
}

// flushDrive writes the pending rows in one transaction; the staged files of a failed batch are given up.
func (s *Service) flushDrive(ctx context.Context, r *run, state *driveState, pending *[]pendingItem) error {
	if len(*pending) == 0 {
		return nil
	}
	batch := *pending
	*pending = nil
	if err := s.writeDriveBatch(ctx, r, state, batch); err != nil {
		s.discardPending(ctx, batch)
		return err
	}
	return nil
}

func (s *Service) writeDriveBatch(ctx context.Context, r *run, state *driveState, batch []pendingItem) error {
	hasFiles := false
	for _, row := range batch {
		hasFiles = hasFiles || row.staged != nil
	}
	leftOut := map[int]bool{}
	prepared := map[int]*files.PreparedUpload{}
	written := func() error {
		for index, row := range batch {
			if row.staged == nil {
				continue
			}
			// The storage's operation lock is held for one file at a time, so the uploads of this server go on
			// between the files. A blob that was reclaimed or changed meanwhile fails its finalize below.
			finalization, err := s.uploads.BeginFinalization(ctx)
			if err != nil {
				return taskimport.TransientFailure(err.Error())
			}
			upload, err := finalization.Prepare(ctx, row.staged)
			finalization.Close()
			var quota *files.StorageQuotaExceededError
			switch {
			case err == nil:
				prepared[index] = upload
			case errors.As(err, &quota):
				slog.Warn("a drive file was left out: the storage quota is full", "item", row.sourceID)
				leftOut[index] = true
			default:
				return taskimport.TransientFailure(err.Error())
			}
		}
		var finalization *files.UploadFinalization
		if hasFiles {
			var err error
			if finalization, err = s.uploads.BeginFinalization(ctx); err != nil {
				return taskimport.TransientFailure(err.Error())
			}
			defer finalization.Close()
		}
		now, err := s.jobs.DatabaseNow(ctx)
		if err != nil {
			return err
		}
		var tx *sql.Tx
		if hasFiles {
			tx, err = s.db.ImmediateTransaction(ctx)
		} else {
			tx, err = s.db.WorkspaceTransaction(ctx, r.workspaceID.String())
		}
		if err != nil {
			return err
		}
		defer tx.Rollback()
		taken, err := takenDriveNames(ctx, tx, state.driveID, batch)
		if err != nil {
			return err
		}
		var inserts []driveInsert
		var shares []driveShareRow
		type link struct {
			sourceID string
			orbitID  id.ID
		}
		var links []link
		for index, row := range batch {
			if leftOut[index] {
				continue
			}
			name := row.name
			// A sibling has the name (an upload, a moved item, an item that was moved up): it gets a suffix.
			if taken[[2]string{drive.ParentKey(row.parent), drive.NameKey(name)}] {
				if err := insertDriveRows(ctx, tx, r, state.driveID, inserts); err != nil {
					return err
				}
				inserts = inserts[:0]
				if name, err = drive.UniqueName(ctx, tx, state.driveID, row.parent, name, !row.folder); err != nil {
					return err
				}
			}
			taken[[2]string{drive.ParentKey(row.parent), drive.NameKey(name)}] = true
			insert := driveInsert{id: row.id, parent: row.parent, folder: row.folder, name: name,
				createdBy: row.createdBy, updatedBy: row.updatedBy, createdAt: row.createdAt, updatedAt: row.updatedAt}
			if upload, ok := prepared[index]; ok && finalization != nil && row.staged != nil {
				blob, err := finalization.FinalizeBlobInTransaction(ctx, tx, upload, now)
				if err != nil {
					return taskimport.TransientFailure(err.Error())
				}
				insert.blobID = ptr(blob.ID.String())
				insert.size = int64(min(row.staged.SizeBytes, uint64(1)<<63-1))
				var declared *string
				if row.declaredType != nil {
					declared = ptr(drive.NormalizeMediaType(*row.declaredType))
				}
				insert.mediaType = ptr(drive.MediaType(row.staged.DetectedMediaType, declared))
			}
			inserts = append(inserts, insert)
			links = append(links, link{row.sourceID, row.id})
			shares = append(shares, row.shares...)
		}
		if err := insertDriveRows(ctx, tx, r, state.driveID, inserts); err != nil {
			return err
		}
		for start := 0; start < len(shares); start += driveInsertRows {
			query := db.NewSqlBuilder("INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) VALUES ")
			for offset, share := range shares[start:min(start+driveInsertRows, len(shares))] {
				if offset > 0 {
					query.Push(", ")
				}
				query.Push("(").PushBind(share.itemID.String()).Push(", ").PushBind(share.userID.String()).Push(", ").
					PushBind(share.role).Push(", ").PushBind(share.sharedBy.String()).Push(", ").
					PushBind(now.Int64()).Push(")")
			}
			query.Push(" ON CONFLICT (item_id, user_id) DO NOTHING")
			if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
				return err
			}
		}
		for start := 0; start < len(links); start += driveInsertRows {
			query := db.NewSqlBuilder("INSERT INTO orbit_import_links (workspace_id, source_workspace_id, scope, " +
				"kind, source_id, orbit_id, created_at) VALUES ")
			for offset, link := range links[start:min(start+driveInsertRows, len(links))] {
				if offset > 0 {
					query.Push(", ")
				}
				query.Push("(").PushBind(r.workspaceID.String()).Push(", ").PushBind(r.sourceWorkspaceID).
					Push(", ").PushBind(r.linkScope).Push(", 'drive_item', ").PushBind(link.sourceID).Push(", ").
					PushBind(link.orbitID.String()).Push(", ").PushBind(now.Int64()).Push(")")
			}
			query.Push(" ON CONFLICT (workspace_id, source_workspace_id, scope, kind, source_id) " +
				"DO UPDATE SET orbit_id = EXCLUDED.orbit_id")
			if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE orbit_imports SET done = done + $1, updated_at = $2 WHERE id = $3",
			int64(len(batch)-len(leftOut)), now.Int64(), r.importID); err != nil {
			return err
		}
		return tx.Commit()
	}()
	// The batch's lock is released: the blobs of a failed batch stop counting toward the quota, and files that were
	// left out are given up now.
	if written != nil && len(prepared) > 0 {
		if finalization, err := s.uploads.BeginFinalization(context.WithoutCancel(ctx)); err == nil {
			for _, upload := range prepared {
				finalization.AbandonUpload(context.WithoutCancel(ctx), upload)
			}
			finalization.Close()
		}
	}
	for index, row := range batch {
		if leftOut[index] {
			_ = s.uploads.Discard(ctx, row.staged)
		}
	}
	for index, row := range batch {
		if leftOut[index] && len(r.report.SkippedDriveFiles) < maxSkippedListed {
			r.report.SkippedDriveFiles = append(r.report.SkippedDriveFiles, storedFailure{
				Title: notion.Clamp(row.name, 255, 1_000), Error: "The workspace's storage quota is full."})
		}
	}
	if written != nil {
		return written
	}
	for index, row := range batch {
		if leftOut[index] {
			continue
		}
		if row.folder {
			r.report.Created.DriveFolders++
		}
		if row.staged != nil {
			r.report.Created.Files++
		}
	}
	return nil
}

// takenDriveNames is the names of the batch that live items already have in the folders it goes to, as (parent
// key, name key).
func takenDriveNames(ctx context.Context, tx *sql.Tx, driveID id.ID, batch []pendingItem) (map[[2]string]bool,
	error) {
	parents, names := map[string]bool{}, map[string]bool{}
	for _, row := range batch {
		parents[drive.ParentKey(row.parent)] = true
		names[drive.NameKey(row.name)] = true
	}
	query := db.NewSqlBuilder("SELECT parent_id, name_key FROM drive_items WHERE drive_id = ")
	query.PushBind(driveID.String()).Push(" AND trashed_at IS NULL")
	for _, filter := range []struct {
		column string
		values map[string]bool
	}{{"COALESCE(parent_id, '')", parents}, {"name_key", names}} {
		query.Push(" AND " + filter.column + " IN (")
		list := query.Separated(", ")
		for value := range filter.values {
			list.PushBind(value)
		}
		query.Push(")")
	}
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	taken := map[[2]string]bool{}
	for rows.Next() {
		var parent *string
		var key string
		if err := rows.Scan(&parent, &key); err != nil {
			return nil, err
		}
		parentKey := ""
		if parent != nil {
			parentKey = *parent
		}
		taken[[2]string{parentKey, key}] = true
	}
	return taken, rows.Err()
}

func insertDriveRows(ctx context.Context, tx *sql.Tx, r *run, driveID id.ID, rows []driveInsert) error {
	if len(rows) == 0 {
		return nil
	}
	query := db.NewSqlBuilder("INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, " +
		"blob_id, media_type, byte_size, status, created_by, updated_by, created_at, updated_at, version) VALUES ")
	for index, row := range rows {
		if index > 0 {
			query.Push(", ")
		}
		kind := "file"
		if row.folder {
			kind = "folder"
		}
		query.Push("(").PushBind(row.id.String()).Push(", ").PushBind(r.workspaceID.String()).Push(", ").
			PushBind(driveID.String()).Push(", ").PushBind(idText(row.parent)).Push(", ").PushBind(kind).Push(", ").
			PushBind(row.name).Push(", ").PushBind(drive.NameKey(row.name)).Push(", ").PushBind(row.blobID).
			Push(", ").PushBind(row.mediaType).Push(", ").PushBind(row.size).Push(", 'ready', ").
			PushBind(row.createdBy.String()).Push(", ").PushBind(row.updatedBy.String()).Push(", ").
			PushBind(row.createdAt.Int64()).Push(", ").PushBind(row.updatedAt.Int64()).Push(", 0)")
	}
	_, err := tx.ExecContext(ctx, query.SQL(), query.Args()...)
	return err
}
