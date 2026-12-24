package workspaces

import (
	"errors"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

type agentBody struct {
	DisplayName string  `json:"display_name"`
	Title       *string `json:"title"`
	Bio         *string `json:"bio"`
}

// profile checks the body: a name of 1 to 100 characters, a title of up to 80 and a bio of up to 500 (the users
// table's limits). An empty title or bio is none.
func (b agentBody) profile() (AgentProfile, error) {
	name := strings.TrimSpace(b.DisplayName)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return AgentProfile{}, httpx.NewError(http.StatusUnprocessableEntity, "invalid_display_name",
			"Invalid name", "An agent's name must contain between 1 and 100 characters.")
	}
	title, bio := optionalText(b.Title), optionalText(b.Bio)
	if title != nil && utf8.RuneCountInString(*title) > 80 {
		return AgentProfile{}, httpx.NewError(http.StatusUnprocessableEntity, "invalid_title", "Invalid title",
			"A title may have 80 characters.")
	}
	if bio != nil && utf8.RuneCountInString(*bio) > 500 {
		return AgentProfile{}, httpx.NewError(http.StatusUnprocessableEntity, "invalid_bio", "Invalid bio",
			"A bio may have 500 characters.")
	}
	return AgentProfile{DisplayName: name, Title: title, Bio: bio}, nil
}

func optionalText(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func (h *Routes) createAgent(c *httpx.Ctx) error {
	var body agentBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	profile, err := body.profile()
	if err != nil {
		return err
	}
	agent, err := h.Store.CreateAgent(c.Context(), workspaceID, actorID, profile, c.RequestID(), timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.JSON(http.StatusCreated, agent)
}

func (h *Routes) updateAgent(c *httpx.Ctx) error {
	var body agentBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	profile, err := body.profile()
	if err != nil {
		return err
	}
	agent, err := h.Store.UpdateAgent(c.Context(), workspaceID, actorID, userID, profile, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return h.problem(c, err)
	}
	return c.OK(agent)
}

func (h *Routes) uploadAgentAvatar(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	mediaType, params, mediaErr := mime.ParseMediaType(c.R.Header.Get("Content-Type"))
	if mediaErr != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
			`Send the image as the multipart field "file".`)
	}
	// Check the caller before reading the upload.
	if err := h.Store.requireAgentOf(c.Context(), workspaceID, actorID, userID); err != nil {
		return h.problem(c, err)
	}
	image, mimeType, err := identity.ReadAvatarUpload(c, params["boundary"])
	if err != nil {
		return err
	}
	if h.Uploads == nil {
		return httpx.Internal(errors.New("upload storage not configured"))
	}
	if err := h.Store.SetAgentAvatar(c.Context(), h.Uploads, workspaceID, actorID, userID, mimeType, image,
		c.RequestID(), timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}

func (h *Routes) removeAgentAvatar(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	if err := h.Store.RemoveAgentAvatar(c.Context(), workspaceID, actorID, userID, c.RequestID(),
		timestamp.Now()); err != nil {
		return h.problem(c, err)
	}
	return c.NoContent()
}
