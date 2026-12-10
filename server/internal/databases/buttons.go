package databases

// Button properties (spec P3 item 15, D-P3-6). A button stores no value: its config lists up to
// MaxButtonActions data actions, and a press runs the server actions (set_values on the pressed row, add_row to
// this or another database) in one transaction, so a failed action rolls back every earlier one. open_url runs on
// the client after the server actions.
//
// Action values are sent as in PATCH …/rows/{row_id}/values, with placeholders resolved at the press: "me" in a
// person value, "today" and "now" as a date (or as its start), and, in add_row only, "this_row" (the pressed
// row's id, for a relation) and a string under the title property (the new row's title). Values of properties
// that no longer exist are skipped, so a deleted property does not break the button.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	MaxButtonActions = 5
	maxConfirmChars  = 500
	// maxButtonTitleChars: a row title, as POST …/rows takes it.
	maxButtonTitleChars = 500
)

// ButtonConfig is a button property's config.
type ButtonConfig struct {
	// What the button shows, at most 200 characters; empty shows the property name.
	Label string `json:"label"`
	// Run in order on a press, at most 5, with at most one open_url.
	Actions []ButtonAction `json:"actions"`
	// A question the client asks before the press runs (at most 500 characters).
	Confirm *string `json:"confirm"`
}

// ButtonAction is set_values (Values), add_row (DatabaseID, Values) or open_url (URL).
type ButtonAction struct {
	Type       string
	DatabaseID id.ID
	// Values by property id (lowercase), the JSON values as sent (numbers as json.Number).
	Values map[string]any
	URL    string
}

func (a ButtonAction) MarshalJSON() ([]byte, error) {
	values := a.Values
	if values == nil {
		values = map[string]any{}
	}
	switch a.Type {
	case "set_values":
		return jsonx.Marshal(map[string]any{"type": a.Type, "values": values})
	case "add_row":
		return jsonx.Marshal(map[string]any{"type": a.Type, "database_id": a.DatabaseID, "values": values})
	}
	return jsonx.Marshal(map[string]any{"type": a.Type, "url": a.URL})
}

var errButtonAction = errors.New("invalid button action")

// UnmarshalJSON reads one action as an internally tagged variant that rejects unknown fields.
func (a *ButtonAction) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return errButtonAction
	}
	var kind string
	if err := json.Unmarshal(fields["type"], &kind); err != nil {
		return errButtonAction
	}
	allowed := map[string][]string{"set_values": {"type", "values"}, "add_row": {"type", "database_id", "values"},
		"open_url": {"type", "url"}}[kind]
	if allowed == nil {
		return errButtonAction
	}
	for key := range fields {
		known := false
		for _, name := range allowed {
			known = known || name == key
		}
		if !known {
			return errButtonAction
		}
	}
	out := ButtonAction{Type: kind}
	values := func(required bool) error {
		raw, ok := fields["values"]
		if !ok {
			if required {
				return errButtonAction
			}
			out.Values = map[string]any{}
			return nil
		}
		var decoded map[string]json.RawMessage
		if err := json.Unmarshal(raw, &decoded); err != nil || decoded == nil {
			return errButtonAction
		}
		out.Values = make(map[string]any, len(decoded))
		for key, text := range decoded {
			propertyID, err := id.Parse(key)
			if err != nil {
				return errButtonAction
			}
			var value any
			if err := jsonx.Decode(text, &value); err != nil {
				return errButtonAction
			}
			out.Values[propertyID.String()] = value
		}
		return nil
	}
	switch kind {
	case "set_values":
		if err := values(true); err != nil {
			return err
		}
	case "add_row":
		raw, ok := fields["database_id"]
		if !ok || json.Unmarshal(raw, &out.DatabaseID) != nil || bytes.Equal(raw, []byte("null")) {
			return errButtonAction
		}
		if err := values(false); err != nil {
			return err
		}
	case "open_url":
		raw, ok := fields["url"]
		if !ok || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &out.URL) != nil {
			return errButtonAction
		}
	}
	*a = out
	return nil
}

// seqAsObject is a JSON array read as a struct from a sequence: its items are the fields in
// declaration order (fields past the end take their defaults). Anything else stays as it is; an array longer than
// names becomes an object with an unknown field, so it fails as an invalid length.
func seqAsObject(raw json.RawMessage, names ...string) json.RawMessage {
	var items []json.RawMessage
	if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '[' || json.Unmarshal(raw, &items) != nil {
		return raw
	}
	object := make(map[string]json.RawMessage, len(items))
	for i, item := range items {
		name := "\x00extra"
		if i < len(names) {
			name = names[i]
		}
		object[name] = item
	}
	out, _ := json.Marshal(object)
	return out
}

func defaultButtonConfig() ButtonConfig { return ButtonConfig{Actions: []ButtonAction{}} }

// parseButtonConfig parses a stored or sent config; errors name the field path.
func parseButtonConfig(config json.RawMessage) (ButtonConfig, error) {
	var input struct {
		Label   string         `json:"label" default:""`
		Actions []ButtonAction `json:"actions" default:""`
		Confirm *string        `json:"confirm"`
	}
	if err := httpx.DecodeStrict(seqAsObject(config, "label", "actions", "confirm"), &input); err != nil {
		return ButtonConfig{}, fieldError("config")
	}
	out := ButtonConfig{Label: strings.TrimFunc(input.Label, isRustWhitespace), Actions: input.Actions}
	if out.Actions == nil {
		out.Actions = []ButtonAction{}
	}
	if utf8.RuneCountInString(out.Label) > MaxNameChars {
		return ButtonConfig{}, fieldError("config.label")
	}
	if input.Confirm != nil {
		if text := strings.TrimFunc(*input.Confirm, isRustWhitespace); text != "" {
			out.Confirm = &text
		}
	}
	if out.Confirm != nil && utf8.RuneCountInString(*out.Confirm) > maxConfirmChars {
		return ButtonConfig{}, fieldError("config.confirm")
	}
	if len(out.Actions) > MaxButtonActions {
		return ButtonConfig{}, fieldError("config.actions")
	}
	urls := 0
	for index, action := range out.Actions {
		at := func(field string) error { return fieldError(fmt.Sprintf("config.actions[%d].%s", index, field)) }
		switch action.Type {
		case "set_values", "add_row":
			if len(action.Values) > MaxCellItems {
				return ButtonConfig{}, at("values")
			}
		default:
			urls++
			if urls > 1 || !validURL(action.URL) {
				return ButtonConfig{}, at("url")
			}
		}
	}
	return out, nil
}

// ButtonPress is what a press did.
type ButtonPress struct {
	// The pressed row after the actions.
	Row DatabaseRow `json:"row"`
	// The rows that add_row actions made, in action order.
	CreatedRows []CreatedRow `json:"created_rows"`
	// The open_url action's URL, for the client to open.
	OpenURL *string `json:"open_url,omitempty"`
}

type CreatedRow struct {
	DatabaseID id.ID       `json:"database_id"`
	Row        DatabaseRow `json:"row"`
}

// press is what the placeholders of a press stand for.
type press struct {
	actorID id.ID
	rowID   id.ID
	today   string
	now     string
}

// resolve is values with placeholders resolved, for the properties that still exist, in property id order. In
// add_row (adding), "this_row" is the pressed row and the title property's string is returned as the title.
func (p press) resolve(properties []Property, values map[string]any, adding bool) (*string, []RawValue) {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var title *string
	resolved := make([]RawValue, 0, len(values))
	for _, key := range keys {
		propertyID := id.MustParse(key)
		property := findProperty(properties, propertyID)
		if property == nil {
			continue
		}
		raw := values[key]
		if adding && property.Kind.Type == TypeTitle {
			if text, ok := raw.(string); ok {
				trimmed := takeChars(strings.TrimFunc(text, isRustWhitespace), maxButtonTitleChars)
				title = &trimmed
			} else {
				resolved = append(resolved, RawValue{PropertyID: propertyID, Value: raw})
			}
			continue
		}
		resolved = append(resolved, RawValue{PropertyID: propertyID, Value: p.value(property.Kind, raw, adding)})
	}
	return title, resolved
}

func (p press) value(kind PropertyKind, raw any, adding bool) any {
	if adding && raw == "this_row" {
		return []any{p.rowID.String()}
	}
	switch kind.Type {
	case TypePerson:
		me := p.actorID.String()
		switch value := raw.(type) {
		case string:
			if value == "me" {
				return []any{me}
			}
		case []any:
			seen := map[string]bool{}
			out := []any{}
			for _, item := range value {
				if item == "me" {
					item = me
				}
				text, _ := jsonx.Marshal(item)
				if !seen[string(text)] {
					seen[string(text)] = true
					out = append(out, item)
				}
			}
			return out
		}
		return raw
	case TypeDate:
		point := func(value any) (string, bool) {
			switch value {
			case "today":
				return p.today, true
			case "now":
				return p.now, true
			}
			return "", false
		}
		if start, ok := point(raw); ok {
			return map[string]any{"start": start, "end": nil}
		}
		if object, ok := raw.(map[string]any); ok {
			copied := make(map[string]any, len(object))
			for key, value := range object {
				copied[key] = value
			}
			for _, key := range []string{"start", "end"} {
				if value, ok := point(copied[key]); ok {
					copied[key] = value
				}
			}
			return copied
		}
	}
	return raw
}

// utcMoment is YYYY-MM-DDTHH:MM:SSZ of now.
func utcMoment(now timestamp.Millis) string {
	seconds := floorDiv(int64(now), 1000) % 86_400
	if seconds < 0 {
		seconds += 86_400
	}
	return fmt.Sprintf("%sT%02d:%02d:%02dZ", utcToday(now), seconds/3600, seconds/60%60, seconds%60)
}

// inAction is the error of action index, its field path prefixed with the action.
func inAction(index int, err error) error {
	var invalid *InvalidError
	if errors.As(err, &invalid) {
		return fieldError(fmt.Sprintf("actions[%d].%s", index, invalid.Field))
	}
	return err
}

// PressButton runs the server actions of button propertyID on row rowID in one transaction. today (YYYY-MM-DD,
// the caller's local day) is what "today" means; the UTC day when nil. It needs access to this database and to
// each add_row target (else ErrNotFound, and nothing is written).
func (s *Store) PressButton(ctx context.Context, workspaceID, databaseID, rowID, propertyID, actorID id.ID,
	today *string, requestID string, now timestamp.Millis) (ButtonPress, error) {
	day := utcToday(now)
	if today != nil {
		point, ok := ParseDatePoint(*today)
		if !ok || point.Moment {
			return ButtonPress{}, fieldError("today")
		}
		day = point.Text
	}
	p := press{actorID: actorID, rowID: rowID, today: day, now: utcMoment(now)}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ButtonPress{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return ButtonPress{}, err
	}
	if err := requireRow(ctx, tx, databaseID, rowID); err != nil {
		return ButtonPress{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return ButtonPress{}, err
	}
	button := findProperty(properties, propertyID)
	if button == nil || button.Kind.Type != TypeButton {
		return ButtonPress{}, ErrPropertyNotFound
	}
	changed := []string{}
	created := []CreatedRow{}
	var openURL *string
	for index, action := range button.Kind.Button.Actions {
		switch action.Type {
		case "set_values":
			_, input := p.resolve(properties, action.Values, false)
			parsed, err := parseValues(ctx, tx, workspaceID, properties, input)
			if err != nil {
				return ButtonPress{}, inAction(index, err)
			}
			if err := writeValues(ctx, tx, workspaceID, rowID, parsed, actorID, now); err != nil {
				return ButtonPress{}, err
			}
			for _, value := range parsed {
				changed = append(changed, value.PropertyID.String())
			}
		case "add_row":
			targetProperties := properties
			if action.DatabaseID != databaseID {
				if _, err := open(ctx, tx, workspaceID, action.DatabaseID, actorID); err != nil {
					return ButtonPress{}, err
				}
				if targetProperties, err = propertiesInTx(ctx, tx, action.DatabaseID); err != nil {
					return ButtonPress{}, err
				}
			}
			title, input := p.resolve(targetProperties, action.Values, true)
			row := NewRow{Values: input}
			if title != nil {
				row.Title = *title
			}
			made, err := insertRowInTx(ctx, tx, id.New(), workspaceID, action.DatabaseID, actorID, row, nil,
				requestID, now)
			if err != nil {
				return ButtonPress{}, inAction(index, err)
			}
			created = append(created, CreatedRow{DatabaseID: action.DatabaseID, Row: made})
		default:
			url := action.URL
			openURL = &url
		}
	}
	if len(changed) > 0 {
		if err := refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchOne(rowID)); err != nil {
			return ButtonPress{}, err
		}
	}
	createdIDs := make([]string, len(created))
	for i, row := range created {
		createdIDs[i] = row.Row.ID.String()
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.button_pressed", databaseID, map[string]any{
		"row_id": rowID.String(), "property_id": propertyID.String(), "property_ids": changed,
		"created_row_ids": createdIDs}, requestID, now); err != nil {
		return ButtonPress{}, err
	}
	stored := queueComputedIfNeeded(ctx, tx, now)
	if len(changed) > 0 {
		stored = storeRowValues(ctx, tx, workspaceID, databaseID, []id.ID{rowID}, now)
	}
	if stored != nil {
		return ButtonPress{}, stored
	}
	row, err := singleRow(ctx, tx, UTCScope(workspaceID, actorID), databaseID, rowID)
	if err != nil {
		return ButtonPress{}, err
	}
	if err := tx.Commit(); err != nil {
		return ButtonPress{}, err
	}
	return ButtonPress{Row: row, CreatedRows: created, OpenURL: openURL}, nil
}
