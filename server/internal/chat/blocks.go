package chat

// Layout blocks of an integration's message: a header, sections with fields,
// context lines, images, dividers, Markdown and rich text, shown as a card. The shape is a subset of Slack's
// Block Kit, so a Slack payload with these blocks posts as it is. `mrkdwn` text is Orbit Markdown, not Slack's
// mrkdwn.
//
// The types fix the nesting (rich text is at most block > list > section > inline element), so reading
// untrusted blocks needs no depth limit. They are checked once, when they are posted, and stored in this normal
// form.
//
// The error text of a refused payload is the `detail` of the 422, and clients match it. decodeMessageBlock and
// the decode helpers below keep the decoding rules of the old server (Orbit 0.5.1), so that the same payload is
// accepted, refused or normalized the same way, with the same text.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"golang.org/x/net/idna"
)

const (
	maxBlocks         = 50
	maxRichElements   = 50
	maxInlineElements = 100
	// MarkdownMaxChars is the longest text of a markdown block and of a rich text run.
	MarkdownMaxChars   = 4000
	idMaxChars         = 64
	maxFields          = 10
	maxContextElements = 10
	headerMaxChars     = 150
	sectionMaxChars    = 3000
	fieldMaxChars      = 2000
	contextMaxChars    = 2000
	altMaxChars        = 2000
	urlMaxChars        = 2048
	// maxMessageBlocks counts the blocks of one message with the ones made from Slack attachments.
	maxMessageBlocks = 100
	// maxBlocksBytes is the size of the stored JSON of all the blocks of one message.
	maxBlocksBytes       = 48 * 1024
	maxAttachmentFields  = 20
	maxButtons           = 25
	buttonTextMaxChars   = 75
	buttonValueMaxChars  = 2000
	actionIDMaxChars     = 255
	markdownSpecialChars = "\\`*_~[]|#!-"
)

// postableTypes are the block types a payload may post. Others (`input`, `video`, …) are left out.
var postableTypes = []string{"header", "section", "context", "image", "divider", "markdown", "rich_text", "actions"}

var (
	inlineTypes  = []string{"text", "link", "emoji", "user", "channel", "broadcast"}
	contextTypes = []string{"plain_text", "mrkdwn", "image"}
)

// TextKind: `plain_text` shows as it is; `mrkdwn` is Markdown with mention tokens, as a message body.
type TextKind string

const (
	TextPlain  TextKind = "plain_text"
	TextMrkdwn TextKind = "mrkdwn"
)

type BlockText struct {
	Kind TextKind `json:"type"`
	Text string   `json:"text"`
}

// TextStyle is the style of a rich text run. Slack's other keys (`highlight`, `underline`, …) are dropped.
type TextStyle struct {
	Bold   bool `json:"bold,omitempty"`
	Italic bool `json:"italic,omitempty"`
	Strike bool `json:"strike,omitempty"`
	Code   bool `json:"code,omitempty"`
}

type BroadcastRange string

const (
	BroadcastHere    BroadcastRange = "here"
	BroadcastChannel BroadcastRange = "channel"
	// BroadcastEveryone is Slack's workspace-wide broadcast; Orbit treats it as `channel`.
	BroadcastEveryone BroadcastRange = "everyone"
)

type ListStyle string

const (
	ListBullet  ListStyle = "bullet"
	ListOrdered ListStyle = "ordered"
)

type ButtonStyle string

const (
	ButtonPrimary ButtonStyle = "primary"
	ButtonDanger  ButtonStyle = "danger"
)

// ButtonElement is a Block Kit button, the only action element. With URL it
// opens the link. Without one it sends ActionID and Value to the integration. In a section or an actions block
// it encodes with `"type":"button"` first; on its own it has no type.
type ButtonElement struct {
	// Text is `plain_text`, at most 75 characters.
	Text     BlockText `json:"text"`
	ActionID *string   `json:"action_id,omitempty"`
	// URL is an http(s) link the button opens.
	URL   *string      `json:"url,omitempty"`
	Value *string      `json:"value,omitempty"`
	Style *ButtonStyle `json:"style,omitempty"`
}

type taggedButton struct {
	Type string `json:"type"`
	ButtonElement
}

func tagButtons(buttons []ButtonElement) []taggedButton {
	tagged := make([]taggedButton, len(buttons))
	for index, button := range buttons {
		tagged[index] = taggedButton{"button", button}
	}
	return tagged
}

// MessageBlock is one block of a message. Value is one of HeaderBlock, SectionBlock, ActionsBlock,
// ContextBlock, ImageBlock, DividerBlock, MarkdownBlock, RichTextBlock or AttachmentBlock. It encodes as an
// internally tagged object (`"type"` first) and decodes the stored form.
type MessageBlock struct {
	Value BlockValue
}

// BlockValue is a variant of MessageBlock.
type BlockValue interface{ isMessageBlock() }

// HeaderBlock is large bold plain text.
type HeaderBlock struct{ Text BlockText }

// SectionBlock is text, and up to 10 short fields in two columns: at least one of them.
type SectionBlock struct {
	Text   *BlockText
	Fields []BlockText
	// Accessory is a button on the right of the section.
	Accessory *ButtonElement
	// BlockID names the block in a click payload. Orbit makes one (`b0`, `b1`, …) when it is missing.
	BlockID *string
}

// ActionsBlock is a row of up to 25 buttons.
type ActionsBlock struct {
	Elements []ButtonElement
	BlockID  *string
}

// ContextBlock is a line of small text and icons.
type ContextBlock struct{ Elements []ContextElement }

// ImageBlock is an https image.
type ImageBlock struct {
	ImageURL string
	AltText  string
	Title    *BlockText
}

type DividerBlock struct{}

// MarkdownBlock is Orbit Markdown (Slack's standard Markdown block).
type MarkdownBlock struct{ Text string }

// RichTextBlock is styled text: paragraphs, lists, quotes and code blocks.
type RichTextBlock struct{ Elements []RichElement }

// AttachmentBlock is a Slack legacy attachment, cleaned: a box with a colored bar. Texts are Orbit Markdown,
// links http(s) and images https. It is made from a payload's `attachments` only; a payload cannot post it in
// `blocks`.
type AttachmentBlock struct {
	// Color is `#rrggbb`.
	Color *string `json:"color,omitempty"`
	// Pretext is Markdown above the box.
	Pretext    *string `json:"pretext,omitempty"`
	AuthorName *string `json:"author_name,omitempty"`
	AuthorLink *string `json:"author_link,omitempty"`
	AuthorIcon *string `json:"author_icon,omitempty"`
	// Title is plain text.
	Title     *string `json:"title,omitempty"`
	TitleLink *string `json:"title_link,omitempty"`
	// Text is Markdown.
	Text     *string           `json:"text,omitempty"`
	Fields   []AttachmentField `json:"fields,omitempty"`
	ImageURL *string           `json:"image_url,omitempty"`
	ThumbURL *string           `json:"thumb_url,omitempty"`
	// Footer is Markdown.
	Footer     *string `json:"footer,omitempty"`
	FooterIcon *string `json:"footer_icon,omitempty"`
	// TS is Unix seconds, shown after the footer.
	TS *int64 `json:"ts,omitempty"`
	// Fallback is plain text for notifications; not shown in the box.
	Fallback *string `json:"fallback,omitempty"`
}

type AttachmentField struct {
	// Title is plain text.
	Title *string `json:"title,omitempty"`
	// Value is Markdown.
	Value *string `json:"value,omitempty"`
	// Short is half width: two short fields share a row.
	Short bool `json:"short"`
}

func (HeaderBlock) isMessageBlock()     {}
func (SectionBlock) isMessageBlock()    {}
func (ActionsBlock) isMessageBlock()    {}
func (ContextBlock) isMessageBlock()    {}
func (ImageBlock) isMessageBlock()      {}
func (DividerBlock) isMessageBlock()    {}
func (MarkdownBlock) isMessageBlock()   {}
func (RichTextBlock) isMessageBlock()   {}
func (AttachmentBlock) isMessageBlock() {}

func (block MessageBlock) MarshalJSON() ([]byte, error) {
	switch value := block.Value.(type) {
	case HeaderBlock:
		return jsonx.Marshal(struct {
			Type string    `json:"type"`
			Text BlockText `json:"text"`
		}{"header", value.Text})
	case SectionBlock:
		var accessory *taggedButton
		if value.Accessory != nil {
			accessory = &taggedButton{"button", *value.Accessory}
		}
		return jsonx.Marshal(struct {
			Type      string        `json:"type"`
			Text      *BlockText    `json:"text,omitempty"`
			Fields    []BlockText   `json:"fields,omitempty"`
			Accessory *taggedButton `json:"accessory,omitempty"`
			BlockID   *string       `json:"block_id,omitempty"`
		}{"section", value.Text, value.Fields, accessory, value.BlockID})
	case ActionsBlock:
		return jsonx.Marshal(struct {
			Type     string         `json:"type"`
			Elements []taggedButton `json:"elements"`
			BlockID  *string        `json:"block_id,omitempty"`
		}{"actions", tagButtons(value.Elements), value.BlockID})
	case ContextBlock:
		return jsonx.Marshal(struct {
			Type     string           `json:"type"`
			Elements []ContextElement `json:"elements"`
		}{"context", nonNil(value.Elements)})
	case ImageBlock:
		return jsonx.Marshal(struct {
			Type     string     `json:"type"`
			ImageURL string     `json:"image_url"`
			AltText  string     `json:"alt_text"`
			Title    *BlockText `json:"title,omitempty"`
		}{"image", value.ImageURL, value.AltText, value.Title})
	case DividerBlock:
		return []byte(`{"type":"divider"}`), nil
	case MarkdownBlock:
		return jsonx.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{"markdown", value.Text})
	case RichTextBlock:
		return jsonx.Marshal(struct {
			Type     string        `json:"type"`
			Elements []RichElement `json:"elements"`
		}{"rich_text", nonNil(value.Elements)})
	case AttachmentBlock:
		return withTag("attachment", value)
	default:
		return nil, fmt.Errorf("message block %T has no JSON form", block.Value)
	}
}

// UnmarshalJSON reads the stored form.
func (block *MessageBlock) UnmarshalJSON(data []byte) error {
	var value any
	if err := jsonx.Decode(data, &value); err != nil {
		return err
	}
	decoded, err := decodeMessageBlock(value)
	if err != nil {
		return err
	}
	*block = decoded
	return nil
}

// ContextElement is ContextText or ContextImage.
type ContextElement interface{ isContextElement() }

// ContextText is plain text or mrkdwn text, as Kind says.
type ContextText struct {
	Kind TextKind
	Text string
}

type ContextImage struct {
	ImageURL string
	AltText  string
}

func (ContextText) isContextElement()  {}
func (ContextImage) isContextElement() {}

func (element ContextText) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		Type TextKind `json:"type"`
		Text string   `json:"text"`
	}{element.Kind, element.Text})
}

func (element ContextImage) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		Type     string `json:"type"`
		ImageURL string `json:"image_url"`
		AltText  string `json:"alt_text"`
	}{"image", element.ImageURL, element.AltText})
}

// RichInline is one run inside a rich text section, quote or code block: InlineText, InlineLink, InlineEmoji,
// InlineUser, InlineChannel or InlineBroadcast.
type RichInline interface{ isRichInline() }

type InlineText struct {
	Text  string    `json:"text"`
	Style TextStyle `json:"style,omitzero"`
}

// InlineLink is an http(s) or mailto link; without Text it shows the URL.
type InlineLink struct {
	URL   string    `json:"url"`
	Text  *string   `json:"text,omitempty"`
	Style TextStyle `json:"style,omitzero"`
}

// InlineEmoji is a standard or custom emoji by name, without colons.
type InlineEmoji struct {
	Name string `json:"name"`
}

// InlineUser is an Orbit user id.
type InlineUser struct {
	UserID string `json:"user_id"`
}

// InlineChannel is an Orbit channel id.
type InlineChannel struct {
	ChannelID string `json:"channel_id"`
}

type InlineBroadcast struct {
	Range BroadcastRange `json:"range"`
}

func (InlineText) isRichInline()      {}
func (InlineLink) isRichInline()      {}
func (InlineEmoji) isRichInline()     {}
func (InlineUser) isRichInline()      {}
func (InlineChannel) isRichInline()   {}
func (InlineBroadcast) isRichInline() {}

// Each MarshalJSON converts to a local type without methods, so that encoding the fields does not call it again.

func (run InlineText) MarshalJSON() ([]byte, error) {
	type fields InlineText
	return withTag("text", fields(run))
}

func (run InlineLink) MarshalJSON() ([]byte, error) {
	type fields InlineLink
	return withTag("link", fields(run))
}

func (run InlineEmoji) MarshalJSON() ([]byte, error) {
	type fields InlineEmoji
	return withTag("emoji", fields(run))
}

func (run InlineUser) MarshalJSON() ([]byte, error) {
	type fields InlineUser
	return withTag("user", fields(run))
}

func (run InlineChannel) MarshalJSON() ([]byte, error) {
	type fields InlineChannel
	return withTag("channel", fields(run))
}

func (run InlineBroadcast) MarshalJSON() ([]byte, error) {
	type fields InlineBroadcast
	return withTag("broadcast", fields(run))
}

// RichElement is a paragraph-level part of a `rich_text` block: RichTextSection, RichTextList, RichTextQuote or
// RichTextPreformatted (Slack's wire names).
type RichElement interface{ isRichElement() }

type RichTextSection struct{ Elements []RichInline }

type RichTextList struct {
	Style ListStyle
	// Indent is the nesting level, 0 to 8.
	Indent   uint8
	Elements []RichListItem
}

type RichTextQuote struct{ Elements []RichInline }

type RichTextPreformatted struct{ Elements []RichInline }

// RichListItem is an item of a rich text list: one section.
type RichListItem struct{ Elements []RichInline }

func (RichTextSection) isRichElement()      {}
func (RichTextList) isRichElement()         {}
func (RichTextQuote) isRichElement()        {}
func (RichTextPreformatted) isRichElement() {}

type richRuns struct {
	Type     string       `json:"type"`
	Elements []RichInline `json:"elements"`
}

func (element RichTextSection) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(richRuns{"rich_text_section", nonNil(element.Elements)})
}

func (element RichTextQuote) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(richRuns{"rich_text_quote", nonNil(element.Elements)})
}

func (element RichTextPreformatted) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(richRuns{"rich_text_preformatted", nonNil(element.Elements)})
}

func (item RichListItem) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(richRuns{"rich_text_section", nonNil(item.Elements)})
}

func (element RichTextList) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		Type     string         `json:"type"`
		Style    ListStyle      `json:"style"`
		Indent   uint8          `json:"indent"`
		Elements []RichListItem `json:"elements"`
	}{"rich_text_list", element.Style, element.Indent, nonNil(element.Elements)})
}

// withTag encodes value, an object, with `"type":tag` as its first key.
func withTag(tag string, value any) ([]byte, error) {
	body, err := jsonx.Marshal(value)
	if err != nil {
		return nil, err
	}
	head := `{"type":` + strconv.Quote(tag)
	if string(body) == "{}" {
		return []byte(head + "}"), nil
	}
	return append([]byte(head+","), body[1:]...), nil
}

func nonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

// BlocksError is why posted blocks were refused, for the `detail` of the error (`blocks[2].text: …`).
type BlocksError struct{ Detail string }

func (e *BlocksError) Error() string { return e.Detail }

func blockFail(at, problem string) error { return &BlocksError{Detail: at + ": " + problem} }

// rustTrim trims Unicode White_Space at both ends.
func rustTrim(text string) string { return strings.TrimFunc(text, unicode.IsSpace) }

func charCount(text string) int { return utf8.RuneCountInString(text) }

func checkText(text string, max int, at string) error {
	if rustTrim(text) == "" {
		return blockFail(at, "must not be empty")
	}
	if charCount(text) > max {
		return blockFail(at, fmt.Sprintf("must be at most %d characters", max))
	}
	return nil
}

// checkURL accepts an https URL.
func checkURL(url, at string) error {
	if charCount(url) <= urlMaxChars && urlSchemeIs(url, "https") {
		return nil
	}
	return blockFail(at, "must be an https URL")
}

func checkWebLink(url, at string) error {
	if charCount(url) <= urlMaxChars && urlSchemeIs(url, "https", "http") {
		return nil
	}
	return blockFail(at, "must be an http(s) URL")
}

func checkBlock(block MessageBlock, at string) error {
	switch value := block.Value.(type) {
	case HeaderBlock:
		if value.Text.Kind != TextPlain {
			return blockFail(at+".text", "must be plain_text")
		}
		return checkText(value.Text.Text, headerMaxChars, at+".text")
	case SectionBlock:
		if err := checkBlockID(value.BlockID, at); err != nil {
			return err
		}
		if value.Text == nil && len(value.Fields) == 0 {
			return blockFail(at, "needs text or fields")
		}
		if value.Accessory != nil {
			if err := checkAction(*value.Accessory, at+".accessory"); err != nil {
				return err
			}
		}
		if value.Text != nil {
			if err := checkText(value.Text.Text, sectionMaxChars, at+".text"); err != nil {
				return err
			}
		}
		if len(value.Fields) > maxFields {
			return blockFail(at+".fields", "can have at most 10 fields")
		}
		for index, field := range value.Fields {
			if err := checkText(field.Text, fieldMaxChars, fmt.Sprintf("%s.fields[%d]", at, index)); err != nil {
				return err
			}
		}
		return nil
	case ContextBlock:
		if len(value.Elements) == 0 || len(value.Elements) > maxContextElements {
			return blockFail(at+".elements", "must have 1 to 10 elements")
		}
		for index, element := range value.Elements {
			at := fmt.Sprintf("%s.elements[%d]", at, index)
			switch element := element.(type) {
			case ContextText:
				if err := checkText(element.Text, contextMaxChars, at); err != nil {
					return err
				}
			case ContextImage:
				if err := checkURL(element.ImageURL, at+".image_url"); err != nil {
					return err
				}
				if err := checkText(element.AltText, altMaxChars, at+".alt_text"); err != nil {
					return err
				}
			}
		}
		return nil
	case ImageBlock:
		if err := checkURL(value.ImageURL, at+".image_url"); err != nil {
			return err
		}
		if err := checkText(value.AltText, altMaxChars, at+".alt_text"); err != nil {
			return err
		}
		if value.Title != nil {
			return checkText(value.Title.Text, headerMaxChars, at+".title")
		}
		return nil
	case DividerBlock:
		return nil
	case ActionsBlock:
		if err := checkBlockID(value.BlockID, at); err != nil {
			return err
		}
		if len(value.Elements) == 0 || len(value.Elements) > maxButtons {
			return blockFail(at+".elements", "must have 1 to 25 elements")
		}
		for index, element := range value.Elements {
			if err := checkAction(element, fmt.Sprintf("%s.elements[%d]", at, index)); err != nil {
				return err
			}
		}
		return nil
	case AttachmentBlock:
		return checkAttachment(value, at)
	case MarkdownBlock:
		return checkText(value.Text, MarkdownMaxChars, at+".text")
	case RichTextBlock:
		at := at + ".elements"
		if len(value.Elements) == 0 || len(value.Elements) > maxRichElements {
			return blockFail(at, "must have 1 to 50 elements")
		}
		for index, element := range value.Elements {
			at := fmt.Sprintf("%s[%d]", at, index)
			if list, ok := element.(RichTextList); ok {
				if list.Indent > 8 {
					return blockFail(at+".indent", "must be 0 to 8")
				}
				if len(list.Elements) == 0 || len(list.Elements) > maxRichElements {
					return blockFail(at+".elements", "must have 1 to 50 items")
				}
				for itemIndex, item := range list.Elements {
					if err := checkInline(item.Elements, fmt.Sprintf("%s.elements[%d].elements", at, itemIndex)); err != nil {
						return err
					}
				}
				continue
			}
			if err := checkInline(runsOf(element), at+".elements"); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

// runsOf is the runs of a section, quote or code block (nil for a list).
func runsOf(element RichElement) []RichInline {
	switch element := element.(type) {
	case RichTextSection:
		return element.Elements
	case RichTextQuote:
		return element.Elements
	case RichTextPreformatted:
		return element.Elements
	}
	return nil
}

func checkBlockID(blockID *string, at string) error {
	if blockID != nil && charCount(*blockID) > actionIDMaxChars {
		return blockFail(at+".block_id", "must be at most 255 characters")
	}
	return nil
}

func checkAction(button ButtonElement, at string) error {
	if button.Text.Kind != TextPlain {
		return blockFail(at+".text", "must be plain_text")
	}
	if err := checkText(button.Text.Text, buttonTextMaxChars, at+".text"); err != nil {
		return err
	}
	if button.URL != nil {
		if err := checkWebLink(*button.URL, at+".url"); err != nil {
			return err
		}
	}
	if button.Value != nil && charCount(*button.Value) > buttonValueMaxChars {
		return blockFail(at+".value", "must be at most 2000 characters")
	}
	if button.ActionID != nil && charCount(*button.ActionID) > actionIDMaxChars {
		return blockFail(at+".action_id", "must be at most 255 characters")
	}
	return nil
}

func checkAttachment(attachment AttachmentBlock, at string) error {
	if color := attachment.Color; color != nil {
		valid := len(*color) == 7 && (*color)[0] == '#' && strings.Trim((*color)[1:], "0123456789abcdefABCDEF") == ""
		if !valid {
			return blockFail(at+".color", "must be #rrggbb")
		}
	}
	for _, link := range []struct {
		url  *string
		name string
	}{{attachment.AuthorLink, "author_link"}, {attachment.TitleLink, "title_link"}} {
		if link.url != nil {
			if err := checkWebLink(*link.url, at+"."+link.name); err != nil {
				return err
			}
		}
	}
	for _, image := range []struct {
		url  *string
		name string
	}{
		{attachment.AuthorIcon, "author_icon"},
		{attachment.ImageURL, "image_url"},
		{attachment.ThumbURL, "thumb_url"},
		{attachment.FooterIcon, "footer_icon"},
	} {
		if image.url != nil {
			if err := checkURL(*image.url, at+"."+image.name); err != nil {
				return err
			}
		}
	}
	if len(attachment.Fields) > maxAttachmentFields {
		return blockFail(at+".fields", "can have at most 20 fields")
	}
	return nil
}

func checkInline(elements []RichInline, at string) error {
	if len(elements) > maxInlineElements {
		return blockFail(at, "can have at most 100 elements")
	}
	for index, element := range elements {
		at := fmt.Sprintf("%s[%d]", at, index)
		switch run := element.(type) {
		case InlineText:
			// A run may be only spaces or a line break: Slack sends "\n" between lines.
			if run.Text == "" || charCount(run.Text) > MarkdownMaxChars {
				return blockFail(at+".text", "must be 1 to 4000 characters")
			}
		case InlineLink:
			if charCount(run.URL) > urlMaxChars || !urlSchemeIs(run.URL, "https", "http", "mailto") {
				return blockFail(at+".url", "must be an http(s) or mailto URL")
			}
			if run.Text != nil {
				if err := checkText(*run.Text, contextMaxChars, at+".text"); err != nil {
					return err
				}
			}
		case InlineEmoji:
			if err := checkText(run.Name, idMaxChars, at+".name"); err != nil {
				return err
			}
		case InlineUser:
			if err := checkText(run.UserID, idMaxChars, at+".user_id"); err != nil {
				return err
			}
		case InlineChannel:
			if err := checkText(run.ChannelID, idMaxChars, at+".channel_id"); err != nil {
				return err
			}
		}
	}
	return nil
}

// inlineText is the plain text of rich text runs, with Orbit's mention tokens, so a fallback body mentions the
// same people.
func inlineText(elements []RichInline, out *strings.Builder) {
	for _, element := range elements {
		switch run := element.(type) {
		case InlineText:
			out.WriteString(run.Text)
		case InlineLink:
			if run.Text != nil {
				out.WriteString(*run.Text)
			} else {
				out.WriteString(run.URL)
			}
		case InlineEmoji:
			out.WriteString(":" + run.Name + ":")
		case InlineUser:
			out.WriteString("<@" + run.UserID + ">")
		case InlineChannel:
			out.WriteString("<#" + run.ChannelID + ">")
		case InlineBroadcast:
			if run.Range == BroadcastHere {
				out.WriteString("<!here>")
			} else {
				out.WriteString("<!channel>")
			}
		}
	}
}

func richText(elements []RichElement) string {
	var out strings.Builder
	for _, element := range elements {
		if text := out.String(); text != "" && !strings.HasSuffix(text, "\n") {
			out.WriteByte('\n')
		}
		if list, ok := element.(RichTextList); ok {
			for _, item := range list.Elements {
				out.WriteString("- ")
				inlineText(item.Elements, &out)
				out.WriteByte('\n')
			}
			continue
		}
		inlineText(runsOf(element), &out)
	}
	return out.String()
}

// valueType is the string at the key "type" of a value.
func valueType(value any) (string, bool) {
	object, _ := value.(map[string]any)
	kind, ok := object["type"].(string)
	return kind, ok
}

// postable leaves out what Orbit cannot show, as Slack clients do with what they do not know: block types, rich
// text runs and context elements of other types. A `date` run becomes its `fallback` text. It returns false for
// a block of another type. item is not changed.
func postable(item any) (map[string]any, bool) {
	kind, ok := valueType(item)
	if !ok || !slices.Contains(postableTypes, kind) {
		return nil, false
	}
	block := cloneValue(item).(map[string]any)
	keepInline := func(runs any) {
		object, _ := runs.(map[string]any)
		elements, ok := object["elements"].([]any)
		if !ok {
			return
		}
		kept := []any{}
		for _, run := range elements {
			if runType, _ := valueType(run); runType == "date" {
				if fallback, ok := run.(map[string]any)["fallback"].(string); ok {
					run = map[string]any{"type": "text", "text": fallback}
				}
			}
			if runType, ok := valueType(run); ok && slices.Contains(inlineTypes, runType) {
				kept = append(kept, run)
			}
		}
		object["elements"] = kept
	}
	// Only buttons, and only Slack's two button styles ("default" is no style).
	isButton := func(element any) bool {
		elementType, _ := valueType(element)
		return elementType == "button"
	}
	cleanStyle := func(button any) {
		object := button.(map[string]any)
		if style, _ := object["style"].(string); style != "primary" && style != "danger" {
			delete(object, "style")
		}
	}
	switch kind {
	case "actions":
		elements, ok := block["elements"].([]any)
		if !ok {
			return nil, false
		}
		kept := []any{}
		for _, element := range elements {
			if isButton(element) {
				cleanStyle(element)
				kept = append(kept, element)
			}
		}
		if len(kept) == 0 {
			return nil, false
		}
		block["elements"] = kept
	case "section":
		if accessory, present := block["accessory"]; present {
			if isButton(accessory) {
				cleanStyle(accessory)
			} else {
				delete(block, "accessory")
			}
		}
	case "context":
		if elements, ok := block["elements"].([]any); ok {
			kept := []any{}
			for _, element := range elements {
				if elementType, ok := valueType(element); ok && slices.Contains(contextTypes, elementType) {
					kept = append(kept, element)
				}
			}
			block["elements"] = kept
		}
	case "rich_text":
		if elements, ok := block["elements"].([]any); ok {
			for _, element := range elements {
				if elementType, _ := valueType(element); elementType == "rich_text_list" {
					if items, ok := element.(map[string]any)["elements"].([]any); ok {
						for _, item := range items {
							keepInline(item)
						}
					}
				} else {
					keepInline(element)
				}
			}
		}
	}
	return block, true
}

func cloneValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			out[key] = cloneValue(item)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for index, item := range value {
			out[index] = cloneValue(item)
		}
		return out
	}
	return value
}

// toMarkdown turns Slack mrkdwn in text objects into Orbit Markdown. It changes block, which is freshly decoded.
func toMarkdown(block MessageBlock) {
	convert := func(text *BlockText) {
		if text.Kind == TextMrkdwn {
			text.Text = MrkdwnToMarkdown(text.Text, true)
		}
	}
	switch value := block.Value.(type) {
	case SectionBlock:
		if value.Text != nil {
			convert(value.Text)
		}
		for index := range value.Fields {
			convert(&value.Fields[index])
		}
	case ContextBlock:
		for index, element := range value.Elements {
			if text, ok := element.(ContextText); ok && text.Kind == TextMrkdwn {
				text.Text = MrkdwnToMarkdown(text.Text, true)
				value.Elements[index] = text
			}
		}
	}
}

// ParseBlocks reads the `blocks` of a posted payload: checked, without the parts Orbit cannot show (postable).
// Fields Orbit does not use (`emoji`, …) are dropped. A block of a known type that breaks its rules is refused,
// as Slack refuses it, with a *BlocksError.
//
// value is the payload's `blocks` as jsonx.Decode reads it (map[string]any, []any, string, json.Number, bool,
// nil): numbers must stay json.Number so that an error names them as the old server did.
func ParseBlocks(value any) ([]MessageBlock, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, &BlocksError{Detail: "blocks: must be an array"}
	}
	if len(items) > maxBlocks {
		return nil, &BlocksError{Detail: "blocks: a message can have at most 50 blocks"}
	}
	blocks := make([]MessageBlock, 0, len(items))
	for index, item := range items {
		at := fmt.Sprintf("blocks[%d]", index)
		object, ok := postable(item)
		if !ok {
			continue
		}
		block, err := decodeMessageBlock(object)
		if err != nil {
			return nil, blockFail(at, err.Error())
		}
		if err := checkBlock(block, at); err != nil {
			return nil, err
		}
		toMarkdown(block)
		blocks = append(blocks, nameActions(block, index))
	}
	return blocks, nil
}

// nameActions gives a block with buttons, and each of its buttons, the id that a click sends back, when the
// payload has none: `b{block}` and `a{button}`, as positions are stable in a stored message.
func nameActions(block MessageBlock, index int) MessageBlock {
	blank := func(id *string) bool { return id == nil || rustTrim(*id) == "" }
	name := func(blockID **string, buttons []*ButtonElement) {
		if blank(*blockID) {
			*blockID = new(fmt.Sprintf("b%d", index))
		}
		for position, button := range buttons {
			if blank(button.ActionID) {
				button.ActionID = new(fmt.Sprintf("a%d", position))
			}
		}
	}
	switch value := block.Value.(type) {
	case SectionBlock:
		var buttons []*ButtonElement
		if value.Accessory != nil {
			buttons = append(buttons, value.Accessory)
		}
		name(&value.BlockID, buttons)
		return MessageBlock{value}
	case ActionsBlock:
		buttons := make([]*ButtonElement, len(value.Elements))
		for position := range value.Elements {
			buttons[position] = &value.Elements[position]
		}
		name(&value.BlockID, buttons)
		return MessageBlock{value}
	}
	return block
}

// FindButton is the button of a stored message that a click names, or nil. A click carries only these two ids;
// the rest (`value`, `text`) comes from here, so a member cannot change what the integration gets.
func FindButton(blocks []MessageBlock, blockID, actionID string) *ButtonElement {
	for _, block := range blocks {
		var id *string
		var buttons []ButtonElement
		switch value := block.Value.(type) {
		case SectionBlock:
			id = value.BlockID
			if value.Accessory != nil {
				buttons = []ButtonElement{*value.Accessory}
			}
		case ActionsBlock:
			id, buttons = value.BlockID, value.Elements
		default:
			continue
		}
		if id == nil || *id != blockID {
			continue
		}
		for _, button := range buttons {
			if button.ActionID != nil && *button.ActionID == actionID {
				return &button
			}
		}
	}
	return nil
}

// CheckMessageBlocks checks all the blocks of one message, from `blocks` and `attachments` together.
func CheckMessageBlocks(blocks []MessageBlock) error {
	if len(blocks) > maxMessageBlocks {
		return &BlocksError{Detail: "blocks: a message can have at most 100 blocks and attachments"}
	}
	for index, block := range blocks {
		if attachment, ok := block.Value.(AttachmentBlock); ok {
			if err := checkAttachment(attachment, fmt.Sprintf("attachments[%d]", index)); err != nil {
				return err
			}
		}
	}
	if len(blocksToJSON(blocks)) > maxBlocksBytes {
		return &BlocksError{Detail: "blocks: must be at most 48 KiB"}
	}
	return nil
}

// blocksToJSON is the stored JSON of blocks, byte for byte as the stored data has it: U+2028 and U+2029 stay raw
// (Go's encoder escapes them), so the 48 KiB limit counts the same bytes. It is "" when a block has no value.
func blocksToJSON(blocks []MessageBlock) string {
	data, err := jsonx.Marshal(nonNil(blocks))
	if err != nil {
		return ""
	}
	text := string(data)
	if !strings.Contains(text, `\u202`) {
		return text
	}
	var out strings.Builder
	for index := 0; index < len(text); index++ {
		if text[index] != '\\' {
			out.WriteByte(text[index])
			continue
		}
		// Every backslash in JSON text starts an escape, so pairs never overlap. `\u2028` and `\u2029` become
		// the characters U+2028 and U+2029.
		if strings.HasPrefix(text[index:], `\u202`) && index+5 < len(text) && (text[index+5] == '8' || text[index+5] == '9') {
			out.WriteRune(0x2020 + rune(text[index+5]-'0'))
			index += 5
			continue
		}
		out.WriteString(text[index : index+2])
		index++
	}
	return out.String()
}

// FallbackText is the plain text of blocks, for a message posted without `text`: what search, notifications,
// quotes and previews show. At most max characters.
func FallbackText(blocks []MessageBlock, max int) string {
	var lines []string
	for _, block := range blocks {
		switch value := block.Value.(type) {
		case HeaderBlock:
			lines = append(lines, value.Text.Text)
		case SectionBlock:
			if value.Text != nil {
				lines = append(lines, value.Text.Text)
			}
			for _, field := range value.Fields {
				lines = append(lines, field.Text)
			}
		case ContextBlock:
			for _, element := range value.Elements {
				if text, ok := element.(ContextText); ok {
					lines = append(lines, text.Text)
				}
			}
		case ImageBlock:
			if value.Title != nil {
				lines = append(lines, value.Title.Text)
			} else {
				lines = append(lines, value.AltText)
			}
		case MarkdownBlock:
			lines = append(lines, value.Text)
		case AttachmentBlock:
			for _, text := range []*string{value.Fallback, value.Pretext, value.Title, value.Text} {
				if text != nil {
					lines = append(lines, *text)
					break
				}
			}
		case RichTextBlock:
			lines = append(lines, strings.TrimRightFunc(richText(value.Elements), unicode.IsSpace))
		}
		// Buttons name actions, not content; a divider has none.
	}
	return takeChars(strings.Join(lines, "\n"), max)
}

// Slack mrkdwn. parse_blocks needs mrkdwn_to_markdown, so it is here with its helpers.

// Marks of a converted `<…>` token while the emphasis pass runs (private-use characters).
const (
	tokenStart = '\uE000'
	tokenEnd   = '\uE001'
)

func escapeMarkdown(text string) string {
	var out strings.Builder
	for _, character := range text {
		if strings.ContainsRune(markdownSpecialChars, character) || character == '<' || character == '>' {
			out.WriteByte('\\')
		}
		out.WriteRune(character)
	}
	return out.String()
}

// unescapePlain is Slack's three entities, as text.
func unescapePlain(text string) string {
	text = strings.ReplaceAll(text, "&lt;", "<")
	text = strings.ReplaceAll(text, "&gt;", ">")
	return strings.ReplaceAll(text, "&amp;", "&")
}

// unescapeMarkdown is Slack's entities in Markdown: an escaped `<` must not start a mention token.
func unescapeMarkdown(text string) string {
	text = strings.ReplaceAll(text, "&lt;", "\\<")
	text = strings.ReplaceAll(text, "&gt;", "\\>")
	return strings.ReplaceAll(text, "&amp;", "&")
}

// webURL is the trimmed url when it is an http(s) URL.
func webURL(url string) (string, bool) {
	url = rustTrim(url)
	return url, charCount(url) <= urlMaxChars && urlSchemeIs(url, "https", "http")
}

// angleToken is one `<…>` token of Slack mrkdwn as Orbit Markdown: mentions keep Orbit's token form, links
// become Markdown links, and special commands (`!subteam^…`, `!date^…`) show their label.
func angleToken(inner string) string {
	target, rawLabel, hasLabel := strings.Cut(inner, "|")
	label := unescapePlain(rawLabel)
	// Orbit ids stay mention tokens. A Slack id (`U024BE7LH`) names nobody here: its label, or the id itself,
	// shows as text.
	for _, mention := range []struct{ sigil, token string }{{"@", "<@"}, {"#", "<#"}} {
		if ref, ok := strings.CutPrefix(target, mention.sigil); ok {
			if _, err := id.Parse(ref); err == nil {
				return mention.token + ref + ">"
			}
			name := ref
			if hasLabel {
				name = strings.TrimLeft(label, mention.sigil)
			}
			return escapeMarkdown(mention.sigil + name)
		}
	}
	if command, ok := strings.CutPrefix(target, "!"); ok {
		switch command {
		case "here":
			return "<!here>"
		case "channel", "everyone":
			return "<!channel>"
		}
		if hasLabel {
			return escapeMarkdown(label)
		}
		return ""
	}
	target = unescapePlain(target)
	if url, ok := webURL(target); ok {
		// `(`, `)` and spaces would end the Markdown link early.
		url = strings.NewReplacer("(", "%28", ")", "%29", " ", "%20").Replace(url)
		if hasLabel && rustTrim(label) != "" {
			return "[" + escapeMarkdown(label) + "](" + url + ")"
		}
		return "<" + url + ">"
	}
	if address, ok := strings.CutPrefix(target, "mailto:"); ok {
		if hasLabel && label != address {
			return escapeMarkdown(label) + " (" + escapeMarkdown(address) + ")"
		}
		return escapeMarkdown(address)
	}
	if hasLabel {
		return escapeMarkdown(label)
	}
	return escapeMarkdown(target)
}

// isBoundary is a line end or a character that is not alphanumeric.
func isBoundary(character rune, present bool) bool {
	return !present || !(unicode.IsLetter(character) || unicode.IsNumber(character) ||
		unicode.Is(unicode.Other_Alphabetic, character))
}

// emphasisLine turns Slack's single-marker `*bold*` and `~strike~` into Markdown's doubled markers. `_italic_`
// is the same in both; doubled markers that are Markdown already stay.
func emphasisLine(line []rune) string {
	at := func(index int) (rune, bool) {
		if index < 0 || index >= len(line) {
			return 0, false
		}
		return line[index], true
	}
	var out strings.Builder
	for index := 0; index < len(line); {
		marker := line[index]
		previous, hasPrevious := at(index - 1)
		next, hasNext := at(index + 1)
		opens := (marker == '*' || marker == '~') &&
			!(hasPrevious && previous == marker) &&
			!(hasPrevious && previous == '\\') &&
			isBoundary(previous, hasPrevious) &&
			hasNext && next != marker && !unicode.IsSpace(next)
		if opens {
			closeAt := -1
			for candidate := index + 2; candidate < len(line); candidate++ {
				after, hasAfter := at(candidate + 1)
				if line[candidate] == marker &&
					!unicode.IsSpace(line[candidate-1]) &&
					line[candidate-1] != marker &&
					!(hasAfter && after == marker) &&
					isBoundary(after, hasAfter) {
					closeAt = candidate
					break
				}
			}
			if closeAt >= 0 {
				out.WriteRune(marker)
				out.WriteRune(marker)
				out.WriteString(string(line[index+1 : closeAt]))
				out.WriteRune(marker)
				out.WriteRune(marker)
				index = closeAt + 1
				continue
			}
		}
		out.WriteRune(marker)
		index++
	}
	return out.String()
}

// convertText converts text outside code: tokens, entities, then emphasis (format) or escaping (!format).
func convertText(text string, format bool) string {
	var tokens []string
	var plain strings.Builder
	rest := text
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			break
		}
		plain.WriteString(rest[:start])
		after := rest[start+1:]
		if end := strings.IndexAny(after, "><\n"); end >= 0 && after[end] == '>' {
			plain.WriteRune(tokenStart)
			plain.WriteString(strconv.Itoa(len(tokens)))
			plain.WriteRune(tokenEnd)
			tokens = append(tokens, angleToken(after[:end]))
			rest = after[end+1:]
		} else {
			// A lone `<`: Slack would have sent `&lt;`.
			plain.WriteString("&lt;")
			rest = after
		}
	}
	plain.WriteString(rest)
	var converted string
	if format {
		var out strings.Builder
		for _, line := range strings.SplitAfter(unescapeMarkdown(plain.String()), "\n") {
			out.WriteString(emphasisLine([]rune(line)))
		}
		converted = out.String()
	} else {
		converted = unescapeMarkdown(escapeMarkdownKeepingTokens(plain.String()))
	}
	return restoreTokens(converted, tokens)
}

// escapeMarkdownKeepingTokens escapes Markdown but leaves the token marks and entities (`&lt;`) for the next
// steps.
func escapeMarkdownKeepingTokens(text string) string {
	var out strings.Builder
	for _, character := range text {
		if strings.ContainsRune(markdownSpecialChars, character) || character == '>' {
			out.WriteByte('\\')
		}
		out.WriteRune(character)
	}
	return out.String()
}

func restoreTokens(text string, tokens []string) string {
	var out strings.Builder
	rest := text
	for {
		start := strings.IndexRune(rest, tokenStart)
		if start < 0 {
			break
		}
		out.WriteString(rest[:start])
		after := rest[start+utf8.RuneLen(tokenStart):]
		end := strings.IndexRune(after, tokenEnd)
		if end < 0 {
			// A start mark without an end mark (the sender's own text) stays as it is.
			rest = rest[start:]
			break
		}
		// An unsigned number: digits with an optional leading '+'.
		if at, err := strconv.ParseUint(strings.TrimPrefix(after[:end], "+"), 10, 64); err == nil &&
			at < uint64(len(tokens)) {
			out.WriteString(tokens[at])
		}
		rest = after[end+utf8.RuneLen(tokenEnd):]
	}
	out.WriteString(rest)
	return out.String()
}

// MrkdwnToMarkdown is Slack mrkdwn as Orbit Markdown: `*bold*`, `~strike~`, `<url|label>`, `<@user>`,
// `<!here>` and `&amp;`/`&lt;`/`&gt;`. Code (“ ` “ and “ ``` “) keeps its text. With format off (Slack's
// `"mrkdwn": false`) the text shows as it is, links and mentions still work. Markdown that is not Slack syntax
// (`**bold**`, `[label](url)`) stays as it is.
func MrkdwnToMarkdown(text string, format bool) string {
	var out strings.Builder
	for fenceIndex, fenced := range strings.Split(text, "```") {
		if fenceIndex > 0 {
			out.WriteString("```")
		}
		if fenceIndex%2 == 1 {
			out.WriteString(unescapePlain(fenced))
			continue
		}
		pieces := strings.Split(fenced, "`")
		// An odd backtick has no partner: the text after it is not code.
		balanced := len(pieces)%2 == 1
		for index, piece := range pieces {
			if index > 0 {
				out.WriteByte('`')
			}
			if index%2 == 1 && (balanced || index+1 < len(pieces)) {
				out.WriteString(unescapePlain(piece))
			} else {
				out.WriteString(convertText(piece, format))
			}
		}
	}
	return out.String()
}

// URL checks: the WHATWG parser without a base accepts or refuses, for the
// three schemes these checks allow. Only success matters here, so nothing is serialized. The host parsers
// follow custompages/httpsurl.go, the full version for the https path.

// urlSchemeIs reports whether the WHATWG parser accepts input and its scheme is one of schemes (http, https or
// mailto). For https the URL then always has a host.
func urlSchemeIs(input string, schemes ...string) bool {
	input = strings.TrimFunc(input, func(r rune) bool { return r <= ' ' })
	input = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, input)
	scheme, rest, ok := urlScheme(input)
	if !ok || !slices.Contains(schemes, scheme) {
		return false
	}
	switch scheme {
	case "http", "https":
		// special authority ignore slashes state
		return urlAuthority(strings.TrimLeft(rest, `/\`), true)
	case "mailto":
		// A non-special URL has an authority only after "//"; an opaque path never fails.
		if after, ok := strings.CutPrefix(rest, "//"); ok {
			return urlAuthority(after, false)
		}
		return true
	}
	return false
}

// urlScheme is the scheme state: an ASCII letter, then letters, digits, +, - and ., up to ':'; lower-cased.
func urlScheme(input string) (string, string, bool) {
	if input == "" || !isASCIIAlpha(input[0]) {
		return "", "", false
	}
	for index := 0; index < len(input); index++ {
		c := input[index]
		switch {
		case c == ':':
			return strings.ToLower(input[:index]), input[index+1:], true
		case isASCIIAlpha(c) || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.':
		default:
			return "", "", false
		}
	}
	return "", "", false
}

func isASCIIAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// urlAuthority checks the userinfo, host and port that start rest.
// The path, query and fragment after them never fail.
func urlAuthority(rest string, special bool) bool {
	delimiters := "/?#"
	if special {
		delimiters = `/?#\`
	}
	authorityEnd := strings.IndexAny(rest, delimiters)
	if authorityEnd < 0 {
		authorityEnd = len(rest)
	}
	credentials := false
	if at := strings.LastIndexByte(rest[:authorityEnd], '@'); at >= 0 {
		userinfo := rest[:at]
		rest = rest[at+1:]
		if at == 0 && rest != "" && strings.ContainsRune(delimiters, rune(rest[0])) {
			return false
		}
		credentials = userinfo != "" && userinfo != ":"
	}
	hostEnd := len(rest)
	inBrackets := false
	for index := 0; index < len(rest); index++ {
		c := rest[index]
		if c == ':' && !inBrackets || strings.IndexByte(delimiters, c) >= 0 {
			hostEnd = index
			break
		}
		switch c {
		case '[':
			inBrackets = true
		case ']':
			inBrackets = false
		}
	}
	host := rest[:hostEnd]
	rest = rest[hostEnd:]
	switch {
	case special:
		if host == "" || !validSpecialHost(host) {
			return false
		}
	case host == "":
		// An empty host of a non-special URL is no host: then it can have no port and no credentials.
		if strings.HasPrefix(rest, ":") || credentials {
			return false
		}
	case !validOpaqueHost(host):
		return false
	}
	if port, ok := strings.CutPrefix(rest, ":"); ok {
		value := 0
		for port != "" && port[0] >= '0' && port[0] <= '9' {
			value = value*10 + int(port[0]-'0')
			if value > 65535 {
				return false
			}
			port = port[1:]
		}
		if port != "" && !strings.ContainsRune(`/\?#`, rune(port[0])) {
			return false
		}
	}
	return true
}

// validSpecialHost is the WHATWG host parser for a special URL.
func validSpecialHost(input string) bool {
	if strings.HasPrefix(input, "[") {
		return strings.HasSuffix(input, "]") && len(input) >= 2 && validIPv6(input[1:len(input)-1])
	}
	domain, ok := domainToASCII(percentDecode(input))
	if !ok || domain == "" {
		return false
	}
	if endsInANumber(domain) {
		return validIPv4(domain)
	}
	return true
}

// validOpaqueHost is the WHATWG opaque host parser: an IPv6 address in brackets, or no forbidden host code point.
func validOpaqueHost(input string) bool {
	if strings.HasPrefix(input, "[") {
		return strings.HasSuffix(input, "]") && len(input) >= 2 && validIPv6(input[1:len(input)-1])
	}
	return !strings.ContainsAny(input, "\x00\t\n\r #/:<>?@[\\]^|")
}

func percentDecode(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	out := make([]byte, 0, len(text))
	for index := 0; index < len(text); index++ {
		if text[index] == '%' && index+2 < len(text) && isHex(text[index+1]) && isHex(text[index+2]) {
			value, _ := strconv.ParseUint(text[index+1:index+3], 16, 8)
			out = append(out, byte(value))
			index += 2
			continue
		}
		out = append(out, text[index])
	}
	return string(out)
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

// urlIDNA is the WHATWG "domain to ASCII" profile (UTS 46 non-transitional, CheckHyphens=false, CheckBidi and
// CheckJoiners on, no DNS length check), as custompages/httpsurl.go sets it.
var urlIDNA = idna.New(
	idna.MapForLookup(),
	idna.Transitional(false),
	idna.CheckHyphens(false),
	idna.CheckJoiners(true),
	idna.BidiRule(),
	idna.StrictDomainName(false),
	idna.VerifyDNSLength(false),
)

// domainToASCII is the IDNA domain-to-ASCII conversion of the WHATWG URL parser.
func domainToASCII(domain string) (string, bool) {
	if !utf8.ValidString(domain) {
		return "", false
	}
	ascii := true
	for index := 0; index < len(domain); index++ {
		if domain[index] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	punycode := false
	for _, label := range strings.Split(domain, ".") {
		if len(label) >= 4 && strings.EqualFold(label[:4], "xn--") {
			punycode = true
			// idna refuses a Punycode label that ends with a hyphen before decoding it ("xn--" alone included).
			if strings.HasSuffix(label, "-") {
				return "", false
			}
		}
	}
	if ascii && !punycode {
		lower := strings.ToLower(domain)
		return lower, !forbiddenDomain(lower)
	}
	out, err := urlIDNA.ToASCII(domain)
	if err != nil || forbiddenDomain(out) {
		return "", false
	}
	return out, true
}

// forbiddenDomain reports a forbidden domain code point: C0 controls, space, DEL and %#/:<>?@[\]^|.
func forbiddenDomain(domain string) bool {
	for _, r := range domain {
		if r <= ' ' || r == 0x7f || strings.ContainsRune("%#/:<>?@[\\]^|", r) {
			return true
		}
	}
	return false
}

// endsInANumber is the WHATWG ends-in-a-number checker.
func endsInANumber(domain string) bool {
	parts := strings.Split(domain, ".")
	last := parts[len(parts)-1]
	if last == "" {
		if len(parts) == 1 {
			return false
		}
		last = parts[len(parts)-2]
	}
	if last != "" && strings.Trim(last, "0123456789") == "" {
		return true
	}
	_, _, ok := ipv4Number(last)
	return ok
}

// ipv4Number parses one part of an IPv4 address; overflow is a value that does not fit a u32.
func ipv4Number(input string) (value uint32, overflow bool, ok bool) {
	if input == "" {
		return 0, false, false
	}
	radix := 10
	if strings.HasPrefix(input, "0x") || strings.HasPrefix(input, "0X") {
		input, radix = input[2:], 16
	} else if len(input) >= 2 && input[0] == '0' {
		input, radix = input[1:], 8
	}
	if input == "" {
		return 0, false, true
	}
	for index := 0; index < len(input); index++ {
		c := input[index]
		valid := radix == 8 && c >= '0' && c <= '7' || radix == 10 && c >= '0' && c <= '9' || radix == 16 && isHex(c)
		if !valid {
			return 0, false, false
		}
	}
	number, err := strconv.ParseUint(input, radix, 32)
	if err != nil {
		return 0, true, true
	}
	return uint32(number), false, true
}

// validIPv4 is the WHATWG IPv4 parser.
func validIPv4(input string) bool {
	parts := strings.Split(input, ".")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 || len(parts) == 0 {
		return false
	}
	numbers := make([]uint32, 0, len(parts))
	for _, part := range parts {
		number, overflow, ok := ipv4Number(part)
		if !ok || overflow {
			return false
		}
		numbers = append(numbers, number)
	}
	last := numbers[len(numbers)-1]
	if uint64(last) > uint64(math.MaxUint32)>>(8*uint(len(numbers)-1)) {
		return false
	}
	for _, number := range numbers[:len(numbers)-1] {
		if number > 255 {
			return false
		}
	}
	return true
}

// validIPv6 is the WHATWG IPv6 parser.
func validIPv6(text string) bool {
	input := []byte(text)
	n := len(input)
	if n < 2 {
		return false
	}
	pointer, compress, index := 0, -1, 0
	if input[0] == ':' {
		if input[1] != ':' {
			return false
		}
		index, pointer, compress = 2, 1, 1
	}
	isIPv4 := false
	for index < n {
		if pointer == 8 {
			return false
		}
		if input[index] == ':' {
			if compress >= 0 {
				return false
			}
			index++
			pointer++
			compress = pointer
			continue
		}
		start := index
		end := min(n, start+4)
		for index < end && isHex(input[index]) {
			index++
		}
		if index < n {
			switch input[index] {
			case '.':
				if index == start || pointer > 6 {
					return false
				}
				index = start
				isIPv4 = true
			case ':':
				index++
				if index == n {
					return false
				}
			default:
				return false
			}
		}
		if isIPv4 {
			break
		}
		pointer++
	}
	if isIPv4 {
		if pointer > 6 {
			return false
		}
		seen := 0
		for index < n {
			if seen > 0 {
				if seen < 4 && input[index] == '.' {
					index++
				} else {
					return false
				}
			}
			piece := -1
			for index < n && input[index] >= '0' && input[index] <= '9' {
				digit := int(input[index] - '0')
				switch piece {
				case -1:
					piece = digit
				case 0:
					return false
				default:
					piece = piece*10 + digit
					if piece > 255 {
						return false
					}
				}
				index++
			}
			if piece < 0 {
				return false
			}
			seen++
			if seen == 2 || seen == 4 {
				pointer++
			}
		}
		if seen != 4 {
			return false
		}
	}
	if index < n {
		return false
	}
	return compress >= 0 || pointer == 8
}

// Decoding as the old server did. Values come from jsonx.Decode. A struct reads a map (keys in sorted order: the first bad field wins, then the first missing one) or a sequence (fields by
// position); unknown keys are ignored. An internally tagged enum reads its tag from `"type"`, or from the first
// item of a sequence; a tag may also be a variant index.

func decodeMessageBlock(value any) (MessageBlock, error) {
	variant, content, err := decodeTag(value, "internally tagged enum MessageBlock",
		[]string{"header", "section", "actions", "context", "image", "divider", "markdown", "rich_text", "attachment"})
	if err != nil {
		return MessageBlock{}, err
	}
	expecting := func(name string) string { return "struct variant MessageBlock::" + name }
	switch variant {
	case 0:
		var block HeaderBlock
		err = decodeStruct(content, expecting("Header"), []structField{
			{"text", false, func(v any) (err error) { block.Text, err = decodeBlockText(v); return }},
		})
		return MessageBlock{block}, err
	case 1:
		var block SectionBlock
		err = decodeStruct(content, expecting("Section"), []structField{
			{"text", true, func(v any) (err error) { block.Text, err = decodeOption(v, decodeBlockText); return }},
			{"fields", true, func(v any) (err error) { block.Fields, err = decodeSeq(v, decodeBlockText); return }},
			{"accessory", true, func(v any) (err error) { block.Accessory, err = decodeOption(v, decodeAction); return }},
			{"block_id", true, func(v any) (err error) { block.BlockID, err = decodeOption(v, decodeString); return }},
		})
		return MessageBlock{block}, err
	case 2:
		var block ActionsBlock
		err = decodeStruct(content, expecting("Actions"), []structField{
			{"elements", false, func(v any) (err error) { block.Elements, err = decodeSeq(v, decodeAction); return }},
			{"block_id", true, func(v any) (err error) { block.BlockID, err = decodeOption(v, decodeString); return }},
		})
		return MessageBlock{block}, err
	case 3:
		var block ContextBlock
		err = decodeStruct(content, expecting("Context"), []structField{
			{"elements", false, func(v any) (err error) {
				block.Elements, err = decodeSeq(v, decodeContextElement)
				return
			}},
		})
		return MessageBlock{block}, err
	case 4:
		var block ImageBlock
		err = decodeStruct(content, expecting("Image"), []structField{
			{"image_url", false, func(v any) (err error) { block.ImageURL, err = decodeString(v); return }},
			{"alt_text", false, func(v any) (err error) { block.AltText, err = decodeString(v); return }},
			{"title", true, func(v any) (err error) { block.Title, err = decodeOption(v, decodeBlockText); return }},
		})
		return MessageBlock{block}, err
	case 5:
		// A unit variant ignores the other keys.
		return MessageBlock{DividerBlock{}}, nil
	case 6:
		var block MarkdownBlock
		err = decodeStruct(content, expecting("Markdown"), []structField{
			{"text", false, func(v any) (err error) { block.Text, err = decodeString(v); return }},
		})
		return MessageBlock{block}, err
	case 7:
		var block RichTextBlock
		err = decodeStruct(content, expecting("RichText"), []structField{
			{"elements", false, func(v any) (err error) { block.Elements, err = decodeSeq(v, decodeRichElement); return }},
		})
		return MessageBlock{block}, err
	default:
		block, err := decodeAttachment(content)
		return MessageBlock{block}, err
	}
}

func decodeBlockText(value any) (BlockText, error) {
	var text BlockText
	err := decodeStruct(value, "struct BlockText", []structField{
		{"type", false, func(v any) error {
			kind, err := decodeUnitEnum(v, "plain_text", "mrkdwn")
			text.Kind = TextKind(kind)
			return err
		}},
		{"text", false, func(v any) (err error) { text.Text, err = decodeString(v); return }},
	})
	return text, err
}

func decodeTextStyle(value any) (TextStyle, error) {
	var style TextStyle
	err := decodeStruct(value, "struct TextStyle", []structField{
		{"bold", true, func(v any) (err error) { style.Bold, err = decodeBool(v); return }},
		{"italic", true, func(v any) (err error) { style.Italic, err = decodeBool(v); return }},
		{"strike", true, func(v any) (err error) { style.Strike, err = decodeBool(v); return }},
		{"code", true, func(v any) (err error) { style.Code, err = decodeBool(v); return }},
	})
	return style, err
}

func decodeAction(value any) (ButtonElement, error) {
	_, content, err := decodeTag(value, "internally tagged enum ActionElement", []string{"button"})
	if err != nil {
		return ButtonElement{}, err
	}
	var button ButtonElement
	err = decodeStruct(content, "struct ButtonElement", []structField{
		{"text", false, func(v any) (err error) { button.Text, err = decodeBlockText(v); return }},
		{"action_id", true, func(v any) (err error) { button.ActionID, err = decodeOption(v, decodeString); return }},
		{"url", true, func(v any) (err error) { button.URL, err = decodeOption(v, decodeString); return }},
		{"value", true, func(v any) (err error) { button.Value, err = decodeOption(v, decodeString); return }},
		{"style", true, func(v any) error {
			style, err := decodeOption(v, func(v any) (string, error) { return decodeUnitEnum(v, "primary", "danger") })
			if style != nil {
				button.Style = new(ButtonStyle(*style))
			}
			return err
		}},
	})
	return button, err
}

func decodeContextElement(value any) (ContextElement, error) {
	variant, content, err := decodeTag(value, "internally tagged enum ContextElement",
		[]string{"plain_text", "mrkdwn", "image"})
	if err != nil {
		return nil, err
	}
	if variant == 2 {
		var image ContextImage
		err := decodeStruct(content, "struct variant ContextElement::Image", []structField{
			{"image_url", false, func(v any) (err error) { image.ImageURL, err = decodeString(v); return }},
			{"alt_text", false, func(v any) (err error) { image.AltText, err = decodeString(v); return }},
		})
		return image, err
	}
	text := ContextText{Kind: TextPlain}
	name := "PlainText"
	if variant == 1 {
		text.Kind, name = TextMrkdwn, "Mrkdwn"
	}
	err = decodeStruct(content, "struct variant ContextElement::"+name, []structField{
		{"text", false, func(v any) (err error) { text.Text, err = decodeString(v); return }},
	})
	return text, err
}

func decodeRichInline(value any) (RichInline, error) {
	variant, content, err := decodeTag(value, "internally tagged enum RichInline",
		[]string{"text", "link", "emoji", "user", "channel", "broadcast"})
	if err != nil {
		return nil, err
	}
	expecting := func(name string) string { return "struct variant RichInline::" + name }
	style := func(target *TextStyle) structField {
		return structField{"style", true, func(v any) (err error) { *target, err = decodeTextStyle(v); return }}
	}
	switch variant {
	case 0:
		var run InlineText
		err = decodeStruct(content, expecting("Text"), []structField{
			{"text", false, func(v any) (err error) { run.Text, err = decodeString(v); return }},
			style(&run.Style),
		})
		return run, err
	case 1:
		var run InlineLink
		err = decodeStruct(content, expecting("Link"), []structField{
			{"url", false, func(v any) (err error) { run.URL, err = decodeString(v); return }},
			{"text", true, func(v any) (err error) { run.Text, err = decodeOption(v, decodeString); return }},
			style(&run.Style),
		})
		return run, err
	case 2:
		var run InlineEmoji
		err = decodeStruct(content, expecting("Emoji"), []structField{
			{"name", false, func(v any) (err error) { run.Name, err = decodeString(v); return }},
		})
		return run, err
	case 3:
		var run InlineUser
		err = decodeStruct(content, expecting("User"), []structField{
			{"user_id", false, func(v any) (err error) { run.UserID, err = decodeString(v); return }},
		})
		return run, err
	case 4:
		var run InlineChannel
		err = decodeStruct(content, expecting("Channel"), []structField{
			{"channel_id", false, func(v any) (err error) { run.ChannelID, err = decodeString(v); return }},
		})
		return run, err
	default:
		var run InlineBroadcast
		err = decodeStruct(content, expecting("Broadcast"), []structField{
			{"range", false, func(v any) error {
				broadcast, err := decodeUnitEnum(v, "here", "channel", "everyone")
				run.Range = BroadcastRange(broadcast)
				return err
			}},
		})
		return run, err
	}
}

func decodeRichElement(value any) (RichElement, error) {
	variant, content, err := decodeTag(value, "internally tagged enum RichElement",
		[]string{"rich_text_section", "rich_text_list", "rich_text_quote", "rich_text_preformatted"})
	if err != nil {
		return nil, err
	}
	var runs []RichInline
	runsField := structField{"elements", false, func(v any) (err error) { runs, err = decodeSeq(v, decodeRichInline); return }}
	switch variant {
	case 0:
		err = decodeStruct(content, "struct variant RichElement::RichTextSection", []structField{runsField})
		return RichTextSection{runs}, err
	case 1:
		var list RichTextList
		err = decodeStruct(content, "struct variant RichElement::RichTextList", []structField{
			{"style", false, func(v any) error {
				style, err := decodeUnitEnum(v, "bullet", "ordered")
				list.Style = ListStyle(style)
				return err
			}},
			{"indent", true, func(v any) (err error) { list.Indent, err = decodeU8(v); return }},
			{"elements", false, func(v any) (err error) { list.Elements, err = decodeSeq(v, decodeRichListItem); return }},
		})
		return list, err
	case 2:
		err = decodeStruct(content, "struct variant RichElement::RichTextQuote", []structField{runsField})
		return RichTextQuote{runs}, err
	default:
		err = decodeStruct(content, "struct variant RichElement::RichTextPreformatted", []structField{runsField})
		return RichTextPreformatted{runs}, err
	}
}

func decodeRichListItem(value any) (RichListItem, error) {
	_, content, err := decodeTag(value, "internally tagged enum RichListItem", []string{"rich_text_section"})
	if err != nil {
		return RichListItem{}, err
	}
	var item RichListItem
	err = decodeStruct(content, "struct variant RichListItem::RichTextSection", []structField{
		{"elements", false, func(v any) (err error) { item.Elements, err = decodeSeq(v, decodeRichInline); return }},
	})
	return item, err
}

func decodeAttachment(value any) (AttachmentBlock, error) {
	var block AttachmentBlock
	text := func(name string, target **string) structField {
		return structField{name, true, func(v any) (err error) { *target, err = decodeOption(v, decodeString); return }}
	}
	err := decodeStruct(value, "struct AttachmentBlock", []structField{
		text("color", &block.Color),
		text("pretext", &block.Pretext),
		text("author_name", &block.AuthorName),
		text("author_link", &block.AuthorLink),
		text("author_icon", &block.AuthorIcon),
		text("title", &block.Title),
		text("title_link", &block.TitleLink),
		text("text", &block.Text),
		{"fields", true, func(v any) (err error) { block.Fields, err = decodeSeq(v, decodeAttachmentField); return }},
		text("image_url", &block.ImageURL),
		text("thumb_url", &block.ThumbURL),
		text("footer", &block.Footer),
		text("footer_icon", &block.FooterIcon),
		{"ts", true, func(v any) (err error) { block.TS, err = decodeOption(v, decodeI64); return }},
		text("fallback", &block.Fallback),
	})
	return block, err
}

func decodeAttachmentField(value any) (AttachmentField, error) {
	var field AttachmentField
	err := decodeStruct(value, "struct AttachmentField", []structField{
		{"title", true, func(v any) (err error) { field.Title, err = decodeOption(v, decodeString); return }},
		{"value", true, func(v any) (err error) { field.Value, err = decodeOption(v, decodeString); return }},
		{"short", true, func(v any) (err error) { field.Short, err = decodeBool(v); return }},
	})
	return field, err
}

// structField is one field of a struct, in declaration order. defaulted means a missing
// value keeps the zero value.
type structField struct {
	name      string
	defaulted bool
	decode    func(any) error
}

func decodeStruct(value any, expecting string, fields []structField) error {
	switch value := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		seen := make(map[string]bool, len(fields))
		for _, key := range keys {
			for _, field := range fields {
				if field.name == key {
					if err := field.decode(value[key]); err != nil {
						return err
					}
					seen[key] = true
				}
			}
		}
		for _, field := range fields {
			if !seen[field.name] && !field.defaulted {
				return fmt.Errorf("missing field `%s`", field.name)
			}
		}
		return nil
	case []any:
		for index, field := range fields {
			if index < len(value) {
				if err := field.decode(value[index]); err != nil {
					return err
				}
			} else if !field.defaulted {
				return invalidLength(index, fmt.Sprintf("%s with %s", expecting, elementCount(len(fields))))
			}
		}
		if len(value) > len(fields) {
			return invalidLength(len(value), elementCount(len(fields))+" in sequence")
		}
		return nil
	}
	return invalidType(value, expecting)
}

func elementCount(count int) string {
	if count == 1 {
		return "1 element"
	}
	return fmt.Sprintf("%d elements", count)
}

// decodeTag reads the tag of an internally tagged enum: the index of its variant, and the rest of the value.
func decodeTag(value any, expecting string, variants []string) (int, any, error) {
	switch value := value.(type) {
	case map[string]any:
		tag, present := value["type"]
		if !present {
			return 0, nil, errors.New("missing field `type`")
		}
		variant, err := decodeVariant(tag, variants)
		if err != nil {
			return 0, nil, err
		}
		content := make(map[string]any, len(value)-1)
		for key, item := range value {
			if key != "type" {
				content[key] = item
			}
		}
		return variant, content, nil
	case []any:
		if len(value) == 0 {
			return 0, nil, errors.New("missing field `type`")
		}
		variant, err := decodeVariant(value[0], variants)
		return variant, value[1:], err
	}
	return 0, nil, invalidType(value, expecting)
}

// decodeVariant reads a variant identifier: its name, or its index.
func decodeVariant(value any, variants []string) (int, error) {
	switch tag := value.(type) {
	case string:
		if index := slices.Index(variants, tag); index >= 0 {
			return index, nil
		}
		return 0, unknownVariant(tag, variants)
	case json.Number:
		if number := classifyNumber(tag); number.kind == numberU64 {
			if number.u < uint64(len(variants)) {
				return int(number.u), nil
			}
			return 0, fmt.Errorf("invalid value: integer `%d`, expected variant index 0 <= i < %d", number.u, len(variants))
		}
	}
	return 0, invalidType(value, "variant identifier")
}

// decodeUnitEnum reads an enum of unit variants: a name, or a map of one name to null.
func decodeUnitEnum(value any, variants ...string) (string, error) {
	switch value := value.(type) {
	case string:
		if slices.Contains(variants, value) {
			return value, nil
		}
		return "", unknownVariant(value, variants)
	case map[string]any:
		if len(value) != 1 {
			return "", errors.New("invalid value: map, expected map with a single key")
		}
		for name, content := range value {
			if !slices.Contains(variants, name) {
				return "", unknownVariant(name, variants)
			}
			if content != nil {
				return "", invalidType(content, "unit")
			}
			return name, nil
		}
	}
	return "", invalidType(value, "string or map")
}

func unknownVariant(name string, variants []string) error {
	quoted := make([]string, len(variants))
	for index, variant := range variants {
		quoted[index] = "`" + variant + "`"
	}
	var expected string
	switch len(quoted) {
	case 0:
		return fmt.Errorf("unknown variant `%s`, there are no variants", name)
	case 1:
		expected = quoted[0]
	case 2:
		expected = quoted[0] + " or " + quoted[1]
	default:
		expected = "one of " + strings.Join(quoted, ", ")
	}
	return fmt.Errorf("unknown variant `%s`, expected %s", name, expected)
}

func decodeOption[T any](value any, decode func(any) (T, error)) (*T, error) {
	if value == nil {
		return nil, nil
	}
	decoded, err := decode(value)
	if err != nil {
		return nil, err
	}
	return &decoded, nil
}

func decodeSeq[T any](value any, decode func(any) (T, error)) ([]T, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, invalidType(value, "a sequence")
	}
	out := make([]T, 0, len(items))
	for _, item := range items {
		decoded, err := decode(item)
		if err != nil {
			return nil, err
		}
		out = append(out, decoded)
	}
	return out, nil
}

func decodeString(value any) (string, error) {
	if text, ok := value.(string); ok {
		return text, nil
	}
	return "", invalidType(value, "a string")
}

func decodeBool(value any) (bool, error) {
	if flag, ok := value.(bool); ok {
		return flag, nil
	}
	return false, invalidType(value, "a boolean")
}

func decodeU8(value any) (uint8, error) {
	if text, ok := value.(json.Number); ok {
		switch number := classifyNumber(text); number.kind {
		case numberU64:
			if number.u <= math.MaxUint8 {
				return uint8(number.u), nil
			}
			return 0, fmt.Errorf("invalid value: integer `%d`, expected u8", number.u)
		case numberI64:
			return 0, fmt.Errorf("invalid value: integer `%d`, expected u8", number.i)
		}
	}
	return 0, invalidType(value, "u8")
}

func decodeI64(value any) (int64, error) {
	if text, ok := value.(json.Number); ok {
		switch number := classifyNumber(text); number.kind {
		case numberU64:
			if number.u <= math.MaxInt64 {
				return int64(number.u), nil
			}
			return 0, fmt.Errorf("invalid value: integer `%d`, expected i64", number.u)
		case numberI64:
			return number.i, nil
		}
	}
	return 0, invalidType(value, "i64")
}

func invalidType(value any, expected string) error {
	return fmt.Errorf("invalid type: %s, expected %s", serdeUnexpected(value), expected)
}

func invalidLength(length int, expected string) error {
	return fmt.Errorf("invalid length %d, expected %s", length, expected)
}

type numberKind int

const (
	numberU64 numberKind = iota
	numberI64
	numberF64
)

type jsonNumber struct {
	kind numberKind
	u    uint64
	i    int64
	f    float64
}

// classifyNumber is how a number is read into a JSON value: a non-negative integer that fits u64, a
// negative one that fits i64, else f64 (-0 included).
func classifyNumber(text json.Number) jsonNumber {
	literal := string(text)
	if !strings.ContainsAny(literal, ".eE") {
		if strings.HasPrefix(literal, "-") {
			if value, err := strconv.ParseInt(literal, 10, 64); err == nil && value != 0 {
				return jsonNumber{kind: numberI64, i: value}
			}
		} else if value, err := strconv.ParseUint(literal, 10, 64); err == nil {
			return jsonNumber{kind: numberU64, u: value}
		}
	}
	value, _ := strconv.ParseFloat(literal, 64)
	return jsonNumber{kind: numberF64, f: value}
}

// serdeUnexpected names a value in a decode error, as the old server worded it.
func serdeUnexpected(value any) string {
	switch value := value.(type) {
	case nil:
		return "null"
	case bool:
		return fmt.Sprintf("boolean `%t`", value)
	case string:
		return "string " + rustDebugString(value)
	case []any:
		return "sequence"
	case map[string]any:
		return "map"
	case json.Number:
		switch number := classifyNumber(value); number.kind {
		case numberU64:
			return fmt.Sprintf("integer `%d`", number.u)
		case numberI64:
			return fmt.Sprintf("integer `%d`", number.i)
		default:
			return "floating point `" + formatZmij(number.f) + "`"
		}
	case float64:
		return "floating point `" + formatZmij(value) + "`"
	}
	return fmt.Sprintf("%v", value)
}

// formatZmij is the zmij text of a finite f64 (the old server formatted floats with zmij): fixed notation
// when the decimal exponent is -5 to 15 (`1000000000000000.0`, `0.00001`), else `1e+16`, `1.5e-7`.
func formatZmij(value float64) string {
	if value == 0 {
		if math.Signbit(value) {
			return "-0.0"
		}
		return "0.0"
	}
	sign := ""
	if value < 0 {
		sign, value = "-", -value
	}
	mantissa, exponentText, _ := strings.Cut(strconv.FormatFloat(value, 'e', -1, 64), "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	exponent, _ := strconv.Atoi(exponentText)
	switch {
	case exponent < -5 || exponent > 15:
		out := digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		if exponent >= 0 {
			return sign + out + "e+" + strconv.Itoa(exponent)
		}
		return sign + out + "e" + strconv.Itoa(exponent)
	case len(digits)-1 <= exponent:
		return sign + digits + strings.Repeat("0", exponent-(len(digits)-1)) + ".0"
	case exponent >= 0:
		return sign + digits[:exponent+1] + "." + digits[exponent+1:]
	default:
		return sign + "0." + strings.Repeat("0", -exponent-1) + digits
	}
}

// rustDebugString is a string in the debug form of the old error texts: quoted, with `\"`, `\\`, `\n`, `\r`, `\t`, `\0`,
// and `\u{…}` for characters that are not printable or that extend a grapheme.
func rustDebugString(text string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, character := range text {
		switch character {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		case 0:
			out.WriteString(`\0`)
		default:
			if rustEscapesInDebug(character) {
				fmt.Fprintf(&out, `\u{%x}`, character)
			} else {
				out.WriteRune(character)
			}
		}
	}
	out.WriteByte('"')
	return out.String()
}

// rustEscapesInDebug is a grapheme extender, or a character that core::unicode::printable does not print:
// controls, format characters, surrogates, private use, unassigned, line and paragraph separators, and spaces
// other than ' '.
func rustEscapesInDebug(character rune) bool {
	// Go's tables (a later Unicode) count the halfwidth sound marks U+FF9E and U+FF9F as grapheme extenders;
	// the old server's do not, and its error text prints them.
	if character == 0xFF9E || character == 0xFF9F {
		return false
	}
	if unicode.In(character, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend) {
		return true
	}
	if character == ' ' {
		return false
	}
	if unicode.In(character, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Zs, unicode.Zl, unicode.Zp) {
		return true
	}
	return !unicode.In(character, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S)
}
