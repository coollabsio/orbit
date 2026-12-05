package databases

// GET database, properties, links and views.

import (
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// linkQuery: the views a request reads: a linked view block's instead of the database's own, and the reader's
// IANA time zone for computed values (default UTC).
type linkQuery struct {
	Link *string `json:"link"`
	TZ   *string `json:"tz"`
}

// viewLinkQuery: the view a request changes belongs to this linked view block.
type viewLinkQuery struct {
	LinkID *string `json:"link_id"`
}

func (h *routes) getDatabase(c *httpx.Ctx) error {
	var query linkQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	link, err := linkID(query.Link)
	if err != nil {
		return err
	}
	scope, ok := ScopeWithTZ(workspaceID, actorID, query.TZ)
	if !ok {
		return httpx.Validation("tz")
	}
	detail, err := h.store.GetWith(c.Context(), scope, databaseID, link)
	if err != nil {
		return problem(err)
	}
	return c.OK(detail)
}

type createPropertyBody struct {
	Name        *string          `json:"name"`
	Type        *PropertyType    `json:"type"`
	Config      *json.RawMessage `json:"config"`
	Position    *int64           `json:"position"`
	DuplicateOf *string          `json:"duplicate_of"`
}

// rawConfig is an optional config Value: absent and null are none.
func rawConfig(raw *json.RawMessage) json.RawMessage {
	if raw == nil || string(*raw) == "null" {
		return nil
	}
	return *raw
}

func (h *routes) createProperty(c *httpx.Ctx) error {
	var body createPropertyBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	var input NewProperty
	if body.DuplicateOf != nil {
		if body.Type != nil || rawConfig(body.Config) != nil || body.Position != nil {
			return httpx.Validation("duplicate_of")
		}
		source, err := id.Parse(*body.DuplicateOf)
		if err != nil {
			return httpx.Validation("duplicate_of")
		}
		input.Duplicate = &source
		if body.Name != nil {
			name, err := validName(*body.Name)
			if err != nil {
				return err
			}
			input.Name = &name
		}
	} else {
		if body.Name == nil {
			return httpx.Validation("name")
		}
		name, err := validName(*body.Name)
		if err != nil {
			return err
		}
		if body.Type == nil {
			return httpx.Validation("type")
		}
		input = NewProperty{Name: &name, Type: *body.Type, Config: rawConfig(body.Config)}
		if body.Position != nil {
			position, err := validPosition(*body.Position)
			if err != nil {
				return err
			}
			input.Position = &position
		}
	}
	property, err := h.store.CreateProperty(c.Context(), workspaceID, databaseID, actorID, input, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(property)
}

type updatePropertyBody struct {
	Name     *string          `json:"name"`
	Type     *PropertyType    `json:"type"`
	Config   *json.RawMessage `json:"config"`
	Position *int64           `json:"position"`
	DryRun   bool             `json:"dry_run" default:""`
}

func (h *routes) updateProperty(c *httpx.Ctx) error {
	var body updatePropertyBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	propertyID, err := childID(c.Path("property_id"), ErrPropertyNotFound)
	if err != nil {
		return err
	}
	changes := PropertyChanges{Type: body.Type, Config: rawConfig(body.Config), DryRun: body.DryRun}
	if body.Name != nil {
		name, err := validName(*body.Name)
		if err != nil {
			return err
		}
		changes.Name = &name
	}
	if body.Position != nil {
		position, err := validPosition(*body.Position)
		if err != nil {
			return err
		}
		changes.Position = &position
	}
	update, err := h.store.UpdateProperty(c.Context(), workspaceID, databaseID, propertyID, actorID, changes,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(update)
}

func (h *routes) deleteProperty(c *httpx.Ctx) error {
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	propertyID, err := childID(c.Path("property_id"), ErrPropertyNotFound)
	if err != nil {
		return err
	}
	if err := h.store.DeleteProperty(c.Context(), workspaceID, databaseID, propertyID, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

type createLinkBody struct {
	HostPageID string  `json:"host_page_id"`
	FromViewID *string `json:"from_view_id"`
}

func (h *routes) createLink(c *httpx.Ctx) error {
	var body createLinkBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	hostPageID, err := id.Parse(body.HostPageID)
	if err != nil {
		return httpx.Validation("host_page_id")
	}
	var fromView *id.ID
	if body.FromViewID != nil {
		parsed, err := id.Parse(*body.FromViewID)
		if err != nil {
			return httpx.Validation("from_view_id")
		}
		fromView = &parsed
	}
	linked, err := h.store.CreateLink(c.Context(), workspaceID, databaseID, actorID, hostPageID, fromView,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(linked)
}

func (h *routes) deleteLink(c *httpx.Ctx) error {
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	linkID, err := childID(c.Path("link_id"), ErrLinkNotFound)
	if err != nil {
		return err
	}
	if err := h.store.DeleteLink(c.Context(), workspaceID, databaseID, linkID, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

type createViewBody struct {
	Name        string           `json:"name"`
	Type        ViewType         `json:"type"`
	Config      *json.RawMessage `json:"config"`
	DuplicateOf *string          `json:"duplicate_of"`
	LinkID      *string          `json:"link_id"`
}

// viewConfig is a sent view config decoded into ViewConfig; any error is 422 config.
func viewConfig(raw *json.RawMessage) (*ViewConfig, error) {
	if raw == nil || string(*raw) == "null" {
		return nil, nil
	}
	var config ViewConfig
	if err := jsonx.Decode(*raw, &config); err != nil {
		return nil, httpx.Validation("config")
	}
	return &config, nil
}

func (h *routes) createView(c *httpx.Ctx) error {
	var body createViewBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	name, err := validName(body.Name)
	if err != nil {
		return err
	}
	input := NewView{Name: name, ViewType: body.Type}
	if input.Config, err = viewConfig(body.Config); err != nil {
		return err
	}
	if body.DuplicateOf != nil {
		source, err := id.Parse(*body.DuplicateOf)
		if err != nil {
			return httpx.Validation("duplicate_of")
		}
		input.DuplicateOf = &source
	}
	if input.Link, err = linkID(body.LinkID); err != nil {
		return err
	}
	view, err := h.store.CreateView(c.Context(), workspaceID, databaseID, actorID, input, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(view)
}

type updateViewBody struct {
	Name     *string          `json:"name"`
	Config   *json.RawMessage `json:"config"`
	Position *int64           `json:"position"`
}

func (h *routes) updateView(c *httpx.Ctx) error {
	var query viewLinkQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	var body updateViewBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewID, err := childID(c.Path("view_id"), ErrViewNotFound)
	if err != nil {
		return err
	}
	var changes ViewChanges
	if body.Name != nil {
		name, err := validName(*body.Name)
		if err != nil {
			return err
		}
		changes.Name = &name
	}
	if changes.Config, err = viewConfig(body.Config); err != nil {
		return err
	}
	if body.Position != nil {
		position, err := validPosition(*body.Position)
		if err != nil {
			return err
		}
		changes.Position = &position
	}
	if changes.Link, err = linkID(query.LinkID); err != nil {
		return err
	}
	view, err := h.store.UpdateView(c.Context(), workspaceID, databaseID, viewID, actorID, changes, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}

func (h *routes) deleteView(c *httpx.Ctx) error {
	var query viewLinkQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewID, err := childID(c.Path("view_id"), ErrViewNotFound)
	if err != nil {
		return err
	}
	link, err := linkID(query.LinkID)
	if err != nil {
		return err
	}
	if err := h.store.DeleteView(c.Context(), workspaceID, databaseID, viewID, link, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}
