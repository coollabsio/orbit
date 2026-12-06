// Package trello is the Trello import: trello/ (client, model, scan, import) and its routes.
package trello

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

// Tolerant models of the Trello REST objects the importer reads, with the field lists that fetch them.
// Every optional field defaults, so an object with fields the token cannot see still decodes. Cards are stored in
// trello_import_items.data_json in this shape (the JSON field names of Trello), with their checklists and comments attached.
//
// A null decodes as the default value for bool and slice fields.

// lenientFloat is a position or number Trello may send as a JSON number or a numeric string; anything
// else is 0. It encodes as a JSON number, like a 64-bit float.
type lenientFloat float64

func (f *lenientFloat) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	*f = 0
	switch {
	case len(data) > 0 && data[0] == '"':
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		if value, err := strconv.ParseFloat(taskimport.TrimSpace(text), 64); err == nil {
			*f = lenientFloat(value)
		}
	case len(data) > 0 && (data[0] == '-' || data[0] >= '0' && data[0] <= '9'):
		if value, err := strconv.ParseFloat(string(data), 64); err == nil {
			*f = lenientFloat(value)
		}
	}
	return nil
}

func (f lenientFloat) MarshalJSON() ([]byte, error) {
	return []byte(jsonx.FormatFloat(float64(f))), nil
}

// value is a JSON value: numbers keep their text and object keys encode sorted.
type value struct{ v any }

func (v *value) UnmarshalJSON(data []byte) error { return jsonx.Decode(data, &v.v) }

func (v value) MarshalJSON() ([]byte, error) { return jsonx.Marshal(v.v) }

// get is Value::get(key) followed by as_str: the string at key of an object.
func (v *value) get(key string) (string, bool) {
	if v == nil {
		return "", false
	}
	object, ok := v.v.(map[string]any)
	if !ok {
		return "", false
	}
	text, ok := object[key].(string)
	return text, ok
}

// has is whether an object has key (Value::get(key).is_some()).
func (v *value) has(key string) bool {
	if v == nil {
		return false
	}
	object, ok := v.v.(map[string]any)
	if !ok {
		return false
	}
	_, ok = object[key]
	return ok
}

type Member struct {
	ID       string  `json:"id"`
	FullName *string `json:"fullName"`
	Username *string `json:"username"`
}

// Display is the name Trello shows: the full name, else the username.
func (m Member) Display() (string, bool) {
	for _, name := range []*string{m.FullName, m.Username} {
		if name != nil && taskimport.TrimSpace(*name) != "" {
			return taskimport.TrimSpace(*name), true
		}
	}
	return "", false
}

const memberFields = "fullName,username"

// Organization is a Trello Workspace (an organization in the API).
type Organization struct {
	ID          string  `json:"id"`
	DisplayName *string `json:"displayName"`
	Name        *string `json:"name"`
}

const organizationFields = "displayName,name"

type Board struct {
	ID             string  `json:"id"`
	Name           *string `json:"name"`
	Closed         bool    `json:"closed"`
	IDOrganization *string `json:"idOrganization"`
}

const boardFields = "name,closed,idOrganization"

// List is a list. With cards=open the scan reads its open cards (ids only).
type List struct {
	ID     string       `json:"id"`
	Name   *string      `json:"name"`
	Closed bool         `json:"closed"`
	Pos    lenientFloat `json:"pos"`
	Cards  []IDRef      `json:"cards"`
}

const listFields = "name,closed,pos"

type IDRef struct {
	ID string `json:"id"`
}

type Label struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
	// Color is green, red_dark, … or nil for a label without color.
	Color *string `json:"color"`
}

const labelFields = "name,color"

// CustomField is a Power-Up custom field definition.
type CustomField struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
	// Kind is text, number, date, checkbox or list.
	Kind    *string             `json:"type"`
	Options []CustomFieldOption `json:"options"`
}

type CustomFieldOption struct {
	ID    string `json:"id"`
	Value *value `json:"value"`
}

// CustomFieldItem is a card's value of a custom field: Value holds text, number, date or checked; a list field sets
// IDValue (an option id) instead.
type CustomFieldItem struct {
	IDCustomField string  `json:"idCustomField"`
	IDValue       *string `json:"idValue"`
	Value         *value  `json:"value"`
}

type Attachment struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
	URL  *string `json:"url"`
	// IsUpload: a file uploaded to Trello (downloaded with the key and token); otherwise a link.
	IsUpload bool    `json:"isUpload"`
	Bytes    *uint64 `json:"bytes"`
}

const attachmentFields = "name,url,isUpload,bytes"

type CheckItem struct {
	Name *string `json:"name"`
	// State is complete or incomplete.
	State *string      `json:"state"`
	Pos   lenientFloat `json:"pos"`
}

type Checklist struct {
	ID         string       `json:"id"`
	Name       *string      `json:"name"`
	IDCard     string       `json:"idCard"`
	Pos        lenientFloat `json:"pos"`
	CheckItems []CheckItem  `json:"checkItems"`
}

const (
	checklistFields = "name,idCard,pos"
	checkItemFields = "name,state,pos"
)

// Comment is a commentCard action, as the importer keeps it on its card.
type Comment struct {
	ID string `json:"id"`
	// Text is markdown.
	Text   string  `json:"text"`
	Date   *string `json:"date"`
	Author *string `json:"author"`
}

// CommentAction is a commentCard action as the API sends it.
type CommentAction struct {
	ID            string      `json:"id"`
	Date          *string     `json:"date"`
	Data          CommentData `json:"data"`
	MemberCreator *Member     `json:"memberCreator"`
}

type CommentData struct {
	Text *string `json:"text"`
	Card *IDRef  `json:"card"`
}

const actionFields = "data,date"

type Card struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
	// Desc is markdown.
	Desc      *string  `json:"desc"`
	Closed    bool     `json:"closed"`
	IDList    string   `json:"idList"`
	IDLabels  []string `json:"idLabels"`
	IDMembers []string `json:"idMembers"`
	// Start and Due are RFC 3339 instants.
	Start            *string           `json:"start"`
	Due              *string           `json:"due"`
	DueComplete      bool              `json:"dueComplete"`
	Pos              lenientFloat      `json:"pos"`
	URL              *string           `json:"url"`
	ShortURL         *string           `json:"shortUrl"`
	DateLastActivity *string           `json:"dateLastActivity"`
	Attachments      []Attachment      `json:"attachments"`
	CustomFieldItems []CustomFieldItem `json:"customFieldItems"`
	// Checklists are filled by the importer from the board's checklists.
	Checklists []Checklist `json:"checklists"`
	// Comments are filled by the importer from the board's comments, oldest first.
	Comments []Comment `json:"comments"`
}

// stored is the card as data_json stores it: empty lists as [] (never null).
func (c Card) stored() Card {
	c.IDLabels = orEmpty(c.IDLabels)
	c.IDMembers = orEmpty(c.IDMembers)
	c.Attachments = orEmpty(c.Attachments)
	c.CustomFieldItems = orEmpty(c.CustomFieldItems)
	checklists := make([]Checklist, len(c.Checklists))
	for i, checklist := range c.Checklists {
		checklist.CheckItems = orEmpty(checklist.CheckItems)
		checklists[i] = checklist
	}
	c.Checklists = checklists
	c.Comments = orEmpty(c.Comments)
	return c
}

func orEmpty[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

const cardFields = "name,desc,closed,idList,idLabels,idMembers,start,due,dueComplete," +
	"pos,url,shortUrl,dateLastActivity"
