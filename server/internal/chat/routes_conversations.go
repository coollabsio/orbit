package chat

// routes_conversations.go: channels, DMs, their members, and categories.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

type channelCreateBody struct {
	// Stored trimmed, in lower case, with - for spaces; at most 80 characters.
	Name string `json:"name"`
	// At most 250 characters.
	Topic      string  `json:"topic" default:""`
	CategoryID *string `json:"category_id"`
	// public or private.
	Kind ConversationKind `json:"kind"`
	// Workspace members to add besides the caller.
	MemberIDs []bodyString `json:"member_ids" default:""`
}

type channelUpdateBody struct {
	Name  *string `json:"name"`
	Topic *string `json:"topic"`
	// Absent: unchanged. null: no category.
	CategoryID httpx.Patch[string] `json:"category_id"`
	Kind       *ConversationKind   `json:"kind"`
}

type userIDsBody struct {
	UserIDs []bodyString `json:"user_ids"`
}

type categoryBody struct {
	// 1–80 characters after trimming.
	Name string `json:"name"`
}

type moveBody struct {
	CategoryID string `json:"category_id"`
	// The category to put it before; null for the end.
	BeforeID *string `json:"before_id"`
}

type placeBody struct {
	// The category to put the channel in; null for the channels without a category.
	CategoryID *string `json:"category_id"`
	// The channel of that category to put it before; null for the end.
	BeforeID *string `json:"before_id"`
}

func (h *routes) listConversations(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListConversations(c.Context(), k.workspaceID, k.actorID)
	return read(c, list, err)
}

func (h *routes) createChannel(c *httpx.Ctx) error {
	var body channelCreateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	categoryID, err := optionalBodyID(body.CategoryID, "category_id")
	if err != nil {
		return err
	}
	memberIDs, err := bodyIDs(body.MemberIDs, "member_ids")
	if err != nil {
		return err
	}
	input := ChannelCreate{Name: body.Name, Topic: body.Topic, CategoryID: categoryID, Kind: body.Kind, MemberIDs: memberIDs}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationRecord], error) {
		return h.store.CreateChannel(ctx, k.workspaceID, k.actorID, input)
	})
	return err
}

func (h *routes) updateChannel(c *httpx.Ctx) error {
	var body channelUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	update := ChannelUpdate{Name: body.Name, Topic: body.Topic, Kind: body.Kind, CategorySet: body.CategoryID.Set}
	if body.CategoryID.Set {
		if update.CategoryID, err = optionalBodyID(body.CategoryID.Value, "category_id"); err != nil {
			return err
		}
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationRecord], error) {
		return h.store.UpdateChannel(ctx, k.workspaceID, k.actorID, conversationID, update)
	})
	return err
}

// conversationWrite is a write on one conversation of the path that answers with the conversation.
func (h *routes) conversationWrite(c *httpx.Ctx, run func(context.Context, call, id.ID) (*Written[ConversationRecord], error)) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationRecord], error) {
		return run(ctx, k, conversationID)
	})
	return err
}

func (h *routes) archiveChannel(c *httpx.Ctx) error {
	return h.conversationWrite(c, func(ctx context.Context, k call, conversationID id.ID) (*Written[ConversationRecord], error) {
		return h.store.ArchiveChannel(ctx, k.workspaceID, k.actorID, conversationID)
	})
}

func (h *routes) joinChannel(c *httpx.Ctx) error {
	return h.conversationWrite(c, func(ctx context.Context, k call, conversationID id.ID) (*Written[ConversationRecord], error) {
		return h.store.JoinChannel(ctx, k.workspaceID, k.actorID, conversationID)
	})
}

func (h *routes) leaveChannel(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.LeaveChannel(ctx, k.workspaceID, k.actorID, conversationID)
	})
}

func (h *routes) addMembers(c *httpx.Ctx) error {
	var body userIDsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	userIDs, err := bodyIDs(body.UserIDs, "user_ids")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationRecord], error) {
		return h.store.AddChannelMembers(ctx, k.workspaceID, k.actorID, conversationID, userIDs)
	})
	return err
}

func (h *routes) removeMember(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationRecord], error) {
		return h.store.RemoveChannelMember(ctx, k.workspaceID, k.actorID, conversationID, userID)
	})
	return err
}

// openDm returns the DM of exactly these members and the caller, or makes it.
func (h *routes) openDm(c *httpx.Ctx) error {
	var body userIDsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	userIDs, err := bodyIDs(body.UserIDs, "user_ids")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationRecord], error) {
		return h.store.OpenDm(ctx, k.workspaceID, k.actorID, userIDs)
	})
	return err
}

// openOrbitDm opens the caller's DM with the Orbit assistant.
func (h *routes) openOrbitDm(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationRecord], error) {
		return h.store.OpenOrbitDm(ctx, k.workspaceID, k.actorID)
	})
	return err
}

func (h *routes) listCategories(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListCategories(c.Context(), k.workspaceID, k.actorID)
	return read(c, list, err)
}

func (h *routes) createCategory(c *httpx.Ctx) error {
	var body categoryBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[CategoryRecord], error) {
		return h.store.CreateCategory(ctx, k.workspaceID, k.actorID, body.Name)
	})
	return err
}

func (h *routes) renameCategory(c *httpx.Ctx) error {
	var body categoryBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	categoryID, err := pathID(c, "category_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[CategoryRecord], error) {
		return h.store.RenameCategory(ctx, k.workspaceID, k.actorID, categoryID, body.Name)
	})
	return err
}

// deleteCategory: the category's channels move to the channels without a category.
func (h *routes) deleteCategory(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	categoryID, err := pathID(c, "category_id")
	if err != nil {
		return err
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.DeleteCategory(ctx, k.workspaceID, k.actorID, categoryID)
	})
}

// moveCategory puts a category before another category or at the end (drag and drop).
func (h *routes) moveCategory(c *httpx.Ctx) error {
	var body moveBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	categoryID, err := bodyID(body.CategoryID, "category_id")
	if err != nil {
		return err
	}
	beforeID, err := optionalBodyID(body.BeforeID, "before_id")
	if err != nil {
		return err
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.PlaceCategory(ctx, k.workspaceID, k.actorID, categoryID, beforeID)
	})
}

// placeChannel puts a channel into a category, before another channel or at the end (drag and drop).
func (h *routes) placeChannel(c *httpx.Ctx) error {
	var body placeBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	categoryID, err := optionalBodyID(body.CategoryID, "category_id")
	if err != nil {
		return err
	}
	beforeID, err := optionalBodyID(body.BeforeID, "before_id")
	if err != nil {
		return err
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.PlaceChannel(ctx, k.workspaceID, k.actorID, conversationID, categoryID, beforeID)
	})
}
