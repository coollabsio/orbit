package workspaces

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// CustomRoleRef is a custom role as a member's row names it.
type CustomRoleRef struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
}

// Member is the API record (MemberRecord).
type Member struct {
	ID          id.ID  `json:"id"`
	UserID      id.ID  `json:"user_id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	// The member's profile picture; null while they have none.
	AvatarURL  *string              `json:"avatar_url"`
	Role       policy.WorkspaceRole `json:"role"`
	CustomRole *CustomRoleRef       `json:"custom_role"`
	// Whether the caller may change this member's role.
	CanChangeRole bool `json:"can_change_role"`
	// Whether the caller may remove this member (for the caller's own row: leave).
	CanRemove            bool              `json:"can_remove"`
	CanTransferOwnership bool              `json:"can_transfer_ownership"`
	Version              uint64            `json:"version"`
	CreatedAt            timestamp.Millis  `json:"created_at"`
	SuspendedAt          *timestamp.Millis `json:"suspended_at"`
}

// Profile is what a profile popover shows of a member beside the member list's fields (MemberProfile).
type Profile struct {
	UserID   id.ID   `json:"user_id"`
	Title    *string `json:"title"`
	Pronouns *string `json:"pronouns"`
	Timezone *string `json:"timezone"`
	Bio      *string `json:"bio"`
	Phone    *string `json:"phone"`
	// The caller's private note about this member; nobody else can read it.
	Note *string `json:"note"`
}

// pageSize is page_size: 1 to 100.
func pageSize(limit uint64) int { return int(min(max(limit, 1), 100)) }

// Members is one page of the workspace's members. A guest gets itself and the people it shares a conversation
// with, without their email address.
func (s *Store) Members(ctx context.Context, workspaceID, actorID id.ID, cursor *id.ID, limit uint64) ([]Member, *id.ID, error) {
	actor, err := requireChatActor(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, nil, err
	}
	size := pageSize(limit)
	guest := int64(0)
	if actor.IsGuest() {
		guest = 1
	}
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT memberships.id, memberships.user_id, memberships.role, memberships.version, "+
			"memberships.created_at, users.email, users.display_name, users.suspended_at, "+
			"user_avatars.updated_at AS avatar_updated_at, "+
			"workspace_roles.id AS custom_role_id, workspace_roles.name AS custom_role_name "+
			"FROM memberships "+
			"JOIN users ON users.id = memberships.user_id "+
			"LEFT JOIN workspace_roles ON workspace_roles.id = memberships.custom_role_id "+
			"LEFT JOIN user_avatars ON user_avatars.user_id = memberships.user_id "+
			"WHERE memberships.workspace_id = $1 "+
			"AND (CAST($2 AS TEXT) IS NULL OR memberships.id > $3) "+
			"AND ($5 = 0 OR memberships.user_id = $6 OR EXISTS ( "+
			"SELECT 1 FROM chat_members own JOIN chat_members theirs "+
			"ON theirs.conversation_id = own.conversation_id "+
			"WHERE own.workspace_id = $1 AND own.user_id = $6 "+
			"AND theirs.user_id = memberships.user_id)) "+
			"ORDER BY memberships.id LIMIT $4",
		workspaceID, cursor, cursor, int64(size)+1, guest, actorID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	transferAvailable := !s.billing
	members := []Member{}
	more := false
	for rows.Next() {
		if len(members) == size {
			more = true
			break
		}
		var m Member
		var role string
		var versionValue int64
		var avatar *int64
		var customID, customName *string
		if err := rows.Scan(&m.ID, &m.UserID, &role, &versionValue, &m.CreatedAt, &m.Email, &m.DisplayName,
			&m.SuspendedAt, &avatar, &customID, &customName); err != nil {
			return nil, nil, err
		}
		if m.Role, err = parseRole(role); err != nil {
			return nil, nil, err
		}
		if m.Version, err = version(versionValue); err != nil {
			return nil, nil, err
		}
		// A guest does not learn the addresses of the people in its channels.
		if actor.IsGuest() && m.UserID != actor.UserID {
			m.Email = ""
		}
		m.AvatarURL = identity.AvatarURL(m.UserID, avatar)
		if m.CustomRole, err = customRoleRef(customID, customName, m.Role); err != nil {
			return nil, nil, err
		}
		m.CanChangeRole = actor.ChangeMemberRole(m.Role, policy.Member) == nil
		m.CanRemove = actor.RemoveMember(m.UserID, m.Role) == nil
		m.CanTransferOwnership = transferAvailable && actor.CanTransferOwnershipTo(m.UserID)
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return members, nextCursor(more, members, func(m Member) id.ID { return m.ID }), nil
}

func nextCursor[T any](more bool, items []T, key func(T) id.ID) *id.ID {
	if !more || len(items) == 0 {
		return nil
	}
	last := key(items[len(items)-1])
	return &last
}

// customRoleRef: only an ordinary member holds a custom role.
func customRoleRef(roleID, name *string, role policy.WorkspaceRole) (*CustomRoleRef, error) {
	if roleID == nil || name == nil || role != policy.Member {
		return nil, nil
	}
	parsed, err := id.Parse(*roleID)
	if err != nil {
		return nil, ErrConflict
	}
	return &CustomRoleRef{ID: parsed, Name: *name}, nil
}

// requireVisible: a guest sees itself and the people it shares a conversation with; nobody else exists for it.
func requireVisible(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, userID id.ID) error {
	if !actor.IsGuest() || actor.UserID == userID {
		return nil
	}
	var shared db.Flag
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM chat_members own JOIN chat_members theirs "+
		"ON theirs.conversation_id = own.conversation_id "+
		"WHERE own.workspace_id = $1 AND own.user_id = $2 AND theirs.user_id = $3)",
		workspaceID, actor.UserID, userID).Scan(&shared); err != nil {
		return err
	}
	if !shared {
		return ErrNotFound
	}
	return nil
}

// Profile is a member's profile with the caller's private note about them.
func (s *Store) Profile(ctx context.Context, workspaceID, actorID, userID id.ID) (Profile, error) {
	conn, err := s.db.Pool().Conn(ctx)
	if err != nil {
		return Profile{}, err
	}
	defer conn.Close()
	actor, err := requireChatActor(ctx, conn, workspaceID, actorID)
	if err != nil {
		return Profile{}, err
	}
	if err := requireVisible(ctx, conn, workspaceID, actor, userID); err != nil {
		return Profile{}, err
	}
	p := Profile{UserID: userID}
	// A separate workspace profile replaces the account's parts as a whole; the time zone stays the account's.
	err = conn.QueryRowContext(ctx, "SELECT "+
		"CASE WHEN member_profiles.user_id IS NULL THEN users.title ELSE member_profiles.title END, "+
		"CASE WHEN member_profiles.user_id IS NULL THEN users.pronouns ELSE member_profiles.pronouns END, "+
		"users.timezone, "+
		"CASE WHEN member_profiles.user_id IS NULL THEN users.bio ELSE member_profiles.bio END, "+
		"CASE WHEN member_profiles.user_id IS NULL THEN users.phone ELSE member_profiles.phone END, "+
		"user_notes.body AS note "+
		"FROM memberships JOIN users ON users.id = memberships.user_id "+
		"LEFT JOIN member_profiles ON member_profiles.workspace_id = memberships.workspace_id "+
		"AND member_profiles.user_id = memberships.user_id "+
		"LEFT JOIN user_notes ON user_notes.subject_id = users.id AND user_notes.author_id = $1 "+
		"WHERE memberships.workspace_id = $2 AND memberships.user_id = $3", actorID, workspaceID, userID).
		Scan(&p.Title, &p.Pronouns, &p.Timezone, &p.Bio, &p.Phone, &p.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return Profile{}, ErrNotFound
	}
	return p, err
}

// WorkspaceProfile is the caller's separate profile for one workspace (WorkspaceProfile). While it is on, the
// people of the workspace see its parts in place of the account's; an empty part stays empty.
type WorkspaceProfile struct {
	// Whether the caller uses a separate profile in this workspace; false shows the account profile.
	Enabled  bool    `json:"enabled"`
	Title    *string `json:"title"`
	Pronouns *string `json:"pronouns"`
	Bio      *string `json:"bio"`
	Phone    *string `json:"phone"`
}

// OwnProfile is the caller's separate profile for the workspace; Enabled is false while it has none.
func (s *Store) OwnProfile(ctx context.Context, workspaceID, actorID id.ID) (WorkspaceProfile, error) {
	if _, err := requireChatActor(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return WorkspaceProfile{}, err
	}
	p := WorkspaceProfile{Enabled: true}
	err := s.db.Pool().QueryRowContext(ctx, "SELECT title, pronouns, bio, phone FROM member_profiles "+
		"WHERE workspace_id = $1 AND user_id = $2", workspaceID, actorID).Scan(&p.Title, &p.Pronouns, &p.Bio, &p.Phone)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkspaceProfile{}, nil
	}
	return p, err
}

// SetOwnProfile turns on the caller's separate profile for the workspace, or replaces it. The parts are checked.
func (s *Store) SetOwnProfile(ctx context.Context, workspaceID, actorID id.ID, p WorkspaceProfile, requestID string,
	now timestamp.Millis) error {
	return s.inWorkspaceTx(ctx, workspaceID, func(tx *sql.Tx) error {
		if _, err := requireChatActor(ctx, tx, workspaceID, actorID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO member_profiles "+
			"(workspace_id, user_id, title, pronouns, bio, phone, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7) "+
			"ON CONFLICT (workspace_id, user_id) DO UPDATE SET title = excluded.title, pronouns = excluded.pronouns, "+
			"bio = excluded.bio, phone = excluded.phone, updated_at = excluded.updated_at",
			workspaceID, actorID, p.Title, p.Pronouns, p.Bio, p.Phone, now)
		if err != nil {
			return err
		}
		return recordOwnProfileUpdate(ctx, tx, workspaceID, actorID, requestID, now)
	})
}

// RemoveOwnProfile turns off the caller's separate profile: the workspace shows the account profile again.
func (s *Store) RemoveOwnProfile(ctx context.Context, workspaceID, actorID id.ID, requestID string, now timestamp.Millis) error {
	return s.inWorkspaceTx(ctx, workspaceID, func(tx *sql.Tx) error {
		if _, err := requireChatActor(ctx, tx, workspaceID, actorID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM member_profiles WHERE workspace_id = $1 AND user_id = $2",
			workspaceID, actorID)
		if err != nil {
			return err
		}
		return recordOwnProfileUpdate(ctx, tx, workspaceID, actorID, requestID, now)
	})
}

// recordOwnProfileUpdate audits a change of the caller's workspace profile, as an account profile change is; the row
// also makes the workspace's clients reload the members and the profile.
func recordOwnProfileUpdate(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	return record(ctx, tx, workspaceID, &actorID, "member.profile_updated", audit.Success, "user", &actorID, requestID,
		map[string]any{"fields": []string{"workspace_profile"}}, now)
}

// SetNote replaces the caller's private note about a member; an empty note removes it.
func (s *Store) SetNote(ctx context.Context, workspaceID, actorID, userID id.ID, body string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := requireChatActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if _, err := requireChatActor(ctx, tx, workspaceID, userID); err != nil {
		return err
	}
	if err := requireVisible(ctx, tx, workspaceID, actor, userID); err != nil {
		return err
	}
	if body == "" {
		_, err = tx.ExecContext(ctx, "DELETE FROM user_notes WHERE author_id = $1 AND subject_id = $2", actorID, userID)
	} else {
		_, err = tx.ExecContext(ctx, "INSERT INTO user_notes (author_id, subject_id, body, updated_at) "+
			"VALUES ($1, $2, $3, $4) ON CONFLICT (author_id, subject_id) DO UPDATE SET "+
			"body = excluded.body, updated_at = excluded.updated_at", actorID, userID, body, now)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

type targetMembership struct {
	userID  id.ID
	role    policy.WorkspaceRole
	version uint64
}

func loadTarget(ctx context.Context, tx *sql.Tx, workspaceID, membershipID id.ID) (targetMembership, error) {
	var userText, role string
	var versionValue int64
	err := tx.QueryRowContext(ctx, "SELECT user_id, role, version FROM memberships WHERE id = $1 AND workspace_id = $2",
		membershipID, workspaceID).Scan(&userText, &role, &versionValue)
	if errors.Is(err, sql.ErrNoRows) {
		return targetMembership{}, ErrNotFound
	}
	if err != nil {
		return targetMembership{}, err
	}
	var t targetMembership
	if t.userID, err = id.Parse(userText); err != nil {
		return t, ErrConflict
	}
	if t.role, err = parseRole(role); err != nil {
		return t, err
	}
	t.version, err = version(versionValue)
	return t, err
}

// ChangeRole changes a member's role. The actor's own rule is checked against an ordinary member first, so a
// caller who may not change roles learns nothing about the target, and the denial is audited even for an
// unknown membership. The real target is then checked after the version.
func (s *Store) ChangeRole(ctx context.Context, workspaceID, membershipID, actorID id.ID, role policy.WorkspaceRole,
	expectedVersion uint64, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := requireActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	var target targetMembership
	check := actor.ChangeMemberRole(policy.Member, role)
	if check == nil {
		if target, err = loadTarget(ctx, tx, workspaceID, membershipID); err != nil {
			return err
		}
		if target.version != expectedVersion {
			return &VersionConflictError{Current: target.version}
		}
		check = actor.ChangeMemberRole(target.role, role)
	}
	if check != nil {
		reason := "owner_protected"
		switch {
		case errors.Is(check, policy.RoleForbidden):
			reason = "role_forbidden"
		case errors.Is(check, policy.TransferRequired) && role == policy.Owner:
			reason = "ownership_transfer_required"
		case errors.Is(check, policy.GuestDowngrade):
			reason = "guest_downgrade"
		}
		if err := denied(ctx, tx, workspaceID, actorID, "membership.change_denied", "membership", &membershipID,
			requestID, reason, now); err != nil {
			return err
		}
		return membershipDenied(check)
	}
	// Guests do not count as members, so a guest who becomes a member takes a trial seat.
	if target.role == policy.Guest && role != policy.Guest {
		if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitMembers, 1); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE memberships SET role = $1, "+
		"custom_role_id = CASE WHEN $1 = role THEN custom_role_id ELSE NULL END, "+
		"version = version + 1, updated_at = $2 "+
		"WHERE id = $3 AND workspace_id = $4 AND version = $5",
		string(role), now, membershipID, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	// A guest who becomes a member joins #general and every public channel.
	if err := joinPublicChannels(ctx, tx, workspaceID, target.userID, now); err != nil {
		return err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "membership.role_changed", audit.Success, "membership",
		&membershipID, requestID, map[string]any{"role": string(role)}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveMember removes a member, or lets a member leave.
func (s *Store) RemoveMember(ctx context.Context, workspaceID, membershipID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	err := s.removeMember(ctx, workspaceID, membershipID, actorID, expectedVersion, requestID, now)
	// Open co-editing sockets re-check their access right away.
	hooks.RevalidateDocs(&workspaceID)
	return err
}

func (s *Store) removeMember(ctx context.Context, workspaceID, membershipID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A guest may leave too; the policy lets it remove nobody else.
	actor, err := requireChatActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	target, err := loadTarget(ctx, tx, workspaceID, membershipID)
	if err != nil {
		return err
	}
	if target.version != expectedVersion {
		return &VersionConflictError{Current: target.version}
	}
	if check := actor.RemoveMember(target.userID, target.role); check != nil {
		reason := "owner_protected"
		if errors.Is(check, policy.RoleForbidden) {
			reason = "role_forbidden"
		}
		if err := denied(ctx, tx, workspaceID, actorID, "membership.remove_denied", "membership", &membershipID,
			requestID, reason, now); err != nil {
			return err
		}
		return membershipDenied(check)
	}
	// The member's personal mailbox stays for the admins, suspended.
	if err := suspendOwnedMailboxes(ctx, tx, workspaceID, membershipID, actorID, requestID, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memberships WHERE id = $1 AND workspace_id = $2 AND version = $3",
		membershipID, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	// A removed member's own credentials end here. Service-account tokens belong to the workspace and stay.
	if _, err := tx.ExecContext(ctx, "UPDATE api_tokens SET revoked_at = $1 WHERE workspace_id = $2 AND created_by = $3 "+
		"AND service_account_id IS NULL AND revoked_at IS NULL", now, workspaceID, target.userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE oauth_grants SET revoked_at = $1 WHERE workspace_id = $2 AND user_id = $3 "+
		"AND revoked_at IS NULL", now, workspaceID, target.userID); err != nil {
		return err
	}
	// The member's private assistant data in this workspace goes with the membership. Their conversations, with
	// every message and run in them, are only marked deleted long ago: the assistant's hourly purge deletes them in
	// small batches, so this transaction does not cascade through the whole history under the global write lock.
	// Nobody sees a deleted conversation.
	if _, err := tx.ExecContext(ctx, "UPDATE assistant_conversations SET deleted_at = 1 WHERE workspace_id = $1 "+
		"AND user_id = $2 AND (deleted_at IS NULL OR deleted_at > 1)", workspaceID, target.userID); err != nil {
		return err
	}
	for _, table := range []string{"assistant_memories", "assistant_files",
		"assistant_automations", "assistant_credentials", "assistant_member_settings"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE workspace_id = $1 AND user_id = $2",
			workspaceID, target.userID); err != nil {
			return err
		}
	}
	// workspace_export::expire_for_user of this workspace.
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_exports SET status = 'failed' WHERE requested_by = $1 "+
		"AND workspace_id = $2 AND status IN ('queued', 'running')", target.userID, workspaceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_exports SET expires_at = $1 WHERE requested_by = $2 "+
		"AND workspace_id = $3 AND expires_at > $1", now, target.userID, workspaceID); err != nil {
		return err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "membership.removed", audit.Success, "membership", &membershipID,
		requestID, empty(), now); err != nil {
		return err
	}
	return tx.Commit()
}

// TransferOwnership hands the workspace to another member.
func (s *Store) TransferOwnership(ctx context.Context, workspaceID, membershipID, actorID id.ID, expectedVersion,
	membershipVersion uint64, requestID string, now timestamp.Millis) error {
	// Billing belongs to the owner, so Orbit Cloud cannot hand a workspace over yet.
	if s.billing {
		return ErrTransferUnavailable
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := requireActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !actor.Can(policy.WorkspaceTransfer) {
		if err := denied(ctx, tx, workspaceID, actorID, "workspace.transfer_denied", "workspace", &workspaceID,
			requestID, "owner_required", now); err != nil {
			return err
		}
		return ErrForbidden
	}
	var workspaceVersion int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM workspaces WHERE id = $1 AND deleted_at IS NULL",
		workspaceID).Scan(&workspaceVersion); err != nil {
		return err
	}
	current, err := version(workspaceVersion)
	if err != nil {
		return err
	}
	if current != expectedVersion {
		return &VersionConflictError{Current: current}
	}
	target, err := loadTarget(ctx, tx, workspaceID, membershipID)
	if err != nil {
		return err
	}
	if target.version != membershipVersion {
		return &VersionConflictError{Current: target.version}
	}
	// Handing the workspace to yourself changes nothing.
	if target.userID == actorID {
		return nil
	}
	if err := ensureMayOwnAnother(ctx, tx, target.userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspaces SET owner_membership_id = $1, updated_at = $2 WHERE id = $3 AND version = $4",
		membershipID, now, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	// The owner holds every permission, so a custom role would only linger.
	if _, err := tx.ExecContext(ctx, "UPDATE memberships SET custom_role_id = NULL WHERE id = $1", membershipID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspaces SET version = version + 1, updated_at = $1 WHERE id = $2 AND version = $3",
		now, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "workspace.ownership_transferred", audit.Success, "membership",
		&membershipID, requestID, empty(), now); err != nil {
		return err
	}
	return tx.Commit()
}

// trialEmailKey is the key under which a mailbox's trial is kept: a SHA-256 of the mailbox, where case, a +tag
// and (for Gmail) dots do not make a new mailbox (repositories::billing::trial_email_key).
func trialEmailKey(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain := email, ""
	if at := strings.LastIndexByte(email, '@'); at >= 0 {
		local, domain = email[:at], email[at+1:]
	}
	local, _, _ = strings.Cut(local, "+")
	mailbox := local + "@" + domain
	if domain == "gmail.com" || domain == "googlemail.com" {
		mailbox = strings.ReplaceAll(local, ".", "") + "@gmail.com"
	}
	sum := sha256.Sum256([]byte(mailbox))
	return hex.EncodeToString(sum[:])
}

// suspendOwnedMailboxes suspends the personal mailboxes of membershipID before the membership is removed
// (mail::mailboxes::suspend_owned_mailboxes; the mailstore package has the same function behind its work build
// tag). The membership's removal then sets their owner to NULL and takes the mailbox_members rows along.
func suspendOwnedMailboxes(ctx context.Context, tx *sql.Tx, workspaceID, membershipID, actorID id.ID,
	requestID string, now timestamp.Millis) error {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM mailboxes WHERE workspace_id = $1 AND owner_membership_id = $2",
		workspaceID, membershipID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var mailboxID string
		if err := rows.Scan(&mailboxID); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, mailboxID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, mailboxID := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE mailboxes SET status = 'suspended', updated_at = $1 WHERE id = $2",
			now, mailboxID); err != nil {
			return err
		}
		var resource *id.ID
		if parsed, err := id.Parse(mailboxID); err == nil {
			resource = &parsed
		}
		if err := record(ctx, tx, workspaceID, &actorID, "mail.mailbox_suspended", audit.Success, "mailbox", resource,
			requestID, map[string]any{"reason": "owner_left", "membership_id": membershipID.String()}, now); err != nil {
			return err
		}
	}
	return nil
}

// Audit is one page of the workspace's audit log, for members with audit.view.
func (s *Store) Audit(ctx context.Context, workspaceID, actorID id.ID, cursor *id.ID, limit uint64) ([]audit.Event, *id.ID, error) {
	actor, err := requireActor(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, nil, err
	}
	if !actor.Can(policy.AuditView) {
		return nil, nil, ErrForbidden
	}
	return audit.List(ctx, s.db.Pool(), workspaceID, cursor, pageSize(limit))
}
