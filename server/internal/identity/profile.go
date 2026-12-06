package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Presence is the presence a user sets for themselves (snake_case in JSON).
type Presence string

const (
	Online    Presence = "online"
	Idle      Presence = "idle"
	DND       Presence = "dnd"
	Invisible Presence = "invisible"
)

func parsePresence(value string) Presence {
	switch Presence(value) {
	case Idle, DND, Invisible:
		return Presence(value)
	}
	return Online
}

func (p *Presence) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	switch Presence(s) {
	case Online, Idle, DND, Invisible:
		*p = Presence(s)
		return nil
	}
	return fmt.Errorf("unknown presence %q", s)
}

// UserStatus is a user's presence and custom status; the same in every workspace.
type UserStatus struct {
	Presence  Presence          `json:"presence"`
	Emoji     *string           `json:"emoji"`
	Text      *string           `json:"text"`
	ExpiresAt *timestamp.Millis `json:"expires_at"`
}

// At is the status without a custom status that ended before now.
func (s UserStatus) At(now timestamp.Millis) UserStatus {
	if s.ExpiresAt != nil && *s.ExpiresAt <= now {
		s.Emoji, s.Text, s.ExpiresAt = nil, nil, nil
	}
	return s
}

// ProfileFields are the optional parts of a profile.
type ProfileFields struct {
	Title    *string `json:"title"`
	Pronouns *string `json:"pronouns"`
	Timezone *string `json:"timezone"`
	Bio      *string `json:"bio"`
	Phone    *string `json:"phone"`
}

// ProfileChange is one part of a profile change: Set false leaves it, Value nil removes it.
type ProfileChange struct {
	Set   bool
	Value *string
}

// ProfileChanges is a change to the optional parts of a profile.
type ProfileChanges struct {
	Title, Pronouns, Timezone, Bio, Phone ProfileChange
}

func (s *Store) ProfileFields(ctx context.Context, userID id.ID) (ProfileFields, error) {
	var f ProfileFields
	err := s.pool().QueryRowContext(ctx, "SELECT title, pronouns, timezone, bio, phone FROM users WHERE id = $1", userID).
		Scan(&f.Title, &f.Pronouns, &f.Timezone, &f.Bio, &f.Phone)
	if errors.Is(err, sql.ErrNoRows) {
		return ProfileFields{}, nil
	}
	return f, err
}

// UpdateProfileAudited sets the name and changes the optional parts of the profile in one statement.
func (s *Store) UpdateProfileAudited(ctx context.Context, userID id.ID, displayName string, changes ProfileChanges,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := []any{displayName}
	for _, part := range []ProfileChange{changes.Title, changes.Pronouns, changes.Timezone, changes.Bio, changes.Phone} {
		args = append(args, part.Set, part.Value)
	}
	args = append(args, now, userID)
	result, err := tx.ExecContext(ctx, "UPDATE users SET display_name = $1, "+
		"title = CASE WHEN $2 THEN $3 ELSE title END, "+
		"pronouns = CASE WHEN $4 THEN $5 ELSE pronouns END, "+
		"timezone = CASE WHEN $6 THEN $7 ELSE timezone END, "+
		"bio = CASE WHEN $8 THEN $9 ELSE bio END, "+
		"phone = CASE WHEN $10 THEN $11 ELSE phone END, "+
		"updated_at = $12, version = version + 1 WHERE id = $13", args...)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = ErrInvalidCredential
		}
		return err
	}
	if err := recordProfileUpdate(ctx, tx, userID, "profile", requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// recordProfileUpdate audits a profile change globally and in each of the user's workspaces; the workspace
// rows also make clients reload the members list.
func recordProfileUpdate(ctx context.Context, tx *sql.Tx, userID id.ID, field, requestID string, now timestamp.Millis) error {
	metadata := map[string]any{"fields": []string{field}}
	if err := global(ctx, tx, &userID, "account.updated", audit.Success, "user", &userID, requestID, metadata, now); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT workspace_id FROM memberships WHERE user_id = $1", userID)
	if err != nil {
		return err
	}
	var workspaces []id.ID
	for rows.Next() {
		var w id.ID
		if err := rows.Scan(&w); err != nil {
			rows.Close()
			return err
		}
		workspaces = append(workspaces, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, w := range workspaces {
		if err := audit.Record(ctx, tx, w, audit.Entry{ActorID: &userID, Action: "member.profile_updated",
			Outcome: audit.Success, ResourceType: "user", ResourceID: &userID, RequestID: requestID,
			Metadata: metadata, Now: now}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Status(ctx context.Context, userID id.ID, now timestamp.Millis) (UserStatus, error) {
	var (
		st       UserStatus
		presence string
	)
	err := s.pool().QueryRowContext(ctx, "SELECT presence, emoji, text, expires_at FROM user_status WHERE user_id = $1",
		userID).Scan(&presence, &st.Emoji, &st.Text, &st.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return UserStatus{Presence: Online}, nil
	}
	if err != nil {
		return UserStatus{}, err
	}
	st.Presence = parsePresence(presence)
	return st.At(now), nil
}

func (s *Store) SetStatus(ctx context.Context, userID id.ID, status UserStatus, now timestamp.Millis) error {
	_, err := s.pool().ExecContext(ctx, "INSERT INTO user_status (user_id, presence, emoji, text, expires_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (user_id) DO UPDATE SET "+
		"presence = excluded.presence, emoji = excluded.emoji, text = excluded.text, "+
		"expires_at = excluded.expires_at, updated_at = excluded.updated_at",
		userID, string(status.Presence), status.Emoji, status.Text, status.ExpiresAt, now)
	return err
}

func (s *Store) ShortcutBindings(ctx context.Context, userID id.ID) (*string, error) {
	var bindings string
	err := s.pool().QueryRowContext(ctx, "SELECT bindings_json FROM user_shortcuts WHERE user_id = $1", userID).Scan(&bindings)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &bindings, nil
}

func (s *Store) SetShortcutBindings(ctx context.Context, userID id.ID, bindingsJSON string, now timestamp.Millis) error {
	_, err := s.pool().ExecContext(ctx, "INSERT INTO user_shortcuts (user_id, bindings_json, updated_at) VALUES ($1, $2, $3) "+
		"ON CONFLICT (user_id) DO UPDATE SET bindings_json = excluded.bindings_json, updated_at = excluded.updated_at",
		userID, bindingsJSON, now)
	return err
}
