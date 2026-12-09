package databases

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The store methods that create, change and delete views, and the queries that read and write them.

// NewView: ViewType is ignored with DuplicateOf (a copy keeps its source's type). Link: a view of this linked
// view block; nil is an own view of the database.
type NewView struct {
	Name        string
	ViewType    ViewType
	Config      *ViewConfig
	DuplicateOf *id.ID
	Link        *id.ID
}

// ViewChanges of an update; nil fields stay. Link: the view belongs to this linked view block.
type ViewChanges struct {
	Name     *string
	Config   *ViewConfig
	Position *int64
	Link     *id.ID
}

func (s *Store) CreateView(ctx context.Context, workspaceID, databaseID, actorID id.ID, input NewView,
	requestID string, now timestamp.Millis) (DatabaseView, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return DatabaseView{}, err
	}
	defer tx.Rollback()
	set, err := writableViews(ctx, tx, workspaceID, databaseID, actorID, input.Link)
	if err != nil {
		return DatabaseView{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseView{}, err
	}
	views, err := rawViews(ctx, tx, databaseID, set)
	if err != nil {
		return DatabaseView{}, err
	}
	if set.link != nil && len(views) >= MaxLinkViews {
		return DatabaseView{}, ErrLinkViewLimit
	}
	if len(views) >= MaxViews {
		return DatabaseView{}, ErrViewLimit
	}
	var source *DatabaseView
	if input.DuplicateOf != nil {
		for i := range views {
			if views[i].ID == *input.DuplicateOf {
				source = &views[i]
			}
		}
		if source == nil {
			return DatabaseView{}, fieldError("duplicate_of")
		}
	}
	viewType := input.ViewType
	if source != nil {
		viewType = source.Type
	}
	var config ViewConfig
	switch {
	case input.Config != nil:
		config = *input.Config
	case source != nil:
		config = cloneConfig(source.Config)
		config.repair(viewType, properties)
	default:
		config = configForProperties(properties)
	}
	if err := config.Validate(viewType, properties); err != nil {
		return DatabaseView{}, err
	}
	if err := dropFormerMembers(ctx, tx, databaseID, properties, []*ViewConfig{&config}); err != nil {
		return DatabaseView{}, err
	}
	if err := retainDefault(ctx, tx, databaseID, &config); err != nil {
		return DatabaseView{}, err
	}
	view := DatabaseView{ID: id.New(), Name: input.Name, Type: viewType, Config: config, Position: int64(len(views))}
	if err := insertView(ctx, tx, workspaceID, databaseID, set.link, view, now); err != nil {
		return DatabaseView{}, err
	}
	if err := record(ctx, tx, workspaceID, actorID, "database.view_created", databaseID, requestID, now); err != nil {
		return DatabaseView{}, err
	}
	return view, tx.Commit()
}

// cloneConfig is a deep copy (through JSON) of a config.
func cloneConfig(config ViewConfig) ViewConfig {
	text, err := marshalText(config)
	if err != nil {
		return config
	}
	var copy ViewConfig
	if err := json.Unmarshal([]byte(text), &copy); err != nil {
		return config
	}
	return copy
}

func (s *Store) UpdateView(ctx context.Context, workspaceID, databaseID, viewID, actorID id.ID, changes ViewChanges,
	requestID string, now timestamp.Millis) (DatabaseView, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return DatabaseView{}, err
	}
	defer tx.Rollback()
	set, err := writableViews(ctx, tx, workspaceID, databaseID, actorID, changes.Link)
	if err != nil {
		return DatabaseView{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseView{}, err
	}
	views, err := rawViews(ctx, tx, databaseID, set)
	if err != nil {
		return DatabaseView{}, err
	}
	index := -1
	for i, view := range views {
		if view.ID == viewID {
			index = i
		}
	}
	if index < 0 {
		return DatabaseView{}, ErrViewNotFound
	}
	view := views[index]
	views = removeAt(views, index)
	if changes.Config != nil {
		config := *changes.Config
		if err := config.Validate(view.Type, properties); err != nil {
			return DatabaseView{}, err
		}
		if err := dropFormerMembers(ctx, tx, databaseID, properties, []*ViewConfig{&config}); err != nil {
			return DatabaseView{}, err
		}
		if err := retainDefault(ctx, tx, databaseID, &config); err != nil {
			return DatabaseView{}, err
		}
		view.Config = config
	}
	if changes.Name != nil {
		view.Name = *changes.Name
	}
	text, err := marshalText(view.Config)
	if err != nil {
		return DatabaseView{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE database_views SET name = $1, config_json = $2, updated_at = $3 WHERE id = $4",
		view.Name, text, now, viewID); err != nil {
		return DatabaseView{}, err
	}
	position := changes.Position
	if position == nil {
		at := int64(index)
		position = &at
	}
	index = insertIndex(position, len(views))
	view.Position = int64(index)
	ids := make([]id.ID, 0, len(views)+1)
	for _, other := range views {
		ids = append(ids, other.ID)
	}
	ids = insertAt(ids, index, view.ID)
	if err := renumberRows(ctx, tx, "database_views", ids); err != nil {
		return DatabaseView{}, err
	}
	if err := record(ctx, tx, workspaceID, actorID, "database.view_updated", databaseID, requestID, now); err != nil {
		return DatabaseView{}, err
	}
	if err := tx.Commit(); err != nil {
		return DatabaseView{}, err
	}
	view.Config.repair(view.Type, properties)
	return view, nil
}

// DeleteView deletes an own view (link nil) or a view of a linked view block.
func (s *Store) DeleteView(ctx context.Context, workspaceID, databaseID, viewID id.ID, link *id.ID, actorID id.ID,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set, err := writableViews(ctx, tx, workspaceID, databaseID, actorID, link)
	if err != nil {
		return err
	}
	views, err := rawViews(ctx, tx, databaseID, set)
	if err != nil {
		return err
	}
	index := -1
	for i, view := range views {
		if view.ID == viewID {
			index = i
		}
	}
	if index < 0 {
		return ErrViewNotFound
	}
	if len(views) == 1 {
		return ErrLastView
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM database_views WHERE id = $1", viewID); err != nil {
		return err
	}
	views = removeAt(views, index)
	ids := make([]id.ID, len(views))
	for i, view := range views {
		ids[i] = view.ID
	}
	if err := renumberRows(ctx, tx, "database_views", ids); err != nil {
		return err
	}
	if err := record(ctx, tx, workspaceID, actorID, "database.view_deleted", databaseID, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ViewFromStored is a view from its database_views columns, config as saved.
func ViewFromStored(viewID, name, viewType, configJSON string, position int64) (DatabaseView, error) {
	parsedID, err := parseID(viewID)
	if err != nil {
		return DatabaseView{}, err
	}
	t, ok := ParseViewType(viewType)
	if !ok {
		return DatabaseView{}, ErrCorrupt
	}
	var config ViewConfig
	if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
		return DatabaseView{}, ErrCorrupt
	}
	return DatabaseView{ID: parsedID, Name: name, Type: t, Config: config, Position: position}, nil
}

// rawViews is the stored views of set, configs as saved.
func rawViews(ctx context.Context, tx *sql.Tx, databaseID id.ID, set viewSet) ([]DatabaseView, error) {
	query := "SELECT id, name, type, config_json, position FROM database_views WHERE database_id = $1 "
	args := []any{databaseID}
	switch {
	case set.all:
		query += "ORDER BY position, id"
	case set.link != nil:
		query += "AND link_id = $2 ORDER BY position, id"
		args = append(args, *set.link)
	default:
		query += "AND link_id IS NULL ORDER BY position, id"
	}
	var views []DatabaseView
	err := each(ctx, tx, query, args, func(r *sql.Rows) error {
		var viewID, name, viewType, config string
		var position int64
		if err := r.Scan(&viewID, &name, &viewType, &config, &position); err != nil {
			return err
		}
		view, err := ViewFromStored(viewID, name, viewType, config, position)
		if err != nil {
			return err
		}
		views = append(views, view)
		return nil
	})
	return views, err
}

// viewsInTx is the views as clients see them: repaired against the current properties.
func viewsInTx(ctx context.Context, tx *sql.Tx, databaseID id.ID, set viewSet, properties []Property) ([]DatabaseView, error) {
	views, err := rawViews(ctx, tx, databaseID, set)
	if err != nil {
		return nil, err
	}
	configs := make([]*ViewConfig, len(views))
	for i := range views {
		views[i].Config.repair(views[i].Type, properties)
		configs[i] = &views[i].Config
	}
	if err := dropFormerMembers(ctx, tx, databaseID, properties, configs); err != nil {
		return nil, err
	}
	return views, nil
}

func writeViewConfig(ctx context.Context, tx *sql.Tx, viewID id.ID, config ViewConfig, now timestamp.Millis) error {
	text, err := marshalText(config)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE database_views SET config_json = $1, updated_at = $2 WHERE id = $3",
		text, now, viewID)
	return err
}

func insertView(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, link *id.ID, view DatabaseView,
	now timestamp.Millis) error {
	text, err := marshalText(view.Config)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO database_views (id, workspace_id, database_id, link_id, name, type, "+
		"config_json, position, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		view.ID, workspaceID, databaseID, link, view.Name, string(view.Type), text, view.Position, now, now)
	return err
}

var errNoRows = sql.ErrNoRows

func isNoRows(err error) bool { return errors.Is(err, errNoRows) }
