package chat

// conversations.go: channels, direct messages, their members, and the
// shared categories of the channel list.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	nameMaxChars  = 80
	topicMaxChars = 250
	// maxDmMembers is the members of one group DM, with the caller.
	maxDmMembers = 9
	// maxAddedMembers is the members that one call may add to a channel.
	maxAddedMembers = 200
)

type ChannelCreate struct {
	Name       string
	Topic      string
	CategoryID *id.ID
	// KindPublic or KindPrivate.
	Kind ConversationKind
	// Members besides the caller.
	MemberIDs []id.ID
}

type ChannelUpdate struct {
	Name  *string
	Topic *string
	// CategorySet false: unchanged. CategoryID nil: no category.
	CategorySet bool
	CategoryID  *id.ID
	Kind        *ConversationKind
}

// sortedUnique is sort_unstable + dedup of ids.
func sortedUnique(ids []id.ID) []id.ID {
	out := slices.Clone(ids)
	slices.SortFunc(out, compareIDs)
	return slices.Compact(out)
}

func compareIDs(a, b id.ID) int {
	x, y := a.Bytes(), b.Bytes()
	return strings.Compare(string(x[:]), string(y[:]))
}

// ListConversations is the conversations the caller can see: the ones it is in, and every public channel (to
// browse and join) unless the caller is a guest. Archived ones are left out.
func (s *Store) ListConversations(ctx context.Context, workspaceID, actorID id.ID) ([]ConversationRecord, error) {
	visible := "c.workspace_id = $1 AND c.archived_at IS NULL " +
		"AND (" + publicFor("$2") + " OR EXISTS (SELECT 1 FROM chat_members " +
		"WHERE chat_members.conversation_id = c.id AND chat_members.user_id = $2)) AND " + reachableDm
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	members := map[id.ID][]id.ID{}
	rows, err := tx.QueryContext(ctx,
		"SELECT cm.conversation_id, cm.user_id FROM chat_members cm "+
			"JOIN chat_conversations c ON c.id = cm.conversation_id WHERE "+visible+
			" ORDER BY cm.joined_at, cm.user_id", workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var conversationID, userID id.ID
		if err := rows.Scan(&conversationID, &userID); err != nil {
			rows.Close()
			return nil, err
		}
		members[conversationID] = append(members[conversationID], userID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx,
		"SELECT "+conversationColumns+" FROM chat_conversations c WHERE "+visible+" ORDER BY c.created_at, c.id",
		workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []ConversationRecord{}
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, conversationRecord(c, members[c.ID]))
	}
	return list, rows.Err()
}

// ReadableConversations is the conversations the caller can read now, archived ones too: the checks of
// loadAccess for every conversation of the workspace.
func (s *Store) ReadableConversations(ctx context.Context, workspaceID, actorID id.ID) (map[id.ID]struct{}, error) {
	ids, err := scanIDs(ctx, s.db.Pool(),
		"SELECT c.id FROM chat_conversations c WHERE c.workspace_id = $1 "+
			"AND ("+publicFor("$2")+" OR EXISTS (SELECT 1 FROM chat_members "+
			"WHERE chat_members.conversation_id = c.id AND chat_members.user_id = $2)) AND "+reachableDm,
		workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	set := make(map[id.ID]struct{}, len(ids))
	for _, value := range ids {
		set[value] = struct{}{}
	}
	return set, nil
}

// ListCategories is the workspace's categories. A guest sees none: its channels show without a category.
func (s *Store) ListCategories(ctx context.Context, workspaceID, actorID id.ID) ([]CategoryRecord, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	actor, err := loadActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor.IsGuest() {
		return []CategoryRecord{}, nil
	}
	return categories(ctx, tx, workspaceID)
}

// CreateChannel: every member may make a channel. The caller is its first member; a public channel gets every
// workspace member.
func (s *Store) CreateChannel(ctx context.Context, workspaceID, actorID id.ID, input ChannelCreate) (*Written[ConversationRecord], error) {
	if input.Kind == KindDm {
		return nil, invalid("kind")
	}
	name, err := cleanName(input.Name)
	if err != nil {
		return nil, err
	}
	topic, err := cleanTopic(input.Topic)
	if err != nil {
		return nil, err
	}
	members := sortedUnique(append([]id.ID{actorID}, input.MemberIDs...))
	if len(members) > maxAddedMembers {
		return nil, invalid("member_ids")
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	actor, err := loadActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor.IsGuest() {
		return nil, forbidden("Guests cannot create channels.")
	}
	if err := requireFreeName(ctx, tx, workspaceID, name, nil); err != nil {
		return nil, err
	}
	if err := requireCategory(ctx, tx, workspaceID, input.CategoryID); err != nil {
		return nil, err
	}
	if err := s.requireWorkspaceMembers(ctx, tx, workspaceID, members); err != nil {
		return nil, err
	}
	// Every workspace member is in a public channel, like the default one; guests never are.
	if input.Kind == KindPublic {
		guests, err := s.guestIDs(ctx, tx, workspaceID, members)
		if err != nil {
			return nil, err
		}
		if len(guests) > 0 {
			return nil, forbidden(guestsOnlyPrivate)
		}
		if members, err = workspaceMemberIDs(ctx, tx, workspaceID); err != nil {
			return nil, err
		}
	}
	conversationID := id.New()
	position, err := nextPosition(ctx, tx, workspaceID, input.CategoryID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_conversations (id, workspace_id, kind, name, topic, category_id, position, "+
			"created_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		conversationID, workspaceID, string(input.Kind), name, topic, input.CategoryID, position, actorID, now, now,
	); err != nil {
		return nil, err
	}
	if err := s.addMembers(ctx, tx, conversationID, members, NotifyMentions, now); err != nil {
		return nil, err
	}
	e, err := createdEvents(ctx, tx, workspaceID, conversationID, members)
	if err != nil {
		return nil, err
	}
	record, err := currentConversationRecord(ctx, tx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, record)
}

// UpdateChannel: the channel's creator and chat managers change its name, topic, category and kind.
func (s *Store) UpdateChannel(ctx context.Context, workspaceID, actorID, conversationID id.ID, update ChannelUpdate) (*Written[ConversationRecord], error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if err := a.requireManage(); err != nil {
		return nil, err
	}
	current := a.conversation
	kind := current.Kind
	if update.Kind != nil {
		kind = *update.Kind
	}
	if kind == KindDm {
		return nil, invalid("kind")
	}
	if current.IsDefault && kind != KindPublic {
		return nil, forbidden("The default channel cannot be private.")
	}
	name := current.Name
	if update.Name != nil {
		if name, err = cleanName(*update.Name); err != nil {
			return nil, err
		}
		if err := requireFreeName(ctx, tx, workspaceID, name, &conversationID); err != nil {
			return nil, err
		}
	}
	topic := current.Topic
	if update.Topic != nil {
		if topic, err = cleanTopic(*update.Topic); err != nil {
			return nil, err
		}
	}
	categoryID := current.CategoryID
	if update.CategorySet {
		categoryID = update.CategoryID
	}
	// A channel that changes category goes to the end of the new one.
	position := current.Position
	if !sameID(categoryID, current.CategoryID) {
		if err := requireCategory(ctx, tx, workspaceID, categoryID); err != nil {
			return nil, err
		}
		if position, err = nextPosition(ctx, tx, workspaceID, categoryID); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_conversations SET name = $1, topic = $2, kind = $3, category_id = $4, position = $5, "+
			"updated_at = $6 WHERE id = $7",
		name, topic, string(kind), categoryID, position, now, conversationID); err != nil {
		return nil, err
	}
	// A channel that becomes public gets every workspace member, with everything read.
	var added []id.ID
	if current.Kind == KindPrivate && kind == KindPublic {
		currentMembers, err := memberIDs(ctx, tx, conversationID)
		if err != nil {
			return nil, err
		}
		guests, err := s.guestIDs(ctx, tx, workspaceID, currentMembers)
		if err != nil {
			return nil, err
		}
		if len(guests) > 0 {
			return nil, forbidden("This channel has guests. Remove them before you make it public.")
		}
		everyone, err := workspaceMemberIDs(ctx, tx, workspaceID)
		if err != nil {
			return nil, err
		}
		for _, userID := range everyone {
			if !containsID(currentMembers, userID) {
				added = append(added, userID)
			}
		}
		if err := s.addMembers(ctx, tx, conversationID, added, NotifyMentions, now); err != nil {
			return nil, err
		}
	}
	e, record, err := changed(ctx, tx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	for _, userID := range added {
		if _, err := emitState(ctx, tx, workspaceID, conversationID, userID, e); err != nil {
			return nil, err
		}
	}
	if current.Kind == KindPublic && kind == KindPrivate {
		// The channel is gone for everyone who is not in it.
		e.outsiders(conversationID, ConversationRemoved{ConversationID: conversationID})
	}
	return finish(ctx, tx, e, record)
}

func sameID(a, b *id.ID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ArchiveChannel: an archived channel is read-only and leaves the channel list.
func (s *Store) ArchiveChannel(ctx context.Context, workspaceID, actorID, conversationID id.ID) (*Written[ConversationRecord], error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if err := a.requireManage(); err != nil {
		return nil, err
	}
	if a.conversation.IsDefault {
		return nil, forbidden("The default channel cannot be archived.")
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_conversations SET archived_at = COALESCE(archived_at, $1), updated_at = $2 WHERE id = $3",
		now, now, conversationID); err != nil {
		return nil, err
	}
	e, record, err := changed(ctx, tx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, record)
}

// JoinChannel: every workspace member may join a public channel.
func (s *Store) JoinChannel(ctx context.Context, workspaceID, actorID, conversationID id.ID) (*Written[ConversationRecord], error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if a.member != nil {
		record, err := currentConversationRecord(ctx, tx, workspaceID, conversationID)
		if err != nil {
			return nil, err
		}
		return writtenOnly(&events{}, record), nil
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	if err := s.addMembers(ctx, tx, conversationID, []id.ID{actorID}, NotifyMentions, now); err != nil {
		return nil, err
	}
	row, err := s.addSystemRow(ctx, tx, conversationID, KindJoin, actorID, now)
	if err != nil {
		return nil, err
	}
	e, record, err := changed(ctx, tx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	e.conversation(conversationID, MessageCreated{Message: *row})
	if _, err := emitState(ctx, tx, workspaceID, conversationID, actorID, e); err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, record)
}

// LeaveChannel: nobody leaves a public channel (every workspace member is in it) or a DM.
func (s *Store) LeaveChannel(ctx context.Context, workspaceID, actorID, conversationID id.ID) (*Written[struct{}], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	if err := requireLeavable(a); err != nil {
		return nil, err
	}
	e, err := s.removeFrom(ctx, tx, a, actorID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, struct{}{})
}

// AddChannelMembers: members of a public channel add people to it; for a private channel only its creator and
// chat managers do.
func (s *Store) AddChannelMembers(ctx context.Context, workspaceID, actorID, conversationID id.ID, userIDs []id.ID) (*Written[ConversationRecord], error) {
	userIDs = sortedUnique(userIDs)
	if len(userIDs) > maxAddedMembers {
		return nil, invalid("user_ids")
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	switch a.conversation.Kind {
	case KindDm:
		return nil, forbidden("Start a new message to talk to more people.")
	case KindPrivate:
		if err := a.requireManage(); err != nil {
			return nil, err
		}
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	if err := s.requireWorkspaceMembers(ctx, tx, workspaceID, userIDs); err != nil {
		return nil, err
	}
	if a.conversation.Kind == KindPublic {
		guests, err := s.guestIDs(ctx, tx, workspaceID, userIDs)
		if err != nil {
			return nil, err
		}
		if len(guests) > 0 {
			return nil, forbidden(guestsOnlyPrivate)
		}
	}
	current, err := memberIDs(ctx, tx, conversationID)
	if err != nil {
		return nil, err
	}
	var added []id.ID
	for _, userID := range userIDs {
		if !containsID(current, userID) {
			added = append(added, userID)
		}
	}
	if err := s.addMembers(ctx, tx, conversationID, added, NotifyMentions, now); err != nil {
		return nil, err
	}
	rows := make([]MessageRecord, 0, len(added))
	for _, userID := range added {
		row, err := s.addSystemRow(ctx, tx, conversationID, KindJoin, userID, now)
		if err != nil {
			return nil, err
		}
		rows = append(rows, *row)
	}
	e, record, err := changed(ctx, tx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		e.conversation(conversationID, MessageCreated{Message: row})
	}
	for _, userID := range added {
		if _, err := emitState(ctx, tx, workspaceID, conversationID, userID, e); err != nil {
			return nil, err
		}
	}
	return finish(ctx, tx, e, record)
}

// RemoveChannelMember: the channel's creator and chat managers remove a member of a private channel.
func (s *Store) RemoveChannelMember(ctx context.Context, workspaceID, actorID, conversationID, userID id.ID) (*Written[ConversationRecord], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if err := a.requireManage(); err != nil {
		return nil, err
	}
	if err := requireLeavable(a); err != nil {
		return nil, err
	}
	m, err := loadMember(ctx, tx, conversationID, userID)
	if err != nil {
		return nil, err
	}
	e := &events{}
	if m != nil {
		if e, err = s.removeFrom(ctx, tx, a, userID); err != nil {
			return nil, err
		}
	}
	record, err := currentConversationRecord(ctx, tx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, record)
}

// OpenDm is the DM of exactly these members and the caller. One set of people has one DM.
func (s *Store) OpenDm(ctx context.Context, workspaceID, actorID id.ID, userIDs []id.ID) (*Written[ConversationRecord], error) {
	members := sortedUnique(append(slices.Clone(userIDs), actorID))
	if len(members) > maxDmMembers {
		return nil, invalid("user_ids")
	}
	keys := make([]string, len(members))
	for i, member := range members {
		keys[i] = member.String()
	}
	dmKey := strings.Join(keys, ",")
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if err := s.requireGuestsShareAChannel(ctx, tx, workspaceID, members); err != nil {
		return nil, err
	}
	var others []id.ID
	for _, member := range members {
		if member != actorID {
			others = append(others, member)
		}
	}
	if err := requireNotBlockedBy(ctx, s, tx, actorID, others); err != nil {
		return nil, err
	}
	return s.openDmKey(ctx, tx, workspaceID, actorID, members, dmKey, now)
}

// openDmKey opens the DM of members with dmKey in tx: the existing one (with its members put back) or a new one.
func (s *Store) openDmKey(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, members []id.ID, dmKey string,
	now timestamp.Millis) (*Written[ConversationRecord], error) {
	var existing id.ID
	err := tx.QueryRowContext(ctx, "SELECT id FROM chat_conversations WHERE workspace_id = $1 AND dm_key = $2",
		workspaceID, dmKey).Scan(&existing)
	switch {
	case err == nil:
		// A member who left the workspace and came back lost the row; put it back.
		var present int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM chat_members WHERE conversation_id = $1",
			existing).Scan(&present); err != nil {
			return nil, err
		}
		complete := present == int64(len(members))
		if !complete {
			if err := s.requireWorkspaceMembers(ctx, tx, workspaceID, members); err != nil {
				if !errors.Is(err, ErrNotFound) {
					return nil, err
				}
				complete = true
			}
		}
		if complete {
			record, err := currentConversationRecord(ctx, tx, workspaceID, existing)
			if err != nil {
				return nil, err
			}
			return writtenOnly(&events{}, record), nil
		}
		if err := s.addMembers(ctx, tx, existing, members, NotifyAll, now); err != nil {
			return nil, err
		}
		e, err := createdEvents(ctx, tx, workspaceID, existing, members)
		if err != nil {
			return nil, err
		}
		record, err := currentConversationRecord(ctx, tx, workspaceID, existing)
		if err != nil {
			return nil, err
		}
		return finish(ctx, tx, e, record)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	if err := s.requireWorkspaceMembers(ctx, tx, workspaceID, members); err != nil {
		return nil, err
	}
	conversationID := id.New()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_conversations (id, workspace_id, kind, dm_key, created_by, created_at, updated_at) "+
			"VALUES ($1, $2, 'dm', $3, $4, $5, $6)",
		conversationID, workspaceID, dmKey, actorID, now, now); err != nil {
		return nil, err
	}
	if err := s.addMembers(ctx, tx, conversationID, members, NotifyAll, now); err != nil {
		return nil, err
	}
	e, err := createdEvents(ctx, tx, workspaceID, conversationID, members)
	if err != nil {
		return nil, err
	}
	record, err := currentConversationRecord(ctx, tx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, record)
}

// orbitDmPrefix starts the dm_key of a member's DM with the Orbit assistant: "orbit:<member id>".
const orbitDmPrefix = "orbit:"

// OpenOrbitDm opens the member's DM with the Orbit assistant: a DM with the member alone, apart from their notes.
// Each message there asks the assistant (AssistantAsked).
func (s *Store) OpenOrbitDm(ctx context.Context, workspaceID, actorID id.ID) (*Written[ConversationRecord], error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	return s.openDmKey(ctx, tx, workspaceID, actorID, []id.ID{actorID}, orbitDmPrefix+actorID.String(), now)
}

func (s *Store) CreateCategory(ctx context.Context, workspaceID, actorID id.ID, name string) (*Written[CategoryRecord], error) {
	name, err := cleanCategoryName(name)
	if err != nil {
		return nil, err
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	categoryID := id.New()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_categories (id, workspace_id, name, position, created_at, updated_at) "+
			"SELECT $1, $2, $3, COALESCE(MAX(position) + 1, 0), $4, $5 FROM chat_categories WHERE workspace_id = $6",
		categoryID, workspaceID, name, now, now, workspaceID); err != nil {
		return nil, err
	}
	e, category, err := categoryChanged(ctx, tx, workspaceID, categoryID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, category)
}

func (s *Store) RenameCategory(ctx context.Context, workspaceID, actorID, categoryID id.ID, name string) (*Written[CategoryRecord], error) {
	name, err := cleanCategoryName(name)
	if err != nil {
		return nil, err
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_categories SET name = $1, updated_at = $2 WHERE id = $3 AND workspace_id = $4",
		name, now, categoryID, workspaceID); err != nil {
		return nil, err
	}
	e, category, err := categoryChanged(ctx, tx, workspaceID, categoryID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, category)
}

// DeleteCategory: the category's channels move to the end of the channels without a category.
func (s *Store) DeleteCategory(ctx context.Context, workspaceID, actorID, categoryID id.ID) (*Written[struct{}], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if err := requireCategory(ctx, tx, workspaceID, &categoryID); err != nil {
		return nil, err
	}
	type channel struct {
		id       id.ID
		archived bool
	}
	var channels []channel
	rows, err := tx.QueryContext(ctx,
		"SELECT id, archived_at FROM chat_conversations WHERE workspace_id = $1 AND category_id = $2 "+
			"ORDER BY position, id", workspaceID, categoryID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			c          channel
			archivedAt *int64
		)
		if err := rows.Scan(&c.id, &archivedAt); err != nil {
			rows.Close()
			return nil, err
		}
		c.archived = archivedAt != nil
		channels = append(channels, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	position, err := nextPosition(ctx, tx, workspaceID, nil)
	if err != nil {
		return nil, err
	}
	e := &events{}
	for _, c := range channels {
		if _, err := tx.ExecContext(ctx,
			"UPDATE chat_conversations SET category_id = NULL, position = $1 WHERE id = $2", position, c.id); err != nil {
			return nil, err
		}
		position++
		// An archived channel is in nobody's list; an event would put it back.
		if !c.archived {
			record, err := currentConversationRecord(ctx, tx, workspaceID, c.id)
			if err != nil {
				return nil, err
			}
			e.conversation(c.id, ConversationChanged{Conversation: record})
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM chat_categories WHERE id = $1 AND workspace_id = $2",
		categoryID, workspaceID); err != nil {
		return nil, err
	}
	list, err := categories(ctx, tx, workspaceID)
	if err != nil {
		return nil, err
	}
	e.workspace(CategoriesChanged{Categories: list})
	return finish(ctx, tx, e, struct{}{})
}

// PlaceCategory puts a category before the category beforeID, or at the end. The categories get new positions
// in order.
func (s *Store) PlaceCategory(ctx context.Context, workspaceID, actorID, categoryID id.ID, beforeID *id.ID) (*Written[struct{}], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	if err := requireCategory(ctx, tx, workspaceID, &categoryID); err != nil {
		return nil, err
	}
	if beforeID != nil && *beforeID == categoryID {
		return writtenOnly(&events{}, struct{}{}), nil
	}
	order, err := scanIDs(ctx, tx,
		"SELECT id FROM chat_categories WHERE workspace_id = $1 AND id <> $2 ORDER BY position, id",
		workspaceID, categoryID)
	if err != nil {
		return nil, err
	}
	// A beforeID that is not a category (the list of the caller was old) means the end.
	at := len(order)
	if beforeID != nil {
		if i := slices.Index(order, *beforeID); i >= 0 {
			at = i
		}
	}
	order = slices.Insert(order, at, categoryID)
	for position, categoryID := range order {
		if _, err := tx.ExecContext(ctx, "UPDATE chat_categories SET position = $1 WHERE id = $2",
			int64(position), categoryID); err != nil {
			return nil, err
		}
	}
	list, err := categories(ctx, tx, workspaceID)
	if err != nil {
		return nil, err
	}
	e := &events{}
	e.workspace(CategoriesChanged{Categories: list})
	return finish(ctx, tx, e, struct{}{})
}

// PlaceChannel puts a channel into a category (nil: the channels without one), before the channel beforeID or
// at the end. The channels of that category get new positions in order.
func (s *Store) PlaceChannel(ctx context.Context, workspaceID, actorID, conversationID id.ID, categoryID, beforeID *id.ID) (*Written[struct{}], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	a, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID)
	if err != nil {
		return nil, err
	}
	if a.conversation.Kind == KindDm {
		return nil, ErrNotFound
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	if err := requireCategory(ctx, tx, workspaceID, categoryID); err != nil {
		return nil, err
	}
	if beforeID != nil && *beforeID == conversationID {
		return writtenOnly(&events{}, struct{}{}), nil
	}
	type sibling struct {
		id       id.ID
		position int64
	}
	var order []sibling
	rows, err := tx.QueryContext(ctx,
		"SELECT id, position FROM chat_conversations WHERE workspace_id = $1 AND kind <> 'dm' "+
			"AND archived_at IS NULL AND category_id IS NOT DISTINCT FROM $2 AND id <> $3 ORDER BY position, id",
		workspaceID, categoryID, conversationID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var sib sibling
		if err := rows.Scan(&sib.id, &sib.position); err != nil {
			rows.Close()
			return nil, err
		}
		order = append(order, sib)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	// A beforeID that is not in the category (the list of the caller was old) means the end.
	at := len(order)
	if beforeID != nil {
		if i := slices.IndexFunc(order, func(sib sibling) bool { return sib.id == *beforeID }); i >= 0 {
			at = i
		}
	}
	order = slices.Insert(order, at, sibling{conversationID, -1})
	e := &events{}
	for position, sib := range order {
		if sib.position == int64(position) {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE chat_conversations SET position = $1, category_id = CASE WHEN id = $2 THEN $3 ELSE category_id END WHERE id = $4",
			int64(position), conversationID, categoryID, sib.id); err != nil {
			return nil, err
		}
		record, err := currentConversationRecord(ctx, tx, workspaceID, sib.id)
		if err != nil {
			return nil, err
		}
		e.conversation(sib.id, ConversationChanged{Conversation: record})
	}
	return finish(ctx, tx, e, struct{}{})
}

// cleanName: trimmed, lower case, - for runs of white space, at most 80 characters.
func cleanName(name string) (string, error) {
	cleaned := takeChars(strings.Join(strings.Fields(rustToLower(name)), "-"), nameMaxChars)
	if cleaned == "" {
		return "", invalid("name")
	}
	return cleaned, nil
}

// rustToLower is strings.ToLower with the Unicode rule for a final sigma (Σ at the end of a word
// becomes ς).
func rustToLower(s string) string {
	if !strings.ContainsAny(s, "Σİ") {
		return strings.ToLower(s)
	}
	runes := []rune(s)
	var out strings.Builder
	for i, r := range runes {
		if r == 'Σ' && finalSigma(runes, i) {
			out.WriteRune('ς')
			continue
		}
		if r == 'İ' {
			out.WriteString("i\u0307")
			continue
		}
		out.WriteString(strings.ToLower(string(r)))
	}
	return out.String()
}

// finalSigma is Unicode's Final_Sigma condition, as the lowercase rule checks it: a cased letter before (case
// ignorable ones skipped), and none after.
func finalSigma(runes []rune, i int) bool {
	before := false
	for j := i - 1; j >= 0; j-- {
		if isCaseIgnorable(runes[j]) {
			continue
		}
		before = isCased(runes[j])
		break
	}
	if !before {
		return false
	}
	for j := i + 1; j < len(runes); j++ {
		if isCaseIgnorable(runes[j]) {
			continue
		}
		return !isCased(runes[j])
	}
	return true
}

func isCased(r rune) bool {
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) ||
		unicode.Is(unicode.Other_Lowercase, r) || unicode.Is(unicode.Other_Uppercase, r)
}

func isCaseIgnorable(r rune) bool {
	switch r {
	case '\'', '.', ':', '^', '`', 0x00B7, 0x0387, 0x055F, 0x05F4, 0x2018, 0x2019, 0x2024, 0x2027, 0xFE13,
		0xFE52, 0xFE55, 0xFF07, 0xFF0E, 0xFF1A:
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}

func cleanTopic(topic string) (string, error) {
	topic = strings.TrimSpace(topic)
	if utf8.RuneCountInString(topic) > topicMaxChars {
		return "", invalid("topic")
	}
	return topic, nil
}

func cleanCategoryName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > nameMaxChars {
		return "", invalid("name")
	}
	return name, nil
}

func requireManager(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) error {
	actor, err := loadActor(ctx, q, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !actor.Can(policy.ChatManage) {
		return forbidden("Only workspace owners and admins can change categories and the channel order.")
	}
	return nil
}

func requireLeavable(a *accessInfo) error {
	switch {
	case a.conversation.IsDefault:
		return forbidden("Nobody can leave the default channel.")
	case a.conversation.Kind == KindDm:
		return forbidden("A direct message cannot be left.")
	case a.conversation.Kind == KindPublic:
		return forbidden("Every workspace member is in a public channel; only a private channel can be left.")
	}
	return nil
}

// requireFreeName: two live channels of a workspace cannot share a name.
func requireFreeName(ctx context.Context, q db.Querier, workspaceID id.ID, name string, except *id.ID) error {
	var taken id.ID
	err := q.QueryRowContext(ctx,
		"SELECT id FROM chat_conversations WHERE workspace_id = $1 AND name = $2 AND kind <> 'dm' "+
			"AND archived_at IS NULL", workspaceID, name).Scan(&taken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if except != nil && *except == taken {
		return nil
	}
	return conflict("A channel with this name already exists.")
}

func requireCategory(ctx context.Context, q db.Querier, workspaceID id.ID, categoryID *id.ID) error {
	if categoryID == nil {
		return nil
	}
	var exists db.Flag
	if err := q.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM chat_categories WHERE id = $1 AND workspace_id = $2)",
		*categoryID, workspaceID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return nil
}

const guestsOnlyPrivate = "Guests can only be in private channels."

// MaxGuestChannels is how many channels one guest invitation may name.
const MaxGuestChannels = 50

// RequireGuestChannels checks the channels of a guest invitation: open private channels of the workspace that
// actor manages (see accessInfo.requireManage) and is a member of. conversationIDs has no duplicates.
func RequireGuestChannels(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, conversationIDs []id.ID) error {
	if len(conversationIDs) == 0 || len(conversationIDs) > MaxGuestChannels {
		return invalid("conversation_ids")
	}
	for _, conversationID := range conversationIDs {
		var createdBy id.ID
		err := q.QueryRowContext(ctx,
			"SELECT created_by FROM chat_conversations WHERE id = $1 AND workspace_id = $2 "+
				"AND kind = 'private' AND archived_at IS NULL", conversationID, workspaceID).Scan(&createdBy)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("conversation_ids")
		}
		if err != nil {
			return err
		}
		if !actor.CanManageChatChannel(createdBy) {
			return forbidden("Only the channel's creator and workspace owners and admins can do this.")
		}
		// As for adding a member: only a member of the channel brings people into it.
		m, err := loadMember(ctx, q, conversationID, actor.UserID)
		if err != nil {
			return err
		}
		if m == nil {
			return forbidden("Join the channel first.")
		}
	}
	return nil
}

// JoinInvitedChannels puts a guest who accepted its invitation into the invitation's channels that are still
// private and open, with a join row in each, as adding a member does. Returns the events of that, for the live
// socket once the caller commits.
func (s *Store) JoinInvitedChannels(ctx context.Context, q db.Querier, workspaceID, invitationID, userID id.ID, now timestamp.Millis) ([]Emitted, error) {
	channels, err := scanIDs(ctx, q,
		"SELECT c.id FROM workspace_invitation_conversations i "+
			"JOIN chat_conversations c ON c.id = i.conversation_id "+
			"WHERE i.invitation_id = $1 AND c.kind = 'private' AND c.archived_at IS NULL "+
			"ORDER BY c.id", invitationID)
	if err != nil {
		return nil, err
	}
	if len(channels) == 0 {
		// Every channel of a guest invitation was archived, made public or deleted after it was sent: the guest
		// would have nothing to see.
		var guest db.Flag
		if err := q.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM workspace_invitations WHERE id = $1 AND role = 'guest')",
			invitationID).Scan(&guest); err != nil {
			return nil, err
		}
		if guest {
			return nil, conflict("The invitation has no open channel left.")
		}
	}
	e := &events{}
	for _, channel := range channels {
		if err := s.addMembers(ctx, q, channel, []id.ID{userID}, NotifyMentions, now); err != nil {
			return nil, err
		}
		row, err := s.addSystemRow(ctx, q, channel, KindJoin, userID, now)
		if err != nil {
			return nil, err
		}
		record, err := currentConversationRecord(ctx, q, workspaceID, channel)
		if err != nil {
			return nil, err
		}
		e.conversation(channel, ConversationChanged{Conversation: record})
		e.conversation(channel, MessageCreated{Message: *row})
		if _, err := emitState(ctx, q, workspaceID, channel, userID, e); err != nil {
			return nil, err
		}
	}
	return resolve(ctx, q, e.list)
}

// requireGuestsShareAChannel: a guest only reaches the people of its channels: in a DM, every guest must share
// an open channel with every other member. Otherwise the DM does not exist for the caller.
func (s *Store) requireGuestsShareAChannel(ctx context.Context, q db.Querier, workspaceID id.ID, members []id.ID) error {
	guests, err := s.guestIDs(ctx, q, workspaceID, members)
	if err != nil {
		return err
	}
	for _, guest := range guests {
		for _, other := range members {
			if other == guest {
				continue
			}
			var shared db.Flag
			if err := q.QueryRowContext(ctx,
				"SELECT EXISTS(SELECT 1 FROM chat_members own JOIN chat_members theirs "+
					"ON theirs.conversation_id = own.conversation_id "+
					"JOIN chat_conversations c ON c.id = own.conversation_id "+
					"WHERE own.user_id = $1 AND theirs.user_id = $2 AND c.workspace_id = $3 "+
					"AND c.kind <> 'dm' AND c.archived_at IS NULL)",
				guest, other, workspaceID).Scan(&shared); err != nil {
				return err
			}
			if !shared {
				return ErrNotFound
			}
		}
	}
	return nil
}

// requireWorkspaceMembers: every id must be a member of the workspace. userIDs has no duplicates.
func (s *Store) requireWorkspaceMembers(ctx context.Context, q db.Querier, workspaceID id.ID, userIDs []id.ID) error {
	var found int64
	if err := q.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM memberships WHERE workspace_id = $1 AND user_id "+s.inIDs(2),
		workspaceID, idList(userIDs)).Scan(&found); err != nil {
		return err
	}
	if found != int64(len(userIDs)) {
		return ErrNotFound
	}
	return nil
}

// nextPosition is the position after the last channel of a category (or of the channels without one).
func nextPosition(ctx context.Context, q db.Querier, workspaceID id.ID, categoryID *id.ID) (int64, error) {
	var position int64
	err := q.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(position) + 1, 0) FROM chat_conversations "+
			"WHERE workspace_id = $1 AND kind <> 'dm' AND category_id IS NOT DISTINCT FROM $2",
		workspaceID, categoryID).Scan(&position)
	return position, err
}

// addMembers adds members who start with everything read. Members that are in already stay as they are.
func (s *Store) addMembers(ctx context.Context, q db.Querier, conversationID id.ID, userIDs []id.ID, notify NotifyLevel, now timestamp.Millis) error {
	if len(userIDs) == 0 {
		return nil
	}
	_, err := q.ExecContext(ctx,
		"INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, "+
			"last_read_message_id, read_count, joined_at) "+
			"SELECT c.id, users.value, c.workspace_id, $1, "+
			"(SELECT id FROM chat_messages WHERE conversation_id = c.id ORDER BY id DESC LIMIT 1), "+
			"c.message_count, $2 "+
			"FROM chat_conversations c, "+s.jsonValues(3, "users")+" WHERE c.id = $4 "+
			"ON CONFLICT (conversation_id, user_id) DO NOTHING",
		string(notify), now, idList(userIDs), conversationID)
	return err
}

// createdEvents is the events of a new conversation: the conversation, and each member's state in it.
func createdEvents(ctx context.Context, q db.Querier, workspaceID, conversationID id.ID, members []id.ID) (*events, error) {
	e, _, err := changed(ctx, q, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	for _, userID := range members {
		if _, err := emitState(ctx, q, workspaceID, conversationID, userID, e); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// changed is the conversation as it is now, as an event for everyone who can read it.
func changed(ctx context.Context, q db.Querier, workspaceID, conversationID id.ID) (*events, ConversationRecord, error) {
	record, err := currentConversationRecord(ctx, q, workspaceID, conversationID)
	if err != nil {
		return nil, ConversationRecord{}, err
	}
	e := &events{}
	e.conversation(conversationID, ConversationChanged{Conversation: record})
	return e, record, nil
}

// removeFrom takes userID out of a channel, with a leave row. A private channel is gone for that member, so its
// thread states go too.
func (s *Store) removeFrom(ctx context.Context, q db.Querier, a *accessInfo, userID id.ID) (*events, error) {
	c := a.conversation
	row, err := s.addSystemRow(ctx, q, c.ID, KindLeave, userID, timestamp.Now())
	if err != nil {
		return nil, err
	}
	if _, err := q.ExecContext(ctx, "DELETE FROM chat_members WHERE conversation_id = $1 AND user_id = $2",
		c.ID, userID); err != nil {
		return nil, err
	}
	e, _, err := changed(ctx, q, c.WorkspaceID, c.ID)
	if err != nil {
		return nil, err
	}
	e.conversation(c.ID, MessageCreated{Message: *row})
	if c.Kind != KindPublic {
		if _, err := q.ExecContext(ctx,
			"DELETE FROM chat_thread_members WHERE conversation_id = $1 AND user_id = $2", c.ID, userID); err != nil {
			return nil, err
		}
		e.user(userID, ConversationRemoved{ConversationID: c.ID})
	}
	return e, nil
}

func categories(ctx context.Context, q db.Querier, workspaceID id.ID) ([]CategoryRecord, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT id, name, position FROM chat_categories WHERE workspace_id = $1 ORDER BY position, id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []CategoryRecord{}
	for rows.Next() {
		var category CategoryRecord
		if err := rows.Scan(&category.ID, &category.Name, &category.Position); err != nil {
			return nil, err
		}
		list = append(list, category)
	}
	return list, rows.Err()
}

// categoryChanged is the category list as an event for the workspace, and the category that changed.
func categoryChanged(ctx context.Context, q db.Querier, workspaceID, categoryID id.ID) (*events, CategoryRecord, error) {
	list, err := categories(ctx, q, workspaceID)
	if err != nil {
		return nil, CategoryRecord{}, err
	}
	i := slices.IndexFunc(list, func(category CategoryRecord) bool { return category.ID == categoryID })
	if i < 0 {
		return nil, CategoryRecord{}, ErrNotFound
	}
	e := &events{}
	e.workspace(CategoriesChanged{Categories: list})
	return e, list[i], nil
}
