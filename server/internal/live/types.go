// Package live is the live socket of a workspace: one WebSocket for each
// open tab, which carries what changed as it changes. Chat is its first topic; mail and workspaces publish too.
//
//   - events.go: the numbered events in live_events: one sequence per workspace, and the newest ones for a
//     client that reconnects to any server.
//   - hub.go: the connections of this server, who is online, and the delivery of events.
//   - cluster/: the servers of one Postgres database.
//
// The socket route (GET /api/v1/workspaces/{workspace_id}/live) is in the chat package: it needs chat's
// access rules.
//
// Frames from the server are JSON text, with sorted keys:
//   - {"epoch":…,"presence":[…],"seq":…,"type":"hello"}: always the first frame.
//   - {"event":{…},"seq":…,"topic":…}: an event; seq grows by one for each event of the workspace.
//   - {"event":{…},"topic":…}: a signal that is not kept (typing, presence).
//   - {"type":"resync"}, {"type":"ping"}.
package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Recipients is who an event is for (JSON: tag "to", content "users").
type Recipients struct {
	To    RecipientsKind
	Users []id.ID
}

type RecipientsKind string

const (
	// ToWorkspace: every workspace member. Guests are left out: they only get the events of their own
	// conversations.
	ToWorkspace RecipientsKind = "workspace"
	// ToWorkspaceExcept: every workspace member but Users; guests are left out too.
	ToWorkspaceExcept RecipientsKind = "workspace_except"
	ToUsers           RecipientsKind = "users"
)

func Workspace() Recipients { return Recipients{To: ToWorkspace} }
func WorkspaceExcept(users ...id.ID) Recipients {
	return Recipients{To: ToWorkspaceExcept, Users: nonNil(users)}
}
func Users(users ...id.ID) Recipients { return Recipients{To: ToUsers, Users: nonNil(users)} }

func nonNil(users []id.ID) []id.ID {
	if users == nil {
		return []id.ID{}
	}
	return users
}

// Includes is whether the event reaches userID.
func (r Recipients) Includes(userID id.ID, guest bool) bool {
	switch r.To {
	case ToWorkspace:
		return !guest
	case ToWorkspaceExcept:
		return !guest && !slices.Contains(r.Users, userID)
	default:
		return slices.Contains(r.Users, userID)
	}
}

func (r Recipients) MarshalJSON() ([]byte, error) {
	if r.To == ToWorkspace {
		return []byte(`{"to":"workspace"}`), nil
	}
	return jsonx.Marshal(struct {
		To    RecipientsKind `json:"to"`
		Users []id.ID        `json:"users"`
	}{r.To, nonNil(r.Users)})
}

func (r *Recipients) UnmarshalJSON(data []byte) error {
	var raw struct {
		To    RecipientsKind `json:"to"`
		Users *[]id.ID       `json:"users"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	switch raw.To {
	case ToWorkspace:
		*r = Workspace()
	case ToWorkspaceExcept, ToUsers:
		if raw.Users == nil {
			return fmt.Errorf("recipients %q without users", raw.To)
		}
		*r = Recipients{To: raw.To, Users: nonNil(*raw.Users)}
	default:
		return fmt.Errorf("unknown recipients %q", raw.To)
	}
	return nil
}

// NewEvent is an event to number and keep.
type NewEvent struct {
	Recipients Recipients
	Topic      string
	// Event is any value that encodes to the event's JSON; its keys are sorted in the frame.
	Event any
}

// Presence is the presence a user sets for themselves. A user without a
// connection is offline whatever they set; invisible shows them as offline to everybody else.
type Presence string

const (
	PresenceOnline    Presence = "online"
	PresenceIdle      Presence = "idle"
	PresenceDnd       Presence = "dnd"
	PresenceInvisible Presence = "invisible"
)

func (p *Presence) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch Presence(text) {
	case PresenceOnline, PresenceIdle, PresenceDnd, PresenceInvisible:
		*p = Presence(text)
		return nil
	}
	return fmt.Errorf("unknown presence %q", text)
}

// UserStatus is a user's presence and custom status, the same in every workspace.
// The zero value is not valid JSON-wise; use DefaultStatus.
type UserStatus struct {
	Presence  Presence          `json:"presence"`
	Emoji     *string           `json:"emoji"`
	Text      *string           `json:"text"`
	ExpiresAt *timestamp.Millis `json:"expires_at"`
}

// DefaultStatus is UserStatus::default(): online, no custom status.
func DefaultStatus() UserStatus { return UserStatus{Presence: PresenceOnline} }

func (s *UserStatus) UnmarshalJSON(data []byte) error {
	type plain UserStatus
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	value := plain{Presence: PresenceOnline}
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	*s = UserStatus(value)
	return nil
}

// At is the status without a custom status that ended before now.
func (s UserStatus) At(now timestamp.Millis) UserStatus {
	if s.ExpiresAt != nil && *s.ExpiresAt <= now {
		s.Emoji, s.Text, s.ExpiresAt = nil, nil, nil
	}
	return s
}

func (s UserStatus) equal(o UserStatus) bool {
	return s.Presence == o.Presence && eqPtr(s.Emoji, o.Emoji) && eqPtr(s.Text, o.Text) && eqPtr(s.ExpiresAt, o.ExpiresAt)
}

func eqPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Canonical encodes v as compact JSON, without HTML escaping, with object keys sorted.
func Canonical(v any) (json.RawMessage, error) {
	raw, err := jsonx.Marshal(v)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return jsonx.Marshal(value)
}

func mustCanonical(v any) string {
	raw, err := Canonical(v)
	if err != nil {
		panic(fmt.Sprintf("live frame: %v", err))
	}
	return string(raw)
}

// frameText is {"event":…,"topic":…}.
func frameText(topic string, event any) string {
	return mustCanonical(map[string]any{"topic": topic, "event": event})
}
