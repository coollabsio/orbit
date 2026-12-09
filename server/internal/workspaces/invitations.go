package workspaces

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// maxGuestChannels is how many channels one guest invitation may name (MAX_GUEST_CHANNELS).
const maxGuestChannels = 50

// Delivery is how an invitation reaches the invitee (InvitationDelivery).
type Delivery string

const (
	DeliveryManual Delivery = "manual"
	DeliverySMTP   Delivery = "smtp"
)

// Invitation is the API record (InvitationRecord).
type Invitation struct {
	ID          id.ID            `json:"id"`
	WorkspaceID id.ID            `json:"workspace_id"`
	Email       string           `json:"email"`
	Role        string           `json:"role"`
	Delivery    string           `json:"delivery"`
	Status      string           `json:"status"`
	ExpiresAt   timestamp.Millis `json:"expires_at"`
	CreatedAt   timestamp.Millis `json:"created_at"`
}

// Preview is what an invitation link shows before it is accepted (InvitationPreview).
type Preview struct {
	Email         string `json:"email"`
	WorkspaceName string `json:"workspace_name"`
	// The private channels a guest invitation adds the guest to; empty for other roles.
	Channels []string `json:"channels"`
}

// Acceptance is the API record of an accepted invitation (AcceptanceRecord).
type Acceptance struct {
	WorkspaceID   id.ID `json:"workspace_id"`
	MembershipID  id.ID `json:"membership_id"`
	Created       bool  `json:"created"`
	EmailVerified bool  `json:"email_verified"`
}

// IssuedSession is the session of an account made from an invitation.
type IssuedSession struct {
	ID                id.ID
	Token             string
	AbsoluteExpiresAt timestamp.Millis
}

// Invitations is one page of the workspace's invitations, for members who manage members.
func (s *Store) Invitations(ctx context.Context, workspaceID, actorID id.ID, cursor *id.ID, limit uint64,
	now timestamp.Millis) ([]Invitation, *id.ID, error) {
	actor, err := requireActor(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, nil, err
	}
	if !actor.Can(policy.MembersManage) {
		return nil, nil, ErrForbidden
	}
	size := pageSize(limit)
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, workspace_id, email, role, delivery, expires_at, accepted_at, "+
		"revoked_at, replaced_at, created_at FROM workspace_invitations WHERE workspace_id = $1 "+
		"AND (CAST($2 AS TEXT) IS NULL OR id > $3) ORDER BY id LIMIT $4", workspaceID, cursor, cursor, int64(size)+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	list := []Invitation{}
	more := false
	for rows.Next() {
		if len(list) == size {
			more = true
			break
		}
		var i Invitation
		var accepted, revoked, replaced *int64
		if err := rows.Scan(&i.ID, &i.WorkspaceID, &i.Email, &i.Role, &i.Delivery, &i.ExpiresAt, &accepted, &revoked,
			&replaced, &i.CreatedAt); err != nil {
			return nil, nil, err
		}
		switch {
		case accepted != nil:
			i.Status = "accepted"
		case revoked != nil:
			i.Status = "revoked"
		case replaced != nil:
			i.Status = "replaced"
		case i.ExpiresAt <= now:
			i.Status = "expired"
		default:
			i.Status = "pending"
		}
		list = append(list, i)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return list, nextCursor(more, list, func(i Invitation) id.ID { return i.ID }), nil
}

// Invite invites email with role. A guest invitation names the private channels the guest joins; other roles
// name none. It returns the invitation and its token.
func (s *Store) Invite(ctx context.Context, workspaceID, actorID id.ID, email string, role policy.WorkspaceRole,
	conversationIDs []id.ID, delivery Delivery, requestID string, now timestamp.Millis) (Invitation, string, error) {
	conversationIDs = slices.Clone(conversationIDs)
	slices.SortFunc(conversationIDs, func(a, b id.ID) int { return compareIDs(a, b) })
	conversationIDs = slices.Compact(conversationIDs)
	if (role == policy.Guest) == (len(conversationIDs) == 0) || len(conversationIDs) > maxGuestChannels {
		return Invitation{}, "", ErrGuestChannels
	}
	invitationID := id.New()
	token := identity.GenerateOpaqueToken()
	normalized := identity.NormalizeEmail(email)
	expiresAt := timestamp.Millis(now.Int64() + invitationLifetimeMillis)
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Invitation{}, "", err
	}
	defer tx.Rollback()
	actor, err := requireActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return Invitation{}, "", err
	}
	if check := actor.Invite(role); check != nil {
		reason := "owner_role_forbidden"
		if errors.Is(check, policy.RoleForbidden) {
			reason = "role_forbidden"
		}
		if err := denied(ctx, tx, workspaceID, actorID, "invitation.create_denied", "workspace", &workspaceID,
			requestID, reason, now); err != nil {
			return Invitation{}, "", err
		}
		return Invitation{}, "", ErrForbidden
	}
	var members int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM memberships JOIN users ON users.id = memberships.user_id "+
		"WHERE memberships.workspace_id = $1 AND users.normalized_email = $2", workspaceID, normalized).Scan(&members); err != nil {
		return Invitation{}, "", err
	}
	if members != 0 {
		return Invitation{}, "", ErrConflict
	}
	if role == policy.Guest {
		if err := requireGuestChannels(ctx, tx, workspaceID, actor, conversationIDs); err != nil {
			return Invitation{}, "", err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_invitations SET replaced_at = $1 WHERE workspace_id = $2 "+
		"AND normalized_email = $3 AND accepted_at IS NULL AND revoked_at IS NULL AND replaced_at IS NULL",
		now, workspaceID, normalized); err != nil {
		return Invitation{}, "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_invitations (id, workspace_id, email, normalized_email, role, "+
		"delivery, token_hash, invited_by, expires_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		invitationID, workspaceID, email, normalized, string(role), string(delivery), tokenHash(token), actorID,
		expiresAt, now); err != nil {
		return Invitation{}, "", err
	}
	for _, conversationID := range conversationIDs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_invitation_conversations (invitation_id, conversation_id) "+
			"VALUES ($1, $2)", invitationID, conversationID); err != nil {
			return Invitation{}, "", err
		}
	}
	if err := record(ctx, tx, workspaceID, &actorID, "invitation.created", audit.Success, "workspace_invitation",
		&invitationID, requestID, map[string]any{"delivery": string(delivery), "role": string(role)}, now); err != nil {
		return Invitation{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return Invitation{}, "", err
	}
	return Invitation{ID: invitationID, WorkspaceID: workspaceID, Email: email, Role: string(role),
		Delivery: string(delivery), Status: "pending", ExpiresAt: expiresAt, CreatedAt: now}, token, nil
}

// compareIDs orders ids as the UUID bytes.
func compareIDs(a, b id.ID) int {
	ab, bb := a.Bytes(), b.Bytes()
	return slices.Compare(ab[:], bb[:])
}

// requireGuestChannels: the channels of a guest invitation are open private channels of the workspace that the
// actor manages and is a member of (chat::conversations::require_guest_channels; from_chat maps its errors).
func requireGuestChannels(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor *policy.Actor, conversationIDs []id.ID) error {
	if len(conversationIDs) == 0 || len(conversationIDs) > maxGuestChannels {
		return ErrGuestChannels
	}
	for _, conversationID := range conversationIDs {
		var createdBy *string
		err := tx.QueryRowContext(ctx, "SELECT created_by FROM chat_conversations WHERE id = $1 AND workspace_id = $2 "+
			"AND kind = 'private' AND archived_at IS NULL", conversationID, workspaceID).Scan(&createdBy)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && createdBy == nil) {
			return ErrGuestChannels
		}
		if err != nil {
			return err
		}
		creator, err := id.Parse(*createdBy)
		if err != nil {
			return ErrConflict
		}
		if !actor.CanManageChatChannel(creator) {
			return ErrForbidden
		}
		// As for adding a member: only a member of the channel brings people into it.
		var member db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM chat_members WHERE conversation_id = $1 AND user_id = $2)",
			conversationID, actor.UserID).Scan(&member); err != nil {
			return err
		}
		if !member {
			return ErrForbidden
		}
	}
	return nil
}

// RevokeInvitation takes back a pending invitation.
func (s *Store) RevokeInvitation(ctx context.Context, workspaceID, invitationID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := requireActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !actor.Can(policy.MembersManage) {
		if err := denied(ctx, tx, workspaceID, actorID, "invitation.revoke_denied", "workspace_invitation",
			&invitationID, requestID, "role_forbidden", now); err != nil {
			return err
		}
		return ErrForbidden
	}
	result, err := tx.ExecContext(ctx, "UPDATE workspace_invitations SET revoked_at = $1 WHERE id = $2 AND workspace_id = $3 "+
		"AND accepted_at IS NULL AND revoked_at IS NULL AND replaced_at IS NULL AND expires_at > $4",
		now, invitationID, workspaceID, now)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed == 0 {
		return ErrNotFound
	}
	if err := record(ctx, tx, workspaceID, &actorID, "invitation.revoked", audit.Success, "workspace_invitation",
		&invitationID, requestID, empty(), now); err != nil {
		return err
	}
	return tx.Commit()
}

type invitationRow struct {
	id, workspaceID   id.ID
	normalizedEmail   string
	role, delivery    string
	expiresAt         int64
	accepted, revoked *int64
	replaced          *int64
}

func (r invitationRow) inactive(now timestamp.Millis) bool {
	return r.expiresAt <= now.Int64() || r.accepted != nil || r.revoked != nil || r.replaced != nil
}

func loadInvitation(ctx context.Context, q db.Querier, hash []byte) (*invitationRow, error) {
	var r invitationRow
	var invitationText, workspaceText string
	err := q.QueryRowContext(ctx, "SELECT id, workspace_id, normalized_email, role, delivery, expires_at, accepted_at, "+
		"revoked_at, replaced_at FROM workspace_invitations WHERE token_hash = $1", hash).
		Scan(&invitationText, &workspaceText, &r.normalizedEmail, &r.role, &r.delivery, &r.expiresAt, &r.accepted,
			&r.revoked, &r.replaced)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.id, err = id.Parse(invitationText); err != nil {
		return nil, ErrConflict
	}
	if r.workspaceID, err = id.Parse(workspaceText); err != nil {
		return nil, ErrConflict
	}
	return &r, nil
}

// invitationWriteLock is the live socket's write lock of the invitation's workspace (none for an unknown token),
// held from before an acceptance's transaction until its chat events are out, so the events go out in commit
// order.
func (s *Store) invitationWriteLock(ctx context.Context, hash []byte) (func(), error) {
	var workspaceText string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT workspace_id FROM workspace_invitations WHERE token_hash = $1", hash).
		Scan(&workspaceText)
	if errors.Is(err, sql.ErrNoRows) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	workspaceID, err := id.Parse(workspaceText)
	if err != nil {
		return nil, ErrConflict
	}
	return live.Of(s.db).WriteLock(ctx, workspaceID)
}

// joinInvitedChannels is hooks.JoinInvitedChannels with from_chat's error mapping.
func joinInvitedChannels(ctx context.Context, tx *sql.Tx, workspaceID, invitationID, userID id.ID,
	now timestamp.Millis) (func(ctx context.Context), error) {
	publish, err := hooks.JoinInvitedChannels(ctx, tx, workspaceID, invitationID, userID, now)
	if errors.Is(err, hooks.ErrInvitationChannelsGone) {
		return nil, ErrConflict
	}
	return publish, err
}

// AcceptInvitation makes the signed-in user a member of the invitation's workspace (or keeps their membership).
func (s *Store) AcceptInvitation(ctx context.Context, token string, userID id.ID, userEmail, requestID string,
	now timestamp.Millis) (Acceptance, error) {
	hash := tokenHash(token)
	unlock, err := s.invitationWriteLock(ctx, hash)
	if err != nil {
		return Acceptance{}, err
	}
	defer unlock()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Acceptance{}, err
	}
	defer tx.Rollback()
	row, err := loadInvitation(ctx, tx, hash)
	if err != nil {
		return Acceptance{}, err
	}
	if row == nil {
		if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &userID, Action: "invitation.accept_failed",
			Outcome: audit.Failure, ResourceType: "workspace_invitation", RequestID: requestID,
			Metadata: map[string]any{"reason": "invalid"}, Now: now}); err != nil {
			return Acceptance{}, err
		}
		if err := tx.Commit(); err != nil {
			return Acceptance{}, err
		}
		return Acceptance{}, ErrInvalidInvitation
	}
	if row.inactive(now) {
		if err := denied(ctx, tx, row.workspaceID, userID, "invitation.accept_failed", "workspace_invitation", &row.id,
			requestID, "inactive", now); err != nil {
			return Acceptance{}, err
		}
		return Acceptance{}, ErrInvalidInvitation
	}
	if row.normalizedEmail != identity.NormalizeEmail(userEmail) {
		if err := denied(ctx, tx, row.workspaceID, userID, "invitation.accept_failed", "workspace_invitation", &row.id,
			requestID, "email_mismatch", now); err != nil {
			return Acceptance{}, err
		}
		return Acceptance{}, ErrEmailMismatch
	}
	var existing string
	err = tx.QueryRowContext(ctx, "SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		row.workspaceID, userID).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Acceptance{}, err
	}
	var membershipID id.ID
	created := false
	var publish func(ctx context.Context)
	if err == nil {
		if membershipID, err = id.Parse(existing); err != nil {
			return Acceptance{}, ErrConflict
		}
	} else {
		membershipID, created = id.New(), true
		if _, err := tx.ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, 0, $5, $6)", membershipID, row.workspaceID, userID, row.role, now, now); err != nil {
			return Acceptance{}, err
		}
		if err := joinPublicChannels(ctx, tx, row.workspaceID, userID, now); err != nil {
			return Acceptance{}, err
		}
		if publish, err = joinInvitedChannels(ctx, tx, row.workspaceID, row.id, userID, now); err != nil {
			return Acceptance{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_invitations SET accepted_at = $1 WHERE id = $2 AND workspace_id = $3",
		now, row.id, row.workspaceID); err != nil {
		return Acceptance{}, err
	}
	emailVerified := row.delivery == string(DeliverySMTP)
	if emailVerified {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET email_verified_at = COALESCE(email_verified_at, $1) WHERE id = $2",
			now, userID); err != nil {
			return Acceptance{}, err
		}
	}
	if err := record(ctx, tx, row.workspaceID, &userID, "invitation.accepted", audit.Success, "membership",
		&membershipID, requestID, map[string]any{"delivery": row.delivery}, now); err != nil {
		return Acceptance{}, err
	}
	if err := tx.Commit(); err != nil {
		return Acceptance{}, err
	}
	if publish != nil {
		publish(ctx)
	}
	return Acceptance{WorkspaceID: row.workspaceID, MembershipID: membershipID, Created: created,
		EmailVerified: emailVerified}, nil
}

// RegisterInvitedAccount makes an account, its membership and a session from an invitation, in one transaction.
func (s *Store) RegisterInvitedAccount(ctx context.Context, token, email, displayName, passwordHash, requestID string,
	now timestamp.Millis) (Acceptance, IssuedSession, error) {
	const day = 24 * 60 * 60 * 1000
	hash := tokenHash(token)
	normalized := identity.NormalizeEmail(email)
	userID, membershipID, sessionID := id.New(), id.New(), id.New()
	sessionToken := identity.GenerateOpaqueToken()
	idleExpiresAt := timestamp.Millis(now.Int64() + 30*day)
	absoluteExpiresAt := timestamp.Millis(now.Int64() + 90*day)
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Acceptance{}, IssuedSession{}, err
	}
	defer tx.Rollback()
	fail := func(err error) (Acceptance, IssuedSession, error) { return Acceptance{}, IssuedSession{}, err }
	row, err := loadInvitation(ctx, tx, hash)
	if err != nil {
		return fail(err)
	}
	registrationFailed := func(reason string) error {
		if err := record(ctx, tx, row.workspaceID, nil, "invitation.registration_failed", audit.Failure,
			"workspace_invitation", &row.id, requestID, map[string]any{"reason": reason}, now); err != nil {
			return err
		}
		return tx.Commit()
	}
	if row == nil {
		if err := audit.RecordGlobal(ctx, tx, audit.Entry{Action: "invitation.registration_failed", Outcome: audit.Failure,
			ResourceType: "workspace_invitation", RequestID: requestID, Metadata: map[string]any{"reason": "invalid"},
			Now: now}); err != nil {
			return fail(err)
		}
		if err := tx.Commit(); err != nil {
			return fail(err)
		}
		return fail(ErrInvalidInvitation)
	}
	if row.inactive(now) {
		if err := registrationFailed("inactive"); err != nil {
			return fail(err)
		}
		return fail(ErrInvalidInvitation)
	}
	if row.normalizedEmail != normalized {
		if err := registrationFailed("email_mismatch"); err != nil {
			return fail(err)
		}
		return fail(ErrEmailMismatch)
	}
	var existing int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE normalized_email = $1", normalized).Scan(&existing); err != nil {
		return fail(err)
	}
	if existing != 0 {
		return fail(ErrRegistrationRequiresSignIn)
	}
	var verifiedAt *int64
	if row.delivery == string(DeliverySMTP) {
		verifiedAt = new(int64)
		*verifiedAt = now.Int64()
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, "+
		"email_verified_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
		userID, email, normalized, displayName, passwordHash, verifiedAt, now, now); err != nil {
		return fail(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 0, $5, $6)", membershipID, row.workspaceID, userID, row.role, now, now); err != nil {
		return fail(err)
	}
	if err := joinPublicChannels(ctx, tx, row.workspaceID, userID, now); err != nil {
		return fail(err)
	}
	publish, err := joinInvitedChannels(ctx, tx, row.workspaceID, row.id, userID, now)
	if err != nil {
		return fail(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_invitations SET accepted_at = $1 WHERE id = $2 AND workspace_id = $3",
		now, row.id, row.workspaceID); err != nil {
		return fail(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, "+
		"idle_expires_at, absolute_expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
		sessionID, tokenHash(sessionToken), userID, now, now, idleExpiresAt, absoluteExpiresAt); err != nil {
		return fail(err)
	}
	if err := record(ctx, tx, row.workspaceID, &userID, "invitation.accepted", audit.Success, "membership",
		&membershipID, requestID, map[string]any{"delivery": row.delivery, "new_account": true}, now); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	if publish != nil {
		publish(ctx)
	}
	return Acceptance{WorkspaceID: row.workspaceID, MembershipID: membershipID, Created: true,
			EmailVerified: row.delivery == string(DeliverySMTP)},
		IssuedSession{ID: sessionID, Token: sessionToken, AbsoluteExpiresAt: absoluteExpiresAt}, nil
}

// PreviewInvitation is a pending invitation's address, workspace and guest channels.
func (s *Store) PreviewInvitation(ctx context.Context, token string, now timestamp.Millis) (Preview, error) {
	var invitationID string
	var p Preview
	err := s.db.Pool().QueryRowContext(ctx, "SELECT invitations.id, invitations.email, workspaces.name AS workspace_name "+
		"FROM workspace_invitations AS invitations "+
		"JOIN workspaces ON workspaces.id = invitations.workspace_id "+
		"WHERE invitations.token_hash = $1 AND invitations.expires_at > $2 "+
		"AND invitations.accepted_at IS NULL AND invitations.revoked_at IS NULL "+
		"AND invitations.replaced_at IS NULL AND workspaces.deleted_at IS NULL", tokenHash(token), now).
		Scan(&invitationID, &p.Email, &p.WorkspaceName)
	if errors.Is(err, sql.ErrNoRows) {
		return Preview{}, ErrInvalidInvitation
	}
	if err != nil {
		return Preview{}, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT c.name FROM workspace_invitation_conversations i "+
		"JOIN chat_conversations c ON c.id = i.conversation_id "+
		"WHERE i.invitation_id = $1 AND c.kind = 'private' AND c.archived_at IS NULL "+
		"ORDER BY c.name", invitationID)
	if err != nil {
		return Preview{}, err
	}
	defer rows.Close()
	p.Channels = []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return Preview{}, err
		}
		p.Channels = append(p.Channels, name)
	}
	return p, rows.Err()
}

// ValidateInvitedRegistration checks an invitation before the password of a new account is hashed. An unknown
// token is only counted (security_probe_summaries).
func (s *Store) ValidateInvitedRegistration(ctx context.Context, token, email, requestID string, now timestamp.Millis) error {
	row, err := loadInvitation(ctx, s.db.Pool(), tokenHash(token))
	if err != nil {
		return err
	}
	if row == nil {
		if err := s.summarizeInvalidInvitationProbe(ctx, now); err != nil {
			return err
		}
		return ErrInvalidInvitation
	}
	if row.inactive(now) {
		if err := s.recordRegistrationFailure(ctx, row, "inactive", requestID, now); err != nil {
			return err
		}
		return ErrInvalidInvitation
	}
	normalized := identity.NormalizeEmail(email)
	if row.normalizedEmail != normalized {
		if err := s.recordRegistrationFailure(ctx, row, "email_mismatch", requestID, now); err != nil {
			return err
		}
		return ErrEmailMismatch
	}
	var existing int64
	if err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE normalized_email = $1", normalized).
		Scan(&existing); err != nil {
		return err
	}
	if existing != 0 {
		return ErrRegistrationRequiresSignIn
	}
	return nil
}

func (s *Store) recordRegistrationFailure(ctx context.Context, row *invitationRow, reason, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := record(ctx, tx, row.workspaceID, nil, "invitation.registration_failed", audit.Failure,
		"workspace_invitation", &row.id, requestID, map[string]any{"reason": reason}, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) summarizeInvalidInvitationProbe(ctx context.Context, now timestamp.Millis) error {
	const bucketMillis = 5 * 60 * 1000
	bucket := now.Int64() - ((now.Int64()%bucketMillis)+bucketMillis)%bucketMillis
	_, err := s.db.Pool().ExecContext(ctx, "INSERT INTO security_probe_summaries (kind, bucket_started_at, attempt_count, last_attempt_at) "+
		"VALUES ('invitation.registration_invalid', $1, 1, $2) "+
		"ON CONFLICT(kind, bucket_started_at) DO UPDATE SET "+
		"attempt_count = security_probe_summaries.attempt_count + 1, last_attempt_at = excluded.last_attempt_at",
		bucket, now)
	return err
}
