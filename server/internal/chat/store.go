package chat

// store.go is the repository, the rows, the access checks and the
// message hydration that every other file uses.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// Store is ChatRepository.
type Store struct {
	db      *db.Database
	uploads *files.UploadService
}

func NewStore(database *db.Database) *Store {
	return &Store{db: database}
}

// WithUploads gives the store the upload service of chat files, emoji and stickers. A store without one only
// serves what needs no file (as the invitation hook's store).
func (s *Store) WithUploads(uploads *files.UploadService) *Store {
	s.uploads = uploads
	return s
}

func (s *Store) Database() *db.Database { return s.db }

// MessageMaxChars is the most characters a new or edited message can have, from Admin → Limits.
func (s *Store) MessageMaxChars(ctx context.Context) (int, error) {
	var value int64
	if err := s.db.Pool().QueryRowContext(ctx,
		"SELECT chat_message_max_chars FROM instance_settings WHERE id = 1").Scan(&value); err != nil {
		return 0, err
	}
	return int(max(value, 0)), nil
}

// finish commits a write. The audiences become user ids first, inside the transaction, so they are the readers
// of each conversation as this write left them.
func finish[T any](ctx context.Context, tx *sql.Tx, e *events, value T) (*Written[T], error) {
	emitted, err := resolve(ctx, tx, e.list)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	inbox := e.inbox
	if inbox == nil {
		inbox = []id.ID{}
	}
	return &Written[T]{Value: value, Events: emitted, Counted: e.counted, Replied: e.replied, Inbox: inbox}, nil
}

type readers struct {
	public bool
	users  []id.ID
}

// resolve is the audiences of events as user ids: the readers of each conversation as q sees it.
func resolve(ctx context.Context, q db.Querier, list []pendingEvent) ([]Emitted, error) {
	members := map[id.ID]readers{}
	emitted := make([]Emitted, 0, len(list))
	for _, pending := range list {
		var recipients live.Recipients
		switch pending.audience.kind {
		case audienceWorkspace:
			recipients = live.Workspace()
		case audienceUser:
			recipients = live.Users(pending.audience.id)
		default:
			conversationID := pending.audience.id
			found, ok := members[conversationID]
			if !ok {
				var public db.Flag
				err := q.QueryRowContext(ctx, "SELECT kind = 'public' FROM chat_conversations WHERE id = $1",
					conversationID).Scan(&public)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				users, err := memberIDs(ctx, q, conversationID)
				if err != nil {
					return nil, err
				}
				found = readers{public: bool(public), users: users}
				members[conversationID] = found
			}
			switch {
			case pending.audience.kind == audienceOutsiders:
				recipients = live.WorkspaceExcept(found.users...)
			case found.public:
				recipients = live.Workspace()
			default:
				recipients = live.Users(found.users...)
			}
		}
		emitted = append(emitted, Emitted{Recipients: recipients, Event: pending.event})
	}
	return emitted, nil
}

// conversation is one chat_conversations row.
type conversation struct {
	ID            id.ID
	WorkspaceID   id.ID
	Kind          ConversationKind
	Name          string
	Topic         string
	CategoryID    *id.ID
	Position      int64
	IsDefault     bool
	SelfDm        bool
	ArchivedAt    *int64
	CreatedBy     id.ID
	CreatedAt     int64
	LastMessageAt *int64
	MessageCount  int64
}

const conversationColumns = "c.id, c.workspace_id, c.kind, c.name, c.topic, c.category_id, " +
	"c.position, c.is_default, c.archived_at, c.created_by, c.created_at, c.last_message_at, " +
	"c.message_count, (c.kind = 'dm' AND c.dm_key NOT LIKE '%,%') AS self_dm"

// conversationDest is the scan targets of conversationColumns, in order.
func (c *conversation) dest(kind *string, isDefault, selfDm *db.Flag) []any {
	return []any{&c.ID, &c.WorkspaceID, kind, &c.Name, &c.Topic, &c.CategoryID, &c.Position, isDefault,
		&c.ArchivedAt, &c.CreatedBy, &c.CreatedAt, &c.LastMessageAt, &c.MessageCount, selfDm}
}

// scanConversation scans conversationColumns followed by extra targets.
func scanConversation(row interface{ Scan(...any) error }, extra ...any) (*conversation, error) {
	var (
		c                 conversation
		kind              string
		isDefault, selfDm db.Flag
	)
	if err := row.Scan(append(c.dest(&kind, &isDefault, &selfDm), extra...)...); err != nil {
		return nil, err
	}
	parsed, err := parseConversationKind(kind)
	if err != nil {
		return nil, err
	}
	c.Kind, c.IsDefault, c.SelfDm = parsed, bool(isDefault), bool(selfDm)
	return &c, nil
}

// member is the caller's own chat_members row.
type member struct {
	Notify            NotifyLevel
	Favorite          bool
	LastReadMessageID *id.ID
	ReadCount         int64
	MentionCount      int64
	BroadcastCount    int64
}

func (m *member) state(c *conversation) ConversationStateRecord {
	broadcasts := m.BroadcastCount
	if m.Notify == NotifyMuted {
		broadcasts = 0
	}
	return ConversationStateRecord{
		ConversationID:    c.ID,
		LastReadMessageID: m.LastReadMessageID,
		UnreadCount:       max(c.MessageCount-m.ReadCount, 0),
		MentionCount:      m.MentionCount + broadcasts,
		Notify:            m.Notify,
		Favorite:          m.Favorite,
	}
}

const memberColumns = "m.notify, m.favorite, m.last_read_message_id, m.read_count, " +
	"m.mention_count, m.broadcast_count"

// memberScan holds the scan targets of memberColumns.
type memberScan struct {
	m        member
	notify   string
	favorite db.Flag
}

func (s *memberScan) dest() []any {
	return []any{&s.notify, &s.favorite, &s.m.LastReadMessageID, &s.m.ReadCount, &s.m.MentionCount,
		&s.m.BroadcastCount}
}

func (s *memberScan) member() (*member, error) {
	notify, err := parseNotifyLevel(s.notify)
	if err != nil {
		return nil, err
	}
	m := s.m
	m.Notify, m.Favorite = notify, bool(s.favorite)
	return &m, nil
}

// scanConversationMember scans conversationColumns, memberColumns and extra targets: the state of one member.
func scanConversationMember(row interface{ Scan(...any) error }, extra ...any) (*conversation, *member, error) {
	var ms memberScan
	c, err := scanConversation(row, append(ms.dest(), extra...)...)
	if err != nil {
		return nil, nil, err
	}
	m, err := ms.member()
	if err != nil {
		return nil, nil, err
	}
	return c, m, nil
}

// accessInfo is the caller in one conversation that it can read.
type accessInfo struct {
	actor        *policy.Actor
	conversation *conversation
	member       *member
}

func (a *accessInfo) requireMember() (*member, error) {
	if a.member == nil {
		return nil, forbidden("Join the channel first.")
	}
	return a.member, nil
}

func (a *accessInfo) requireOpen() error {
	if a.conversation.ArchivedAt != nil {
		return forbidden("This channel is archived.")
	}
	return nil
}

// requireManage: the creator and chat managers; never for a DM.
func (a *accessInfo) requireManage() error {
	if a.conversation.Kind != KindDm && a.actor.CanManageChatChannel(a.conversation.CreatedBy) {
		return nil
	}
	return forbidden("Only the channel's creator and workspace owners and admins can do this.")
}

// loadActor: non-members of the workspace and trashed workspaces are ErrNotFound. Guests pass: every
// conversation check decides what a guest may see.
func loadActor(ctx context.Context, q db.Querier, workspaceID, userID id.ID) (*policy.Actor, error) {
	actor, err := access.ChatActor(ctx, q, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	return actor, nil
}

func loadConversation(ctx context.Context, q db.Querier, workspaceID, conversationID id.ID) (*conversation, error) {
	c, err := scanConversation(q.QueryRowContext(ctx,
		"SELECT "+conversationColumns+" FROM chat_conversations c WHERE c.id = $1 AND c.workspace_id = $2",
		conversationID, workspaceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func loadMember(ctx context.Context, q db.Querier, conversationID, userID id.ID) (*member, error) {
	var ms memberScan
	err := q.QueryRowContext(ctx,
		"SELECT "+memberColumns+" FROM chat_members m WHERE m.conversation_id = $1 AND m.user_id = $2",
		conversationID, userID).Scan(ms.dest()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ms.member()
}

// loadAccess: a private channel or DM that the caller is not in does not exist for the caller. Neither does a
// public channel for a guest: guests only see the conversations they are in.
func loadAccess(ctx context.Context, q db.Querier, workspaceID, userID, conversationID id.ID) (*accessInfo, error) {
	actor, err := loadActor(ctx, q, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	c, err := loadConversation(ctx, q, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, ErrNotFound
	}
	m, err := loadMember(ctx, q, conversationID, userID)
	if err != nil {
		return nil, err
	}
	if m == nil && (c.Kind != KindPublic || actor.IsGuest()) {
		return nil, ErrNotFound
	}
	if c.Kind == KindDm {
		var reachable db.Flag
		if err := q.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM chat_conversations c WHERE c.id = $1 AND "+reachableDm+")",
			conversationID).Scan(&reachable); err != nil {
			return nil, err
		}
		if !reachable {
			return nil, ErrNotFound
		}
	}
	return &accessInfo{actor: actor, conversation: c, member: m}, nil
}

// scanIDs reads one id column.
func scanIDs(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []id.ID{}
	for rows.Next() {
		var value id.ID
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		ids = append(ids, value)
	}
	return ids, rows.Err()
}

func memberIDs(ctx context.Context, q db.Querier, conversationID id.ID) ([]id.ID, error) {
	return scanIDs(ctx, q,
		"SELECT user_id FROM chat_members WHERE conversation_id = $1 ORDER BY joined_at, user_id", conversationID)
}

// JoinPublicChannels puts a new workspace member into every live public channel, with everything read, the way
// the chat_default_channel_for_member trigger does for #general. Every insert into memberships calls this in
// the same transaction, so a public channel always has every workspace member. Channels the member is in
// already stay as they are. Guests join none.
func JoinPublicChannels(ctx context.Context, q db.Querier, workspaceID, userID id.ID, now timestamp.Millis) error {
	_, err := q.ExecContext(ctx,
		"INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, "+
			"last_read_message_id, read_count, joined_at) "+
			"SELECT c.id, $1, c.workspace_id, 'mentions', "+
			"(SELECT id FROM chat_messages WHERE conversation_id = c.id ORDER BY id DESC LIMIT 1), "+
			"c.message_count, $2 "+
			"FROM chat_conversations c "+
			"WHERE c.workspace_id = $3 AND c.kind = 'public' AND c.archived_at IS NULL "+
			"AND EXISTS (SELECT 1 FROM memberships WHERE memberships.workspace_id = c.workspace_id "+
			"AND memberships.user_id = $1 AND memberships.role <> 'guest') "+
			"ON CONFLICT (conversation_id, user_id) DO NOTHING",
		userID, now, workspaceID)
	return err
}

// workspaceMemberIDs is every member of the workspace who is in its public channels: everyone but guests.
func workspaceMemberIDs(ctx context.Context, q db.Querier, workspaceID id.ID) ([]id.ID, error) {
	return scanIDs(ctx, q,
		"SELECT user_id FROM memberships WHERE workspace_id = $1 AND role <> 'guest' ORDER BY created_at, user_id",
		workspaceID)
}

// publicFor is SQL: the conversation c is public, and userID (an SQL expression) is no guest, so it may read it
// without being in it.
func publicFor(userID string) string {
	return "(c.kind = 'public' AND EXISTS (SELECT 1 FROM memberships reader " +
		"WHERE reader.workspace_id = c.workspace_id AND reader.user_id = " + userID + " " +
		"AND reader.role <> 'guest'))"
}

// reachableDm is SQL: the conversation c is no DM, or every guest in it still shares an open channel with every
// other member. A DM that fails this does not exist for anyone, as in OpenDm.
const reachableDm = "(c.kind <> 'dm' OR NOT EXISTS (SELECT 1 FROM chat_members dm_guest " +
	"JOIN memberships dm_role ON dm_role.workspace_id = c.workspace_id " +
	"AND dm_role.user_id = dm_guest.user_id AND dm_role.role = 'guest' " +
	"JOIN chat_members dm_other ON dm_other.conversation_id = dm_guest.conversation_id " +
	"AND dm_other.user_id <> dm_guest.user_id " +
	"WHERE dm_guest.conversation_id = c.id AND NOT EXISTS (SELECT 1 FROM chat_members dm_own " +
	"JOIN chat_members dm_theirs ON dm_theirs.conversation_id = dm_own.conversation_id " +
	"JOIN chat_conversations dm_shared ON dm_shared.id = dm_own.conversation_id " +
	"WHERE dm_own.workspace_id = c.workspace_id AND dm_own.user_id = dm_guest.user_id " +
	"AND dm_theirs.user_id = dm_other.user_id AND dm_shared.kind <> 'dm' " +
	"AND dm_shared.archived_at IS NULL)))"

// ReachableDm is reachable_dm for other packages (search, MCP).
func ReachableDm() string { return reachableDm }

// guestIDs is the guests among userIDs, which has no duplicates.
func (s *Store) guestIDs(ctx context.Context, q db.Querier, workspaceID id.ID, userIDs []id.ID) ([]id.ID, error) {
	return scanIDs(ctx, q,
		"SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'guest' AND user_id "+s.inIDs(2),
		workspaceID, idList(userIDs))
}

func conversationRecord(c *conversation, memberIDs []id.ID) ConversationRecord {
	if memberIDs == nil {
		memberIDs = []id.ID{}
	}
	record := ConversationRecord{
		ID:         c.ID,
		Kind:       c.Kind,
		Name:       c.Name,
		Topic:      c.Topic,
		CategoryID: c.CategoryID,
		Position:   c.Position,
		MemberIDs:  memberIDs,
		IsDefault:  c.IsDefault,
		SelfDm:     c.SelfDm,
		Archived:   c.ArchivedAt != nil,
		CreatedBy:  c.CreatedBy,
		CreatedAt:  timestamp.FromMillis(c.CreatedAt),
	}
	if c.LastMessageAt != nil {
		at := timestamp.FromMillis(*c.LastMessageAt)
		record.LastMessageAt = &at
	}
	return record
}

// currentConversationRecord is the conversation as it is now, with its members.
func currentConversationRecord(ctx context.Context, q db.Querier, workspaceID, conversationID id.ID) (ConversationRecord, error) {
	c, err := loadConversation(ctx, q, workspaceID, conversationID)
	if err != nil {
		return ConversationRecord{}, err
	}
	if c == nil {
		return ConversationRecord{}, ErrNotFound
	}
	members, err := memberIDs(ctx, q, conversationID)
	if err != nil {
		return ConversationRecord{}, err
	}
	return conversationRecord(c, members), nil
}

// currentState is the caller's state as it is now; nil when the caller is not a member.
func currentState(ctx context.Context, q db.Querier, workspaceID, conversationID, userID id.ID) (*ConversationStateRecord, error) {
	c, err := loadConversation(ctx, q, workspaceID, conversationID)
	if err != nil || c == nil {
		return nil, err
	}
	m, err := loadMember(ctx, q, conversationID, userID)
	if err != nil || m == nil {
		return nil, err
	}
	state := m.state(c)
	return &state, nil
}

const messageSelect = "SELECT m.id, m.conversation_id, m.thread_root_id, m.kind, m.author_id, " +
	"m.body, m.mention_channel, m.mention_here, m.also_in_channel, m.nonce, m.pinned_at, " +
	"m.edited_at, m.deleted_at, m.created_at, m.reply_count, m.reply_user_ids, m.last_reply_id, " +
	"l.author_id AS last_author_id, l.body AS last_body, l.created_at AS last_created_at, " +
	"l.bot_name AS last_bot_name, " +
	"(l.sticker_id IS NOT NULL OR COALESCE(l.media_kind, '') = 'sticker') AS last_sticker, " +
	"COALESCE(l.media_kind, '') = 'gif' AS last_gif, " +
	"(q.sticker_id IS NOT NULL OR COALESCE(q.media_kind, '') = 'sticker') AS quoted_sticker, " +
	"COALESCE(q.media_kind, '') = 'gif' AS quoted_gif, " +
	"m.reply_to_id, q.author_id AS quoted_author_id, substr(q.body, 1, 200) AS quoted_body, " +
	"m.forward_of_id, m.forward_conversation_id, m.forward_author_id, m.forward_created_at, " +
	"m.forward_bot_name, q.bot_name AS quoted_bot_name, m.webhook_id, m.bot_name, m.bot_icon_url, m.bot_icon_emoji, " +
	"CAST(CASE WHEN wh.request_url IS NOT NULL AND wh.revoked_at IS NULL THEN 1 ELSE 0 END AS BIGINT) " +
	"AS bot_interactive, " +
	"m.blocks, " +
	"m.sticker_id, s.workspace_id AS sticker_workspace_id, s.name AS sticker_name, " +
	"m.call_id, cl.started_at AS call_started_at, cl.ended_at AS call_ended_at, cl.missed AS call_missed, " +
	// The people of a call: each user's first device. COUNT(DISTINCT …) would sort in a temporary b-tree.
	"CAST((SELECT COUNT(*) FROM call_participants cp WHERE cp.call_id = m.call_id AND NOT EXISTS " +
	"(SELECT 1 FROM call_participants op WHERE op.call_id = cp.call_id AND op.user_id = cp.user_id " +
	"AND op.id < cp.id)) AS BIGINT) AS call_people, " +
	"m.media_kind, m.media_url, m.media_width, m.media_height, m.media_title " +
	"FROM chat_messages m LEFT JOIN chat_messages l ON l.id = m.last_reply_id " +
	"LEFT JOIN calls cl ON cl.id = m.call_id " +
	"LEFT JOIN chat_messages q ON q.id = m.reply_to_id AND q.deleted_at IS NULL " +
	"LEFT JOIN custom_stickers s ON s.id = m.sticker_id " +
	"LEFT JOIN chat_webhooks wh ON wh.id = m.webhook_id"

// messageRow is the scan targets of messageSelect.
type messageRow struct {
	id, conversationID                                  id.ID
	threadRootID                                        *id.ID
	kind, authorID, body                                string
	mentionChannel, mentionHere, alsoInChannel          db.Flag
	nonce                                               *string
	pinnedAt, editedAt, deletedAt                       *int64
	createdAt, replyCount                               int64
	replyUserIDs                                        string
	lastReplyID                                         *id.ID
	lastAuthorID                                        *id.ID
	lastBody                                            *string
	lastCreatedAt                                       *int64
	lastBotName                                         *string
	lastSticker, lastGif, quotedSticker, quotedGif      db.Flag
	replyToID, quotedAuthorID                           *id.ID
	quotedBody                                          *string
	forwardOfID, forwardConversationID, forwardAuthorID *id.ID
	forwardCreatedAt                                    *int64
	forwardBotName, quotedBotName                       *string
	webhookID                                           *id.ID
	botName, botIconURL, botIconEmoji                   *string
	botInteractive                                      db.Flag
	blocks                                              *string
	stickerID, stickerWorkspaceID                       *id.ID
	stickerName                                         *string
	callID                                              *id.ID
	callStartedAt, callEndedAt, callMissed, callPeople  *int64
	mediaKind, mediaURL, mediaTitle                     *string
	mediaWidth, mediaHeight                             *int64
}

func (r *messageRow) dest() []any {
	return []any{&r.id, &r.conversationID, &r.threadRootID, &r.kind, &r.authorID, &r.body, &r.mentionChannel,
		&r.mentionHere, &r.alsoInChannel, &r.nonce, &r.pinnedAt, &r.editedAt, &r.deletedAt, &r.createdAt,
		&r.replyCount, &r.replyUserIDs, &r.lastReplyID, &r.lastAuthorID, &r.lastBody, &r.lastCreatedAt,
		&r.lastBotName, &r.lastSticker, &r.lastGif, &r.quotedSticker, &r.quotedGif, &r.replyToID, &r.quotedAuthorID, &r.quotedBody,
		&r.forwardOfID, &r.forwardConversationID, &r.forwardAuthorID, &r.forwardCreatedAt, &r.forwardBotName,
		&r.quotedBotName, &r.webhookID, &r.botName, &r.botIconURL, &r.botIconEmoji, &r.botInteractive,
		&r.blocks, &r.stickerID, &r.stickerWorkspaceID, &r.stickerName, &r.callID, &r.callStartedAt,
		&r.callEndedAt, &r.callMissed, &r.callPeople, &r.mediaKind, &r.mediaURL, &r.mediaWidth, &r.mediaHeight,
		&r.mediaTitle}
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func valueOr(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func millisPtr(p *int64) *timestamp.Millis {
	if p == nil {
		return nil
	}
	m := timestamp.FromMillis(*p)
	return &m
}

// storedSide is a stored width or height of message media.
func storedSide(value *int64) (int64, bool) {
	if value == nil || *value < 0 {
		return 0, false
	}
	return *value, true
}

// record is message_from_row.
func (r *messageRow) record() (MessageRecord, error) {
	var replyUserIDs []id.ID
	if err := json.Unmarshal([]byte(r.replyUserIDs), &replyUserIDs); err != nil {
		return MessageRecord{}, corrupt("reply authors")
	}
	if replyUserIDs == nil {
		replyUserIDs = []id.ID{}
	}
	var lastReply *ReplyPreviewRecord
	if r.lastAuthorID != nil {
		createdAt := int64(0)
		if r.lastCreatedAt != nil {
			createdAt = *r.lastCreatedAt
		}
		lastReply = &ReplyPreviewRecord{
			AuthorID:  *r.lastAuthorID,
			Body:      str(r.lastBody),
			Sticker:   bool(r.lastSticker),
			Gif:       bool(r.lastGif),
			CreatedAt: timestamp.FromMillis(createdAt),
			BotName:   r.lastBotName,
		}
	}
	// A deleted root stays empty: it quotes nothing, is no forward and shows no sticker.
	deleted := r.deletedAt != nil
	var replyTo *ReplyToRecord
	// No quoted author: the quoted message is deleted.
	if !deleted && r.replyToID != nil && r.quotedAuthorID != nil {
		replyTo = &ReplyToRecord{
			ID:       *r.replyToID,
			AuthorID: *r.quotedAuthorID,
			Body:     str(r.quotedBody),
			Sticker:  bool(r.quotedSticker),
			Gif:      bool(r.quotedGif),
			BotName:  r.quotedBotName,
		}
	}
	var forwarded *ForwardedRecord
	if !deleted && r.forwardOfID != nil && r.forwardConversationID != nil && r.forwardAuthorID != nil &&
		r.forwardCreatedAt != nil {
		forwarded = &ForwardedRecord{
			MessageID:      *r.forwardOfID,
			ConversationID: *r.forwardConversationID,
			AuthorID:       *r.forwardAuthorID,
			CreatedAt:      timestamp.FromMillis(*r.forwardCreatedAt),
			BotName:        r.forwardBotName,
		}
	}
	// No workspace: the sticker is deleted.
	var sticker *StickerRecord
	if !deleted && r.stickerID != nil && r.stickerWorkspaceID != nil {
		sticker = &StickerRecord{
			ID:   *r.stickerID,
			Name: str(r.stickerName),
			URL:  stickerImageURL(*r.stickerWorkspaceID, *r.stickerID),
		}
	}
	var media *MessageMediaRecord
	if !deleted && r.mediaKind != nil {
		kind, ok := klipy.ParseKind(*r.mediaKind)
		width, okWidth := storedSide(r.mediaWidth)
		height, okHeight := storedSide(r.mediaHeight)
		if !ok || r.mediaURL == nil || !okWidth || !okHeight {
			return MessageRecord{}, corrupt("message media")
		}
		media = &MessageMediaRecord{Kind: kind, URL: *r.mediaURL, Width: width, Height: height, Title: str(r.mediaTitle)}
	}
	var bot *BotRecord
	if r.webhookID != nil {
		bot = &BotRecord{
			WebhookID:   *r.webhookID,
			Name:        str(r.botName),
			IconURL:     r.botIconURL,
			IconEmoji:   r.botIconEmoji,
			Interactive: bool(r.botInteractive),
		}
	}
	var blocks *[]MessageBlock
	if r.blocks != nil && !deleted {
		var list []MessageBlock
		if err := json.Unmarshal([]byte(*r.blocks), &list); err != nil {
			return MessageRecord{}, corrupt("message blocks")
		}
		if list == nil {
			list = []MessageBlock{}
		}
		blocks = &list
	}
	// A deleted call row shows as deleted, like any message (its thread replies keep it).
	var call *CallSummary
	if r.callID != nil && !deleted {
		call = &CallSummary{CallID: *r.callID, StartedAt: valueOr(r.callStartedAt), EndedAt: r.callEndedAt,
			ParticipantCount: valueOr(r.callPeople), Missed: valueOr(r.callMissed) == 1}
	}
	kind, err := parseMessageKind(r.kind)
	if err != nil {
		return MessageRecord{}, err
	}
	authorID, err := id.Parse(r.authorID)
	if err != nil {
		return MessageRecord{}, corrupt("id")
	}
	// The tokens in a forward's body are the original's: they mention nobody here.
	mentioned := []id.ID{}
	if forwarded == nil {
		mentioned = mentionedUserIDs(r.body)
	}
	message := MessageRecord{
		ID:             r.id,
		ConversationID: r.conversationID,
		ThreadRootID:   r.threadRootID,
		Kind:           kind,
		AuthorID:       authorID,
		Body:           r.body,
		Mentions:       MentionsRecord{UserIDs: mentioned, Channel: bool(r.mentionChannel), Here: bool(r.mentionHere)},
		CreatedAt:      timestamp.FromMillis(r.createdAt),
		EditedAt:       millisPtr(r.editedAt),
		Deleted:        deleted,
		Attachments:    []ChatFileRecord{},
		Reactions:      []ReactionRecord{},
		Pinned:         r.pinnedAt != nil,
		AlsoInChannel:  bool(r.alsoInChannel),
		Nonce:          r.nonce,
		ReplyCount:     r.replyCount,
		ReplyUserIDs:   replyUserIDs,
		LastReply:      lastReply,
		ReplyToID:      r.replyToID,
		ReplyTo:        replyTo,
		Forwarded:      forwarded,
		StickerID:      r.stickerID,
		Sticker:        sticker,
		Media:          media,
		Bot:            bot,
		Blocks:         blocks,
		Call:           call,
		lastReplyID:    r.lastReplyID,
	}
	if lastReply != nil {
		at := lastReply.CreatedAt
		message.LastReplyAt = &at
	}
	return message, nil
}

// queryMessages runs a query on messageSelect and hydrates its rows: two more queries for the whole list.
func (s *Store) queryMessages(ctx context.Context, q db.Querier, query string, args ...any) ([]MessageRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var messages []MessageRecord
	for rows.Next() {
		var row messageRow
		if err := rows.Scan(row.dest()...); err != nil {
			rows.Close()
			return nil, err
		}
		message, err := row.record()
		if err != nil {
			rows.Close()
			return nil, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return s.hydrate(ctx, q, messages)
}

// hydrate adds the reactions and files of messages.
func (s *Store) hydrate(ctx context.Context, q db.Querier, messages []MessageRecord) ([]MessageRecord, error) {
	if messages == nil {
		messages = []MessageRecord{}
	}
	if len(messages) == 0 {
		return messages, nil
	}
	ids := make([]id.ID, len(messages))
	index := make(map[id.ID]int, len(messages))
	for i, message := range messages {
		ids[i] = message.ID
		index[message.ID] = i
	}
	rows, err := q.QueryContext(ctx,
		"SELECT message_id, emoji, user_id FROM chat_reactions WHERE message_id "+s.inIDs(1)+
			" ORDER BY created_at, emoji, user_id", idList(ids))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			messageID, userID id.ID
			emoji             string
		)
		if err := rows.Scan(&messageID, &emoji, &userID); err != nil {
			rows.Close()
			return nil, err
		}
		i, ok := index[messageID]
		if !ok {
			continue
		}
		message := &messages[i]
		found := false
		for r := range message.Reactions {
			if message.Reactions[r].Emoji == emoji {
				message.Reactions[r].UserIDs = append(message.Reactions[r].UserIDs, userID)
				found = true
				break
			}
		}
		if !found {
			message.Reactions = append(message.Reactions, ReactionRecord{Emoji: emoji, UserIDs: []id.ID{userID}})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := loadFiles(ctx, s, q, messages); err != nil {
		return nil, err
	}
	return messages, nil
}

func (s *Store) loadMessage(ctx context.Context, q db.Querier, messageID id.ID) (*MessageRecord, error) {
	messages, err := s.queryMessages(ctx, q, messageSelect+" WHERE m.id = $1", messageID)
	if err != nil || len(messages) == 0 {
		return nil, err
	}
	return &messages[len(messages)-1], nil
}

// loadMessageAccess is a message together with the caller's access to its conversation.
func (s *Store) loadMessageAccess(ctx context.Context, q db.Querier, workspaceID, userID, messageID id.ID) (*accessInfo, *MessageRecord, error) {
	// The actor first, so an outsider learns nothing about message ids.
	if _, err := loadActor(ctx, q, workspaceID, userID); err != nil {
		return nil, nil, err
	}
	message, err := s.loadMessage(ctx, q, messageID)
	if err != nil {
		return nil, nil, err
	}
	if message == nil {
		return nil, nil, ErrNotFound
	}
	a, err := loadAccess(ctx, q, workspaceID, userID, message.ConversationID)
	if err != nil {
		return nil, nil, err
	}
	return a, message, nil
}

// threadMember is the caller's chat_thread_members row.
type threadMember struct {
	Following       bool
	LastReadReplyID *id.ID
	ReadReplyCount  int64
	MentionCount    int64
}

// state: replies after the cursor are unread whether the member follows the thread or not (the Unreads view
// shows both). Mentions count only while the member follows.
func (m *threadMember) state(root *MessageRecord) ThreadStateRecord {
	mentions := int64(0)
	if m.Following {
		mentions = m.MentionCount
	}
	return ThreadStateRecord{
		RootID:          root.ID,
		ConversationID:  root.ConversationID,
		Following:       m.Following,
		LastReadReplyID: m.LastReadReplyID,
		UnreadReplies:   max(root.ReplyCount-m.ReadReplyCount, 0),
		MentionCount:    mentions,
	}
}

func loadThreadMember(ctx context.Context, q db.Querier, rootID, userID id.ID) (*threadMember, error) {
	var (
		m         threadMember
		following db.Flag
	)
	err := q.QueryRowContext(ctx,
		"SELECT following, last_read_reply_id, read_reply_count, mention_count "+
			"FROM chat_thread_members WHERE root_id = $1 AND user_id = $2",
		rootID, userID).Scan(&following, &m.LastReadReplyID, &m.ReadReplyCount, &m.MentionCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.Following = bool(following)
	return &m, nil
}

// firstIDAt is the lowest message id of the millisecond millis: a UUIDv7 starts with its time.
func firstIDAt(millis int64) string {
	u := uint64(max(millis, 0))
	return fmt.Sprintf("%08x-%04x-0000-0000-000000000000", u>>16, u&0xffff)
}

// threadBaseline: for a member with no state in a thread, the replies after this id are unread: the later of
// the member's join and its threads_read_to.
func threadBaseline(joinedAt int64, threadsReadTo *string) string {
	joined := firstIDAt(joinedAt)
	if threadsReadTo != nil && *threadsReadTo > joined {
		return *threadsReadTo
	}
	return joined
}

// threadState is the member's state in a thread. Without a row it comes from the member's thread baseline:
// nil when nothing is unread there or the user is not a member of the conversation.
func threadState(ctx context.Context, q db.Querier, root *MessageRecord, userID id.ID) (*ThreadStateRecord, error) {
	m, err := loadThreadMember(ctx, q, root.ID, userID)
	if err != nil {
		return nil, err
	}
	if m != nil {
		state := m.state(root)
		return &state, nil
	}
	var (
		joinedAt      int64
		threadsReadTo *string
	)
	err = q.QueryRowContext(ctx,
		"SELECT joined_at, threads_read_to FROM chat_members WHERE conversation_id = $1 AND user_id = $2",
		root.ConversationID, userID).Scan(&joinedAt, &threadsReadTo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	baseline := threadBaseline(joinedAt, threadsReadTo)
	var (
		cursor *id.ID
		unread int64
	)
	if err := q.QueryRowContext(ctx,
		"SELECT (SELECT MAX(id) FROM chat_messages WHERE thread_root_id = $1 AND id <= $2) AS cursor, "+
			"(SELECT COUNT(*) FROM chat_messages WHERE thread_root_id = $1 AND id > $2 "+
			"AND author_id <> $3) AS unread",
		root.ID, baseline, userID).Scan(&cursor, &unread); err != nil {
		return nil, err
	}
	if unread == 0 {
		return nil, nil
	}
	return &ThreadStateRecord{
		RootID:          root.ID,
		ConversationID:  root.ConversationID,
		Following:       false,
		LastReadReplyID: cursor,
		UnreadReplies:   unread,
		MentionCount:    0,
	}, nil
}

// mentionedUserIDs is the users a body mentions with <@id>, in order, each once. Tokens that are not ids are
// text.
func mentionedUserIDs(body string) []id.ID {
	ids := []id.ID{}
	rest := body
	for {
		start := strings.Index(rest, "<@")
		if start < 0 {
			break
		}
		rest = rest[start+2:]
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			break
		}
		if parsed, err := id.Parse(rest[:end]); err == nil && !containsID(ids, parsed) {
			ids = append(ids, parsed)
		}
	}
	return ids
}

func containsID(ids []id.ID, target id.ID) bool {
	for _, value := range ids {
		if value == target {
			return true
		}
	}
	return false
}

func (s *Store) postgres() bool { return s.db.Backend() == db.Postgres }

// jsonValues is the elements of a JSON array of strings bound as parameter $n, as a table alias with one value
// column.
func (s *Store) jsonValues(n int, alias string) string {
	if s.postgres() {
		return fmt.Sprintf("jsonb_array_elements_text($%d::jsonb) AS %s(value)", n, alias)
	}
	return fmt.Sprintf("json_each($%d) AS %s", n, alias)
}

// inIDs is IN (…) over the ids of an idList bound as parameter $n.
func (s *Store) inIDs(n int) string {
	return "IN (SELECT value FROM " + s.jsonValues(n, "ids") + ")"
}

// idList is a JSON array of ids, for inIDs.
func idList(ids []id.ID) string {
	texts := make([]string, len(ids))
	for i, value := range ids {
		texts[i] = value.String()
	}
	raw, _ := json.Marshal(texts)
	return string(raw)
}
