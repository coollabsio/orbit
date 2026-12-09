package mcp

// Mail tools (`mail:read`, `mail:write`) as the connection's user. Ids are parsed in the order the 0.5.1
// server parsed them, so the first bad one gives the same error.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// mailFolder is folder: nil when unset.
func mailFolder(raw *string) (*mailstore.MailFolder, error) {
	if raw == nil {
		return nil, nil
	}
	folder, ok := mailstore.ParseMailFolder(*raw)
	if !ok {
		return nil, invalidParams("folder must be inbox, archive, spam or trash")
	}
	return &folder, nil
}

// draftMode is mode: one of the DraftMode names.
func draftMode(raw string) (mailstore.DraftMode, error) {
	switch mode := mailstore.DraftMode(raw); mode {
	case mailstore.DraftModeNew, mailstore.DraftModeReply, mailstore.DraftModeReplyAll, mailstore.DraftModeForward,
		mailstore.DraftModeForwardAttached:
		return mode, nil
	}
	return "", invalidParams("mode must be new, reply, reply_all, forward or forward_attached")
}

// mailList is a list-of-strings argument: a null item is refused, so the whole call is "Invalid tool arguments".
type mailList []string

func (l *mailList) UnmarshalJSON(data []byte) error {
	var raw []*string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("null list")
	}
	list := make(mailList, len(raw))
	for i, item := range raw {
		if item == nil {
			return errors.New("null item")
		}
		list[i] = *item
	}
	*l = list
	return nil
}

// threadChange is change: the folder, then the label ids.
func threadChange(folderName *string, restore bool, read, starred *bool, add, remove mailList) (*mailstore.ThreadChange,
	error) {
	folder, err := mailFolder(folderName)
	if err != nil {
		return nil, err
	}
	addIDs, err := ids(add)
	if err != nil {
		return nil, err
	}
	removeIDs, err := ids(remove)
	if err != nil {
		return nil, err
	}
	return &mailstore.ThreadChange{Folder: folder, Restore: restore, Read: read, Starred: starred,
		AddLabels: addIDs, RemoveLabels: removeIDs}, nil
}

// threadPage is page: the items and the cursor as next_cursor.
func threadPage(page mailstore.MailThreadPage, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items(page.Items), "next_cursor": page.Cursor}, nil
}

func itemsOf[T any](list []T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items(list)}, nil
}

func deletedOr(err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

// one returns a call's value or its error, as any.
func one[T any](value T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return value, nil
}

// noArgs is a tool that takes no arguments.
func noArgs(run func(ctx context.Context, api *tokenapi.Authorized) (any, error)) handler {
	return func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return run(ctx, api)
	}
}

type draftArgs struct {
	DraftID string `json:"draft_id"`
}

type addressArgs struct {
	AddressID string `json:"address_id"`
}

func init() {
	register("list_mailboxes", noArgs(func(ctx context.Context, api *tokenapi.Authorized) (any, error) {
		return itemsOf(api.Mailboxes(ctx))
	}))
	register("list_mail_threads", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			MailboxID *string `json:"mailbox_id"`
			Folder    *string `json:"folder"`
			LabelID   *string `json:"label_id"`
			Starred   bool    `json:"starred" default:""`
			Unread    bool    `json:"unread" default:""`
			Sent      bool    `json:"sent" default:""`
			Cursor    *string `json:"cursor"`
			Limit     *uint   `json:"limit"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		mailboxID, err := optionalID(a.MailboxID)
		if err != nil {
			return nil, err
		}
		folder, err := mailFolder(a.Folder)
		if err != nil {
			return nil, err
		}
		labelID, err := optionalID(a.LabelID)
		if err != nil {
			return nil, err
		}
		return threadPage(api.MailThreads(ctx, mailstore.ThreadListInput{MailboxID: mailboxID, Folder: folder,
			LabelID: labelID, Starred: a.Starred, Unread: a.Unread, Sent: a.Sent, Cursor: a.Cursor,
			Limit: limit(a.Limit)}))
	})
	register("get_mail_thread", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			ThreadID string `json:"thread_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		threadID, err := id1(a.ThreadID)
		if err != nil {
			return nil, err
		}
		return one(api.MailThread(ctx, threadID))
	})
	register("search_mail", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Query  string  `json:"query"`
			Cursor *string `json:"cursor"`
			Limit  *uint   `json:"limit"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return threadPage(api.SearchMail(ctx, a.Query, a.Cursor, limit(a.Limit)))
	})
	register("get_mail_counts", noArgs(func(ctx context.Context, api *tokenapi.Authorized) (any, error) {
		return one(api.MailCounts(ctx))
	}))
	register("get_mail_attachment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			AttachmentID string `json:"attachment_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		attachmentID, err := id1(a.AttachmentID)
		if err != nil {
			return nil, err
		}
		return one(api.MailAttachmentInfo(ctx, attachmentID))
	})
	register("list_mail_drafts", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			MailboxID *string `json:"mailbox_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		mailboxID, err := optionalID(a.MailboxID)
		if err != nil {
			return nil, err
		}
		return itemsOf(api.MailDrafts(ctx, mailboxID))
	})
	register("get_mail_draft", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a draftArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		draftID, err := id1(a.DraftID)
		if err != nil {
			return nil, err
		}
		return one(api.MailDraft(ctx, draftID))
	})
	register("check_mail_draft", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a draftArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		draftID, err := id1(a.DraftID)
		if err != nil {
			return nil, err
		}
		return one(api.CheckMailDraft(ctx, draftID))
	})
	register("list_mail_outbound", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			View      string  `json:"view"`
			MailboxID *string `json:"mailbox_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		mailboxID, err := optionalID(a.MailboxID)
		if err != nil {
			return nil, err
		}
		return itemsOf(api.MailOutbound(ctx, a.View, mailboxID))
	})
	register("list_mail_labels", noArgs(func(ctx context.Context, api *tokenapi.Authorized) (any, error) {
		return itemsOf(api.MailLabels(ctx))
	}))
	register("list_mail_contacts", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Query string `json:"query" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return itemsOf(api.MailContacts(ctx, a.Query))
	})
	register("list_mail_from_addresses", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			ThreadID *string `json:"thread_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		threadID, err := optionalID(a.ThreadID)
		if err != nil {
			return nil, err
		}
		return itemsOf(api.MailFromAddresses(ctx, threadID))
	})
	register("get_mail_signature", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a addressArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		addressID, err := id1(a.AddressID)
		if err != nil {
			return nil, err
		}
		return one(api.MailSignature(ctx, addressID))
	})
	register("list_mail_snippets", noArgs(func(ctx context.Context, api *tokenapi.Authorized) (any, error) {
		return itemsOf(api.MailSnippets(ctx))
	}))
	register("get_mail_settings", noArgs(func(ctx context.Context, api *tokenapi.Authorized) (any, error) {
		return one(api.MailSettings(ctx))
	}))
	register("get_mail_vacation", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			MailboxID string `json:"mailbox_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		mailboxID, err := id1(a.MailboxID)
		if err != nil {
			return nil, err
		}
		return one(api.MailVacation(ctx, mailboxID))
	})
	register("update_mail_thread", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			ThreadID       string   `json:"thread_id"`
			Folder         *string  `json:"folder"`
			Restore        bool     `json:"restore" default:""`
			Read           *bool    `json:"read"`
			Starred        *bool    `json:"starred"`
			AddLabelIDs    mailList `json:"add_label_ids" default:""`
			RemoveLabelIDs mailList `json:"remove_label_ids" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		change, err := threadChange(a.Folder, a.Restore, a.Read, a.Starred, a.AddLabelIDs, a.RemoveLabelIDs)
		if err != nil {
			return nil, err
		}
		threadID, err := id1(a.ThreadID)
		if err != nil {
			return nil, err
		}
		return one(api.UpdateMailThread(ctx, threadID, change))
	})
	register("update_mail_threads", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			ThreadIDs      mailList `json:"thread_ids"`
			Folder         *string  `json:"folder"`
			Restore        bool     `json:"restore" default:""`
			Read           *bool    `json:"read"`
			Starred        *bool    `json:"starred"`
			AddLabelIDs    mailList `json:"add_label_ids" default:""`
			RemoveLabelIDs mailList `json:"remove_label_ids" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		change, err := threadChange(a.Folder, a.Restore, a.Read, a.Starred, a.AddLabelIDs, a.RemoveLabelIDs)
		if err != nil {
			return nil, err
		}
		threadIDs, err := ids(a.ThreadIDs)
		if err != nil {
			return nil, err
		}
		return itemsOf(api.UpdateMailThreads(ctx, threadIDs, change))
	})
	register("create_mail_draft", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Mode            string    `json:"mode"`
			ThreadID        *string   `json:"thread_id"`
			ParentMessageID *string   `json:"parent_message_id"`
			FromAddressID   *string   `json:"from_address_id"`
			To              *mailList `json:"to"`
			Cc              *mailList `json:"cc"`
			Bcc             *mailList `json:"bcc"`
			Subject         *string   `json:"subject"`
			BodyHTML        *string   `json:"body_html"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		mode, err := draftMode(a.Mode)
		if err != nil {
			return nil, err
		}
		threadID, err := optionalID(a.ThreadID)
		if err != nil {
			return nil, err
		}
		parentID, err := optionalID(a.ParentMessageID)
		if err != nil {
			return nil, err
		}
		fromID, err := optionalID(a.FromAddressID)
		if err != nil {
			return nil, err
		}
		draft, created, err := api.CreateMailDraft(ctx, mailstore.NewDraft{Mode: mode, ThreadID: threadID,
			ParentMessageID: parentID, FromAddressID: fromID, To: (*[]string)(a.To), Cc: (*[]string)(a.Cc), Bcc: (*[]string)(a.Bcc), Subject: a.Subject,
			BodyHTML: a.BodyHTML})
		if err != nil {
			return nil, err
		}
		return map[string]any{"draft": draft, "created": created}, nil
	})
	register("update_mail_draft", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DraftID       string    `json:"draft_id"`
			Version       int64     `json:"version"`
			FromAddressID *string   `json:"from_address_id"`
			Mode          *string   `json:"mode"`
			To            *mailList `json:"to"`
			Cc            *mailList `json:"cc"`
			Bcc           *mailList `json:"bcc"`
			Subject       *string   `json:"subject"`
			BodyHTML      *string   `json:"body_html"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		fromID, err := optionalID(a.FromAddressID)
		if err != nil {
			return nil, err
		}
		var mode *mailstore.DraftMode
		if a.Mode != nil {
			parsed, err := draftMode(*a.Mode)
			if err != nil {
				return nil, err
			}
			mode = &parsed
		}
		draftID, err := id1(a.DraftID)
		if err != nil {
			return nil, err
		}
		return one(api.UpdateMailDraft(ctx, draftID, mailstore.DraftChange{Version: a.Version, FromAddressID: fromID,
			Mode: mode, To: (*[]string)(a.To), Cc: (*[]string)(a.Cc), Bcc: (*[]string)(a.Bcc), Subject: a.Subject, BodyHTML: a.BodyHTML}))
	})
	register("delete_mail_draft", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a draftArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		draftID, err := id1(a.DraftID)
		if err != nil {
			return nil, err
		}
		return deletedOr(api.DeleteMailDraft(ctx, draftID))
	})
	register("delete_mail_draft_file", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DraftID string `json:"draft_id"`
			FileID  string `json:"file_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		draftID, fileID, err := two(a.DraftID, a.FileID)
		if err != nil {
			return nil, err
		}
		return deletedOr(api.DeleteMailDraftFile(ctx, draftID, fileID))
	})
	register("upload_draft_attachment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DraftID       string `json:"draft_id"`
			Filename      string `json:"filename"`
			ContentBase64 string `json:"content_base64"`
			Inline        bool   `json:"inline" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		data, err := decodeBase64(a.ContentBase64)
		if err != nil {
			return nil, err
		}
		draftID, err := id1(a.DraftID)
		if err != nil {
			return nil, err
		}
		return one(api.UploadMailDraftFile(ctx, draftID, a.Filename, data, a.Inline))
	})
	register("update_draft_attachment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DraftID string `json:"draft_id"`
			FileID  string `json:"file_id"`
			AsLink  bool   `json:"as_link"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		draftID, fileID, err := two(a.DraftID, a.FileID)
		if err != nil {
			return nil, err
		}
		return one(api.SetMailDraftFileLink(ctx, draftID, fileID, a.AsLink))
	})
	register("send_mail_draft", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			DraftID     string  `json:"draft_id"`
			ScheduledAt *string `json:"scheduled_at"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		var scheduledAt *timestamp.Millis
		if a.ScheduledAt != nil {
			ms, ok := taskimport.ParseInstantMillis(*a.ScheduledAt)
			if !ok {
				return nil, invalidParams("scheduled_at must be an RFC 3339 time")
			}
			at := timestamp.FromMillis(ms)
			scheduledAt = &at
		}
		draftID, err := id1(a.DraftID)
		if err != nil {
			return nil, err
		}
		return one(api.SendMailDraft(ctx, draftID, scheduledAt))
	})
	register("cancel_mail_outbound", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			OutboundID string `json:"outbound_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		outboundID, err := id1(a.OutboundID)
		if err != nil {
			return nil, err
		}
		return one(api.CancelMailOutbound(ctx, outboundID))
	})
	register("create_mail_label", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return one(api.CreateMailLabel(ctx, a.Name, a.Color))
	})
	register("update_mail_label", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			LabelID string  `json:"label_id"`
			Name    *string `json:"name"`
			Color   *string `json:"color"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		labelID, err := id1(a.LabelID)
		if err != nil {
			return nil, err
		}
		return one(api.UpdateMailLabel(ctx, labelID, a.Name, a.Color))
	})
	register("delete_mail_label", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			LabelID string `json:"label_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		labelID, err := id1(a.LabelID)
		if err != nil {
			return nil, err
		}
		return deletedOr(api.DeleteMailLabel(ctx, labelID))
	})
	register("set_mail_signature", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			AddressID string `json:"address_id"`
			BodyHTML  string `json:"body_html"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		addressID, err := id1(a.AddressID)
		if err != nil {
			return nil, err
		}
		return one(api.PutMailSignature(ctx, addressID, a.BodyHTML))
	})
	register("delete_mail_signature", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a addressArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		addressID, err := id1(a.AddressID)
		if err != nil {
			return nil, err
		}
		return deletedOr(api.DeleteMailSignature(ctx, addressID))
	})
	register("create_mail_snippet", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Name     string `json:"name"`
			BodyHTML string `json:"body_html" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return one(api.CreateMailSnippet(ctx, a.Name, a.BodyHTML))
	})
	register("update_mail_snippet", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			SnippetID string  `json:"snippet_id"`
			Name      *string `json:"name"`
			BodyHTML  *string `json:"body_html"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		snippetID, err := id1(a.SnippetID)
		if err != nil {
			return nil, err
		}
		return one(api.UpdateMailSnippet(ctx, snippetID, a.Name, a.BodyHTML))
	})
	register("delete_mail_snippet", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			SnippetID string `json:"snippet_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		snippetID, err := id1(a.SnippetID)
		if err != nil {
			return nil, err
		}
		return deletedOr(api.DeleteMailSnippet(ctx, snippetID))
	})
	register("update_mail_settings", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			UndoSendSeconds int64 `json:"undo_send_seconds"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return one(api.PutMailSettings(ctx, a.UndoSendSeconds))
	})
	register("set_mail_vacation", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			MailboxID    string  `json:"mailbox_id"`
			Enabled      bool    `json:"enabled"`
			StartsAt     *string `json:"starts_at"`
			EndsAt       *string `json:"ends_at"`
			Subject      string  `json:"subject" default:""`
			BodyHTML     string  `json:"body_html" default:""`
			ContactsOnly bool    `json:"contacts_only" default:""`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		mailboxID, err := id1(a.MailboxID)
		if err != nil {
			return nil, err
		}
		return one(api.PutMailVacation(ctx, mailboxID, mailstore.VacationChange{Enabled: a.Enabled,
			StartsAt: a.StartsAt, EndsAt: a.EndsAt, Subject: a.Subject, BodyHTML: a.BodyHTML,
			ContactsOnly: a.ContactsOnly}))
	})
}
