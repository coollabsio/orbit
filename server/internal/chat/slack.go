package chat

// slack.go is what makes an incoming webhook a
// drop-in for a Slack one. Legacy `attachments` become attachment blocks, and values Slack would accept but Orbit
// cannot show are cut or left out instead of refusing the message.

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// maxAttachments is the attachments in one payload, as Slack allows.
	maxAttachments           = 100
	attachmentTextMaxChars   = 3000
	attachmentLineMaxChars   = 250
	fieldValueMaxChars       = 2000
	slackURLMaxChars         = 2048
	slackEmojiNameMaxChars   = 64
	attachmentFieldsPerBlock = 20
)

// cut is at most max characters; a longer text ends with "…".
func cut(text string, max int) string {
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	return takeChars(text, max-1) + "…"
}

// httpsURL is an https URL with a host, trimmed, or false.
func httpsURL(url string) (string, bool) {
	url = rustTrim(url)
	if utf8.RuneCountInString(url) > slackURLMaxChars || !urlSchemeIs(url, "https") {
		return "", false
	}
	return url, true
}

// emojiName is icon_emoji (`:ghost:`, `:+1::skin-tone-2:`) as an emoji name, or false if it is none.
func emojiName(value string) (string, bool) {
	name, _, _ := strings.Cut(strings.Trim(rustTrim(value), ":"), "::")
	if name == "" || utf8.RuneCountInString(name) > slackEmojiNameMaxChars {
		return "", false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_+-'", c)) {
			return "", false
		}
	}
	return name, true
}

// slackColor is a Slack color (`good`, `warning`, `danger`, `#36a64f`, `36a64f`, `#3a6`) as `#rrggbb`.
func slackColor(value string) (string, bool) {
	value = rustTrim(value)
	switch value {
	case "good":
		return "#2eb67d", true
	case "warning":
		return "#ecb22e", true
	case "danger":
		return "#e01e5a", true
	}
	hex := strings.TrimLeft(value, "#")
	for _, c := range hex {
		if !isHex(byte(c)) || c > 0x7f {
			return "", false
		}
	}
	switch len(hex) {
	case 6:
		return "#" + asciiLower(hex), true
	case 3:
		var doubled strings.Builder
		for i := 0; i < 3; i++ {
			doubled.WriteByte(hex[i])
			doubled.WriteByte(hex[i])
		}
		return "#" + asciiLower(doubled.String()), true
	}
	return "", false
}

// slackField and slackAttachment are the Slack field and attachment of a payload: a missing field is empty, unknown fields are ignored.
type slackField struct {
	title, value *string
	short        bool
}

type slackAttachment struct {
	fallback, color, pretext, authorName, authorLink, authorIcon, title, titleLink, text *string
	fields                                                                               []slackField
	imageURL, thumbURL, footer, footerIcon                                               *string
	ts, blocks                                                                           any
}

func decodeSlackField(value any) (slackField, error) {
	var field slackField
	err := decodeStruct(value, "struct SlackField", []structField{
		{"title", true, func(v any) (err error) { field.title, err = decodeOption(v, decodeString); return }},
		{"value", true, func(v any) (err error) { field.value, err = decodeOption(v, decodeString); return }},
		{"short", true, func(v any) (err error) { field.short, err = decodeBool(v); return }},
	})
	return field, err
}

func decodeSlackAttachment(value any) (slackAttachment, error) {
	var a slackAttachment
	text := func(name string, target **string) structField {
		return structField{name, true, func(v any) (err error) { *target, err = decodeOption(v, decodeString); return }}
	}
	raw := func(name string, target *any) structField {
		return structField{name, true, func(v any) error { *target = v; return nil }}
	}
	err := decodeStruct(value, "struct SlackAttachment", []structField{
		text("fallback", &a.fallback),
		text("color", &a.color),
		text("pretext", &a.pretext),
		text("author_name", &a.authorName),
		text("author_link", &a.authorLink),
		text("author_icon", &a.authorIcon),
		text("title", &a.title),
		text("title_link", &a.titleLink),
		text("text", &a.text),
		{"fields", true, func(v any) (err error) { a.fields, err = decodeSeq(v, decodeSlackField); return }},
		text("image_url", &a.imageURL),
		text("thumb_url", &a.thumbURL),
		text("footer", &a.footer),
		text("footer_icon", &a.footerIcon),
		raw("ts", &a.ts),
		raw("blocks", &a.blocks),
	})
	return a, err
}

func slackMarkdown(text *string, max int) *string {
	if text == nil || rustTrim(*text) == "" {
		return nil
	}
	return new(cut(MrkdwnToMarkdown(*text, true), max))
}

func slackPlain(text *string, max int) *string {
	if text == nil || rustTrim(*text) == "" {
		return nil
	}
	return new(cut(unescapePlain(*text), max))
}

func optionalURL(url *string, check func(string) (string, bool)) *string {
	if url == nil {
		return nil
	}
	if cleaned, ok := check(*url); ok {
		return &cleaned
	}
	return nil
}

// saturatingI64 is a float to int64 conversion: toward zero, saturating, NaN is 0.
func saturatingI64(value float64) int64 {
	switch {
	case math.IsNaN(value):
		return 0
	case value >= math.MaxInt64:
		return math.MaxInt64
	case value <= math.MinInt64:
		return math.MinInt64
	}
	return int64(value)
}

// rustParseF64 parses a float as the stored data needs it: decimal and exponent forms, inf, infinity and nan in any case. Go would also
// take hex floats and underscores; this does not.
func rustParseF64(text string) (float64, bool) {
	if strings.ContainsAny(text, "xX_") {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		if numError, ok := err.(*strconv.NumError); ok && numError.Err == strconv.ErrRange {
			return value, true
		}
		return 0, false
	}
	return value, true
}

func attachmentBlock(a slackAttachment) AttachmentBlock {
	fields := []AttachmentField{}
	for index, field := range a.fields {
		if index == attachmentFieldsPerBlock {
			break
		}
		cleaned := AttachmentField{
			Title: slackPlain(field.title, attachmentLineMaxChars),
			Value: slackMarkdown(field.value, fieldValueMaxChars),
			Short: field.short,
		}
		if cleaned.Title != nil || cleaned.Value != nil {
			fields = append(fields, cleaned)
		}
	}
	var ts *int64
	switch value := a.ts.(type) {
	case json.Number:
		if seconds, ok := rustParseF64(string(value)); ok {
			ts = new(saturatingI64(seconds))
		}
	case string:
		if seconds, ok := rustParseF64(value); ok {
			ts = new(saturatingI64(seconds))
		}
	}
	block := AttachmentBlock{
		Pretext:    slackMarkdown(a.pretext, attachmentTextMaxChars),
		AuthorName: slackPlain(a.authorName, attachmentLineMaxChars),
		AuthorLink: optionalURL(a.authorLink, webURL),
		AuthorIcon: optionalURL(a.authorIcon, httpsURL),
		Title:      slackPlain(a.title, attachmentLineMaxChars),
		TitleLink:  optionalURL(a.titleLink, webURL),
		Text:       slackMarkdown(a.text, attachmentTextMaxChars),
		Fields:     fields,
		ImageURL:   optionalURL(a.imageURL, httpsURL),
		ThumbURL:   optionalURL(a.thumbURL, httpsURL),
		Footer:     slackMarkdown(a.footer, attachmentLineMaxChars),
		FooterIcon: optionalURL(a.footerIcon, httpsURL),
		TS:         ts,
		Fallback:   slackPlain(a.fallback, attachmentTextMaxChars),
	}
	block.Color = optionalURL(a.color, slackColor)
	return block
}

// AttachmentBlocks is Slack's legacy `attachments` as blocks: each one an attachment block, followed by the
// blocks it holds. Images that are not https and links that are not http(s) are left out, long texts are cut:
// Slack posts such attachments, so Orbit does too. value is read as for ParseBlocks.
func AttachmentBlocks(value any) ([]MessageBlock, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, &BlocksError{Detail: "attachments: must be an array"}
	}
	if len(items) > maxAttachments {
		return nil, &BlocksError{Detail: "attachments: a message can have at most 100 attachments"}
	}
	blocks := []MessageBlock{}
	for index, item := range items {
		attachment, err := decodeSlackAttachment(item)
		if err != nil {
			return nil, &BlocksError{Detail: fmt.Sprintf("attachments[%d]: %s", index, err.Error())}
		}
		var inner []MessageBlock
		if attachment.blocks != nil {
			inner, err = ParseBlocks(attachment.blocks)
			if err != nil {
				return nil, &BlocksError{Detail: fmt.Sprintf("attachments[%d].%s", index, err.Error())}
			}
		}
		block := attachmentBlock(attachment)
		showsSomething := block.Pretext != nil || block.AuthorName != nil || block.Title != nil ||
			block.Text != nil || len(block.Fields) > 0 || block.ImageURL != nil || block.Footer != nil
		if showsSomething || block.Fallback != nil && len(inner) == 0 {
			blocks = append(blocks, MessageBlock{block})
		}
		blocks = append(blocks, inner...)
	}
	return blocks, nil
}
