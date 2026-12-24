package orbitimport

// The chat side of an import. Public channels (full import only) are matched by name, else
// created; private channels are created with the members matched by email and the importer; a DM becomes a real
// DM when every participant is here (the importer among them), else a private channel named after the people.
// Messages are history: they are written directly, in order, with their replies, reactions and files, and nothing
// fires on them (no notification, mention row, push, bot, webhook or live event). The imported history never shows
// as unread: a member who had read everything stays at the end, and a member with unread messages keeps exactly
// those (see refreshConversation). A personal import's archive is the importer's own upload: every message is
// written by the importer with a name and time header, only the importer's reactions are kept, and a conversation
// a full import created is skipped.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

const (
	nameMaxChars = 80
	// summaryAuthors is the authors shown on a thread's summary row.
	summaryAuthors = 3
)

// conversationTitle is `DM - Ann, Bob` for a DM, else the channel's name.
func conversationTitle(conversation *Conversation) string {
	if conversation.Kind != "dm" {
		return conversation.Name
	}
	names := make([]string, 0, len(conversation.Members))
	for _, person := range conversation.Members {
		names = append(names, person.Display())
	}
	return "DM - " + strings.Join(names, ", ")
}

// planChannels lists the selected conversations.
func planChannels(r *run) ([]item, error) {
	var items []item
	for _, path := range r.archive.Paths("chat/", ".json") {
		var conversation Conversation
		if err := r.archive.ReadJSON(path, &conversation); err != nil {
			return nil, err
		}
		if conversation.ID == "" || !slices.Contains(r.selection.ChannelIDs, conversation.ID) ||
			(!r.full() && conversation.Kind == "public") {
			continue
		}
		items = append(items, item{kind: "channel", sourceID: conversation.ID, path: path,
			title: notion.Clamp(conversationTitle(&conversation), 500, 2_000), state: "pending"})
	}
	return items, nil
}

func (s *Service) importChannels(ctx context.Context, r *run) error {
	items, err := s.loadItems(ctx, r.importID, "channel")
	if err != nil {
		return err
	}
	for index := range items {
		it := &items[index]
		if it.state == "filled" || it.state == "failed" {
			continue
		}
		skipped, err := s.skipIfTakenByFullImport(ctx, r, it)
		if err != nil {
			return err
		}
		if skipped {
			continue
		}
		filled, err := s.step(ctx, r, it, func() error {
			done, err := s.importChannel(ctx, r, it)
			if err != nil || !done {
				return err
			}
			return s.setItemState(ctx, r, it, "filled")
		})
		if err != nil {
			return err
		}
		if filled {
			if err := s.saveReport(ctx, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// importChannel imports one conversation and its messages. done is false when the import stopped before the last
// message: the channel is then not filled.
func (s *Service) importChannel(ctx context.Context, r *run, it *item) (done bool, err error) {
	var conversation Conversation
	if err := r.archive.ReadJSON(it.path, &conversation); err != nil {
		return false, taskimport.ItemFailure(err.Error())
	}
	members := matchedMembers(r, conversation.Members)
	conversationID, err := s.ensureConversation(ctx, r, it, &conversation, members)
	if err != nil {
		return false, err
	}
	if err := s.setItemState(ctx, r, it, "created"); err != nil {
		return false, err
	}
	if conversation.Kind != "public" {
		if err := s.ensureMembers(ctx, r, conversationID, members); err != nil {
			return false, err
		}
	}
	for index := range conversation.Messages {
		stop, err := s.shouldStop(ctx, r)
		if err != nil {
			return false, err
		}
		if stop {
			// A member's cancel: the counters cover the messages imported so far. On shutdown the job runs again.
			if err := taskimport.Stopped(r.job); err != nil {
				return false, err
			}
			return false, s.refreshConversation(ctx, conversationID)
		}
		if err := s.insertThread(ctx, r, conversationID, &conversation.Messages[index]); err != nil {
			return false, err
		}
	}
	return true, s.refreshConversation(ctx, conversationID)
}

// matchedMembers are the members here that the conversation's members match, the importer among them.
func matchedMembers(r *run, people []Person) []id.ID {
	members := []id.ID{r.userID}
	for _, person := range people {
		if member := r.member(person.ID, person.Name); member != nil && !slices.Contains(members, *member) {
			members = append(members, *member)
		}
	}
	return members
}

// ensureConversation is the conversation an earlier import made, else one created now.
func (s *Service) ensureConversation(ctx context.Context, r *run, it *item, conversation *Conversation,
	members []id.ID) (id.ID, error) {
	if it.orbitID != nil {
		return *it.orbitID, nil
	}
	linked, err := s.linked(ctx, r, "channel", conversation.ID)
	if err != nil {
		return id.ID{}, err
	}
	var conversationID id.ID
	if linked != nil {
		r.report.SkippedExisting++
		conversationID = *linked
	} else {
		created, isNew, err := s.createConversation(ctx, r, conversation, members)
		if err != nil {
			return id.ID{}, err
		}
		if isNew {
			r.report.Created.Channels++
		} else {
			r.report.SkippedExisting++
		}
		conversationID = created
	}
	if err := s.setOrbitID(ctx, r, it, conversationID); err != nil {
		return id.ID{}, err
	}
	return conversationID, nil
}

// createConversation returns the conversation and whether it was created now (a public channel with the same name
// here is reused).
func (s *Service) createConversation(ctx context.Context, r *run, conversation *Conversation,
	members []id.ID) (id.ID, bool, error) {
	var others []id.ID
	for _, member := range members {
		if member != r.userID {
			others = append(others, member)
		}
	}
	topic := ""
	if conversation.Topic != nil {
		topic = *conversation.Topic
	}
	topic = notion.Clamp(topic, 250, 1_000)
	created := func(written *chat.Written[chat.ConversationRecord], err error) (id.ID, bool, error) {
		if err != nil {
			return id.ID{}, false, chatFailure(err)
		}
		return written.Value.ID, true, nil
	}
	switch {
	case conversation.Kind == "public" && r.full():
		name := channelName(conversation.Name, "imported")
		existing, err := s.channelByName(ctx, r, name)
		if err != nil {
			return id.ID{}, false, err
		}
		if existing != nil {
			return *existing, false, nil
		}
		return created(s.chat.CreateChannel(ctx, r.workspaceID, r.userID, chat.ChannelCreate{Name: name, Topic: topic,
			Kind: chat.KindPublic, MemberIDs: []id.ID{}}))
	case conversation.Kind == "public":
		return id.ID{}, false, taskimport.ItemFailure("A personal import holds no public channels.")
	case conversation.Kind == "dm" && len(others)+1 == len(conversation.Members) && r.importerIn(conversation):
		return created(s.chat.OpenDm(ctx, r.workspaceID, r.userID, others))
	}
	base := conversation.Name
	if conversation.Kind == "dm" {
		names := make([]string, 0, len(conversation.Members))
		for _, person := range conversation.Members {
			names = append(names, r.nameOf(person.ID, person.Name))
		}
		base = "dm-" + strings.Join(names, "-") + "-imported"
	}
	name, err := s.freeChannelName(ctx, r, channelName(base, "imported"))
	if err != nil {
		return id.ID{}, false, err
	}
	if others == nil {
		others = []id.ID{}
	}
	return created(s.chat.CreateChannel(ctx, r.workspaceID, r.userID, chat.ChannelCreate{Name: name, Topic: topic,
		Kind: chat.KindPrivate, MemberIDs: others}))
}

// importerIn is whether one of the conversation's members is the importer (by the source member's email).
func (r *run) importerIn(conversation *Conversation) bool {
	for _, person := range conversation.Members {
		source, ok := r.people[person.ID]
		if !ok || source.email == nil {
			continue
		}
		if member, ok := r.members[strings.ToLower(taskimport.TrimSpace(*source.email))]; ok && member == r.userID {
			return true
		}
	}
	return false
}

// chatFailure maps a ChatError: Unavailable (a database error) is transient, the rest is refused.
func chatFailure(err error) error {
	var (
		forbidden *chat.ForbiddenError
		conflict  *chat.ConflictError
		invalid   *chat.InvalidError
		tooLong   *chat.TooLongError
	)
	if errors.As(err, &forbidden) || errors.As(err, &conflict) || errors.As(err, &invalid) ||
		errors.As(err, &tooLong) || slices.ContainsFunc([]error{chat.ErrNotFound, chat.ErrEmojiNameTaken,
		chat.ErrEmojiLimit, chat.ErrStickerNameTaken, chat.ErrStickerLimit},
		func(known error) bool { return errors.Is(err, known) }) {
		return taskimport.ItemFailure("Orbit refused the channel: " + err.Error() + ".")
	}
	return taskimport.TransientFailure("database error: " + err.Error())
}

// channelName is a channel name as Orbit stores them: lower case, `-` for spaces, at most 80 characters.
func channelName(raw, fallback string) string {
	joined := strings.Join(strings.Fields(strings.ToLower(raw)), "-")
	name := firstChars(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, joined), nameMaxChars)
	if name == "" {
		return fallback
	}
	return name
}

func (s *Service) channelByName(ctx context.Context, r *run, name string) (*id.ID, error) {
	var found string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT id FROM chat_conversations WHERE workspace_id = $1 AND "+
		"name = $2 AND kind <> 'dm' AND archived_at IS NULL", r.workspaceID, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, err := id.Parse(found)
	if err != nil {
		return nil, nil
	}
	return &parsed, nil
}

// freeChannelName is name, else name-2, name-3, … while the name is taken.
func (s *Service) freeChannelName(ctx context.Context, r *run, name string) (string, error) {
	taken, err := s.channelByName(ctx, r, name)
	if err != nil || taken == nil {
		return name, err
	}
	for attempt := 2; attempt < 100; attempt++ {
		suffix := "-" + strconv.Itoa(attempt)
		candidate := firstChars(name, max(nameMaxChars-len(suffix), 0)) + suffix
		taken, err := s.channelByName(ctx, r, candidate)
		if err != nil {
			return "", err
		}
		if taken == nil {
			return candidate, nil
		}
	}
	return "", taskimport.ItemFailure("No free channel name was found.")
}

// ensureMembers adds the matched members (and the importer) to a private channel they are not in yet.
func (s *Service) ensureMembers(ctx context.Context, r *run, conversationID id.ID, members []id.ID) error {
	var kind string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT kind FROM chat_conversations WHERE id = $1", conversationID).
		Scan(&kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A real DM has exactly its participants; a public channel has everyone.
	if kind != "private" {
		return nil
	}
	now := timestamp.Now()
	for _, member := range members {
		if _, err := s.exec(ctx, "INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, "+
			"read_count, joined_at) VALUES ($1, $2, $3, 'mentions', 0, $4) ON CONFLICT (conversation_id, user_id) "+
			"DO NOTHING", conversationID, member, r.workspaceID, now); err != nil {
			return err
		}
	}
	return nil
}

// insertThread writes a root message with its replies. System rows (pin, join, leave) and deleted messages without
// replies are left out.
func (s *Service) insertThread(ctx context.Context, r *run, conversationID id.ID, root *Message) error {
	if root.Kind != "message" || root.ID == "" {
		return nil
	}
	var replies []*Message
	for index := range root.Replies {
		reply := &root.Replies[index]
		if reply.Kind == "message" && !reply.Deleted && reply.ID != "" {
			replies = append(replies, reply)
		}
	}
	if root.Deleted && len(replies) == 0 {
		return nil
	}
	rootID, err := s.linked(ctx, r, "message", root.ID)
	if err != nil {
		return err
	}
	if rootID == nil {
		inserted, err := s.insertMessage(ctx, r, conversationID, root, nil)
		if err != nil {
			return err
		}
		rootID = &inserted
	}
	added := false
	for _, reply := range replies {
		linked, err := s.linked(ctx, r, "message", reply.ID)
		if err != nil {
			return err
		}
		if linked != nil {
			continue
		}
		if _, err := s.insertMessage(ctx, r, conversationID, reply, rootID); err != nil {
			return err
		}
		added = true
	}
	if added || len(root.Replies) > 0 {
		return s.refreshThread(ctx, *rootID)
	}
	return nil
}

// reaction is one (emoji, member) reaction to write.
type reaction struct {
	emoji  string
	userID id.ID
}

// stagedFile is a message file staged before the write, with its source id.
type stagedFile struct {
	sourceID string
	upload   *files.StagedUpload
}

// insertMessage writes one message with its reactions and files, in one transaction with its link.
func (s *Service) insertMessage(ctx context.Context, r *run, conversationID id.ID, message *Message,
	threadRootID *id.ID) (id.ID, error) {
	var author *id.ID
	if message.Author != nil {
		author = r.member(message.Author.ID, message.Author.Name)
	}
	authorName := "Unknown member"
	switch {
	case message.BotName != nil:
		authorName = *message.BotName
	case message.Author != nil:
		authorName = r.nameOf(message.Author.ID, message.Author.Name)
	}
	text, err := s.rewriteMentions(ctx, r, message.Body)
	if err != nil {
		return id.ID{}, err
	}
	// A personal archive is the importer's own upload, so nothing in it is written as, or reacted to by, anyone
	// else.
	personal := !r.full()
	authorID, body := r.userID, text
	if author != nil && message.BotName == nil && !personal {
		authorID = *author
	} else {
		body = authorHeader(authorName, message.CreatedAt)
		if taskimport.TrimSpace(text) != "" {
			body += "\n\n" + text
		}
	}
	body = firstChars(body, chat.MessageMaxCharsCeiling)
	createdAt := sourceTime(message.CreatedAt)
	var replyTo, forwardOf *id.ID
	if message.ReplyToID != nil {
		if replyTo, err = s.linked(ctx, r, "message", *message.ReplyToID); err != nil {
			return id.ID{}, err
		}
	}
	if message.ForwardOfID != nil {
		if forwardOf, err = s.linked(ctx, r, "message", *message.ForwardOfID); err != nil {
			return id.ID{}, err
		}
	}
	var reactions []reaction
	for _, source := range message.Reactions {
		emoji := taskimport.TrimSpace(source.Emoji)
		if emoji == "" || len(emoji) > 64 {
			continue
		}
		for _, person := range source.Users {
			if member := r.member(person.ID, person.Name); member != nil && (!personal || *member == r.userID) {
				reactions = append(reactions, reaction{emoji, *member})
			}
		}
	}

	// Files are staged before the transaction; the blobs are installed inside it.
	var staged []stagedFile
	for _, file := range message.Files {
		linked, err := s.linked(ctx, r, "message_file", file.ID)
		if err != nil {
			return id.ID{}, err
		}
		if linked != nil {
			continue
		}
		data, err := readFile(r, file, s.settings.MaxFileBytes)
		if err != nil {
			return id.ID{}, err
		}
		if data == nil {
			continue
		}
		name := notion.SanitizeFileName(file.Name)
		if name == "" {
			name = "file"
		}
		upload, err := s.uploads.Stage(ctx, r.workspaceID, r.userID, name, bytes.NewReader(data))
		if err != nil {
			slog.Debug("imported chat file could not be staged", "error", err)
			r.fileFailure(file, "The destination could not save this file.")
			continue
		}
		staged = append(staged, stagedFile{file.ID, upload})
	}

	messageID, err := s.writeMessage(ctx, r, conversationID, threadRootID, authorID, body, message, createdAt,
		replyTo, forwardOf, reactions, staged)
	if err != nil {
		for _, file := range staged {
			_ = s.uploads.Discard(ctx, file.upload)
		}
		return id.ID{}, err
	}
	r.report.Created.Messages++
	r.report.Created.Files += uint64(len(staged))
	return messageID, nil
}

func (s *Service) writeMessage(ctx context.Context, r *run, conversationID id.ID, threadRootID *id.ID,
	authorID id.ID, body string, message *Message, createdAt timestamp.Millis, replyTo, forwardOf *id.ID,
	reactions []reaction, staged []stagedFile) (id.ID, error) {
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return id.ID{}, taskimport.TransientFailure(err.Error())
	}
	defer finalization.Close()
	prepared := make([]*files.PreparedUpload, 0, len(staged))
	for _, file := range staged {
		ready, err := finalization.Prepare(ctx, file.upload)
		if err != nil {
			return id.ID{}, taskimport.TransientFailure(err.Error())
		}
		prepared = append(prepared, ready)
	}
	now, err := s.jobs.DatabaseNow(ctx)
	if err != nil {
		return id.ID{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	messageID := id.New()
	var pinnedAt, deletedAt, editedAt *int64
	var pinnedBy *string
	if message.Pinned {
		pinnedAt, pinnedBy = ptr(createdAt.Int64()), ptr(authorID.String())
	}
	if message.EditedAt != nil {
		if millis, ok := taskimport.ParseInstantMillis(*message.EditedAt); ok {
			editedAt = &millis
		}
	}
	if message.Deleted {
		deletedAt = ptr(createdAt.Int64())
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO chat_messages (id, conversation_id, thread_root_id, kind, "+
		"author_id, body, pinned_at, pinned_by, edited_at, deleted_at, created_at, reply_to_id, forward_of_id) "+
		"VALUES ($1, $2, $3, 'message', $4, $5, $6, $7, $8, $9, $10, $11, $12)", messageID.String(),
		conversationID.String(), idText(threadRootID), authorID.String(), body, pinnedAt, pinnedBy, editedAt,
		deletedAt, createdAt.Int64(), idText(replyTo), idText(forwardOf)); err != nil {
		return id.ID{}, err
	}
	if err := recordLinkIn(ctx, tx, r.workspaceID, r.sourceWorkspaceID, r.linkScope, "message", message.ID,
		messageID); err != nil {
		return id.ID{}, err
	}
	for _, reaction := range reactions {
		if _, err := tx.ExecContext(ctx, "INSERT INTO chat_reactions (message_id, emoji, user_id, created_at) "+
			"VALUES ($1, $2, $3, $4) ON CONFLICT (message_id, emoji, user_id) DO NOTHING", messageID.String(),
			reaction.emoji, reaction.userID.String(), createdAt.Int64()); err != nil {
			return id.ID{}, err
		}
	}
	for index, file := range staged {
		blob, err := finalization.FinalizeBlobInTransaction(ctx, tx, prepared[index], now)
		if err != nil {
			return id.ID{}, taskimport.TransientFailure(err.Error())
		}
		fileID := id.New()
		if _, err := tx.ExecContext(ctx, "INSERT INTO chat_message_files (id, workspace_id, message_id, "+
			"conversation_id, blob_id, file_name, mime_type, size_bytes, uploaded_by, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)", fileID.String(), r.workspaceID.String(),
			messageID.String(), conversationID.String(), blob.ID.String(), file.upload.DisplayName,
			file.upload.DetectedMediaType, int64(min(file.upload.SizeBytes, uint64(1)<<63-1)), authorID.String(),
			createdAt.Int64()); err != nil {
			return id.ID{}, err
		}
		if err := recordLinkIn(ctx, tx, r.workspaceID, r.sourceWorkspaceID, r.linkScope, "message_file",
			file.sourceID, fileID); err != nil {
			return id.ID{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return id.ID{}, err
	}
	return messageID, nil
}

func idText(value *id.ID) *string {
	if value == nil {
		return nil
	}
	return ptr(value.String())
}

// rewriteMentions points `<@id>` tokens at the matched member here, else writes `@Name`; `<#id>` tokens point at
// the imported channel, else become `#channel`.
func (s *Service) rewriteMentions(ctx context.Context, r *run, body string) (string, error) {
	var out strings.Builder
	rest := body
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			break
		}
		out.WriteString(rest[:start])
		token := rest[start:]
		end := strings.IndexByte(token, '>')
		if end < 0 {
			out.WriteString(token)
			return out.String(), nil
		}
		inner := token[1:end]
		if person, ok := strings.CutPrefix(inner, "@"); ok {
			if member := r.member(person, nil); member != nil {
				out.WriteString("<@" + member.String() + ">")
			} else {
				out.WriteString("@" + r.nameOf(person, nil))
			}
		} else if channel, ok := strings.CutPrefix(inner, "#"); ok {
			linked, err := s.linked(ctx, r, "channel", channel)
			if err != nil {
				return "", err
			}
			if linked != nil {
				out.WriteString("<#" + linked.String() + ">")
			} else {
				out.WriteString("#channel")
			}
		} else {
			out.WriteString(token[:end+1])
		}
		rest = token[end+1:]
	}
	out.WriteString(rest)
	return out.String(), nil
}

// refreshThread writes the root's thread summary from its replies.
func (s *Service) refreshThread(ctx context.Context, rootID id.ID) error {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT author_id FROM chat_messages WHERE thread_root_id = $1 AND "+
		"deleted_at IS NULL ORDER BY id", rootID.String())
	if err != nil {
		return err
	}
	summary := []string{}
	for rows.Next() {
		var author string
		if err := rows.Scan(&author); err != nil {
			rows.Close()
			return err
		}
		if len(summary) < summaryAuthors && !slices.Contains(summary, author) {
			summary = append(summary, author)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.exec(ctx, "UPDATE chat_messages SET "+
		"reply_count = (SELECT COUNT(*) FROM chat_messages r WHERE r.thread_root_id = $1 AND r.deleted_at IS NULL), "+
		"last_reply_id = (SELECT MAX(r.id) FROM chat_messages r WHERE r.thread_root_id = $1), "+
		"reply_user_ids = $2 WHERE id = $1", rootID.String(), marshal(summary))
	return err
}

// refreshConversation writes the conversation's counters from its messages. The imported messages count as read
// for every member: read_count grows by the messages not counted yet, and a member who had read everything moves to
// the new end. A member of a reused channel keeps their unread messages.
func (s *Service) refreshConversation(ctx context.Context, conversationID id.ID) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Live sends keep message_count exact; only the imported rows are not in it yet.
	var counted int64
	if err := tx.QueryRowContext(ctx, "SELECT message_count FROM chat_conversations WHERE id = $1",
		conversationID.String()).Scan(&counted); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE chat_conversations SET "+
		"message_count = (SELECT COUNT(*) FROM chat_messages m WHERE m.conversation_id = $1 AND m.kind = 'message' "+
		"AND m.deleted_at IS NULL AND (m.thread_root_id IS NULL OR m.also_in_channel = 1)), "+
		"last_message_at = (SELECT MAX(m.created_at) FROM chat_messages m WHERE m.conversation_id = $1), "+
		"updated_at = $2 WHERE id = $1", conversationID.String(), timestamp.Now()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE chat_members SET "+
		"last_read_message_id = CASE WHEN read_count >= $2 THEN "+
		"(SELECT m.id FROM chat_messages m WHERE m.conversation_id = $1 "+
		"AND (m.thread_root_id IS NULL OR m.also_in_channel = 1) ORDER BY m.id DESC LIMIT 1) "+
		"ELSE last_read_message_id END, "+
		"read_count = read_count + (SELECT CASE WHEN c.message_count > $2 THEN c.message_count - $2 ELSE 0 END "+
		"FROM chat_conversations c WHERE c.id = $1) "+
		"WHERE conversation_id = $1", conversationID.String(), counted); err != nil {
		return err
	}
	return tx.Commit()
}
