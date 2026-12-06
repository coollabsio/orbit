package mailstore

// Mail labels (spec §5): one set for the workspace, names unique without regard to case. Members read
// them (to show and apply them); owners and admins create, change and delete.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const labelNameMaxChars = 80

// Label is a mail label of the workspace.
type Label struct {
	ID   id.ID
	Name string
	// #rrggbb, lower case.
	Color     string
	CreatedAt timestamp.Millis
	UpdatedAt timestamp.Millis
}

func labelRow(row interface{ Scan(...any) error }) (Label, error) {
	var labelID string
	var label Label
	var createdAt, updatedAt int64
	if err := row.Scan(&labelID, &label.Name, &label.Color, &createdAt, &updatedAt); err != nil {
		return Label{}, err
	}
	parsed, err := parseID(labelID)
	if err != nil {
		return Label{}, err
	}
	label.ID, label.CreatedAt, label.UpdatedAt = parsed, timestamp.Millis(createdAt), timestamp.Millis(updatedAt)
	return label, nil
}

func cleanLabelName(name string) (string, error) {
	name = strings.TrimSpace(name)
	count := utf8.RuneCountInString(name)
	if count == 0 || count > labelNameMaxChars || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", Invalid("name")
	}
	return name, nil
}

// cleanColor is #rrggbb (any case) → lower case.
func cleanColor(color string) (string, error) {
	color = strings.TrimSpace(color)
	if len(color) != 7 || color[0] != '#' {
		return "", Invalid("color")
	}
	for _, b := range []byte(color[1:]) {
		if !(('0' <= b && b <= '9') || ('a' <= b && b <= 'f') || ('A' <= b && b <= 'F')) {
			return "", Invalid("color")
		}
	}
	return strings.ToLower(color), nil
}

func labelsLoad(ctx context.Context, tx *sql.Tx, workspaceID, labelID id.ID) (*Label, error) {
	label, err := labelRow(tx.QueryRowContext(ctx, "SELECT id, name, color, created_at, updated_at FROM mail_labels "+
		"WHERE id = $1 AND workspace_id = $2", labelID, workspaceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &label, nil
}

// checkNameFree refuses a name another label of the workspace has, whatever its case (the same lower() as the
// unique index).
func checkNameFree(ctx context.Context, tx *sql.Tx, workspaceID id.ID, name string, except *id.ID) error {
	exceptText := ""
	if except != nil {
		exceptText = except.String()
	}
	var found string
	err := tx.QueryRowContext(ctx, "SELECT id FROM mail_labels WHERE workspace_id = $1 AND lower(name) = lower($2) "+
		"AND id <> $3", workspaceID, name, exceptText).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return Conflict("label_exists")
}

// loadLabels is load_labels: the labels of the workspace by name.
func loadLabels(ctx context.Context, tx *sql.Tx, workspaceID id.ID) ([]Label, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, name, color, created_at, updated_at FROM mail_labels "+
		"WHERE workspace_id = $1 ORDER BY lower(name), id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	labels := []Label{}
	for rows.Next() {
		label, err := labelRow(rows)
		if err != nil {
			return nil, err
		}
		labels = append(labels, label)
	}
	return labels, rows.Err()
}

// ListLabels is the labels of the workspace by name, for any member.
func (s *Store) ListLabels(ctx context.Context, workspaceID, actorID id.ID) ([]Label, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	actor, err := access.Actor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	labels, err := loadLabels(ctx, tx, workspaceID)
	if err != nil {
		return nil, err
	}
	return labels, tx.Commit()
}

func (s *Store) CreateLabel(ctx context.Context, workspaceID, actorID id.ID, name, color,
	requestID string) (*Label, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if name, err = cleanLabelName(name); err != nil {
		return nil, err
	}
	if color, err = cleanColor(color); err != nil {
		return nil, err
	}
	if err := checkNameFree(ctx, tx, workspaceID, name, nil); err != nil {
		return nil, err
	}
	labelID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_labels (id, workspace_id, name, color, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $5)", labelID, workspaceID, name, color, now); err != nil {
		return nil, err
	}
	if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.label_created", "mail_label", labelID, requestID,
		map[string]any{"name": name, "color": color}, now); err != nil {
		return nil, err
	}
	created, err := labelsLoad(ctx, tx, workspaceID, labelID)
	if err != nil {
		return nil, err
	}
	return created, tx.Commit()
}

// UpdateLabel renames a label or changes its color; nil keeps the value.
func (s *Store) UpdateLabel(ctx context.Context, workspaceID, actorID, labelID id.ID, name, color *string,
	requestID string) (*Label, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	found, err := labelsLoad(ctx, tx, workspaceID, labelID)
	if err != nil {
		return nil, err
	}
	newName, newColor := found.Name, found.Color
	if name != nil {
		if newName, err = cleanLabelName(*name); err != nil {
			return nil, err
		}
	}
	if color != nil {
		if newColor, err = cleanColor(*color); err != nil {
			return nil, err
		}
	}
	if newName == found.Name && newColor == found.Color {
		return found, tx.Commit()
	}
	if err := checkNameFree(ctx, tx, workspaceID, newName, &labelID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_labels SET name = $1, color = $2, updated_at = $3 WHERE id = $4",
		newName, newColor, now, labelID); err != nil {
		return nil, err
	}
	if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.label_updated", "mail_label", labelID, requestID,
		map[string]any{"name": newName, "color": newColor}, now); err != nil {
		return nil, err
	}
	updated, err := labelsLoad(ctx, tx, workspaceID, labelID)
	if err != nil {
		return nil, err
	}
	return updated, tx.Commit()
}

// DeleteLabel deletes a label; threads lose it.
func (s *Store) DeleteLabel(ctx context.Context, workspaceID, actorID, labelID id.ID, requestID string) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	found, err := labelsLoad(ctx, tx, workspaceID, labelID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_labels WHERE id = $1", labelID); err != nil {
		return err
	}
	if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.label_deleted", "mail_label", labelID, requestID,
		map[string]any{"name": found.Name}, now); err != nil {
		return err
	}
	return tx.Commit()
}
