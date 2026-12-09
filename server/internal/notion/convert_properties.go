package notion

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Database row properties → a two-column BlockNote table (property name | value).

// DatabaseRowPropertiesTable renders a database row's properties as a BlockNote table block (name column as header
// column), skipping empty values. The title comes first, then the other properties by name (property order is not
// preserved by the API objects). ok is false when every value is empty.
//
// Values: text as rich text; number; select/status name; multi-select names; date (range); people names; checkbox
// Yes/No; url/email links; phone; relations as /docs links when imported, else a count; formula/rollup results;
// file names; created/edited time and user; unique id; place; verification state.
func DatabaseRowPropertiesTable(page *NotionPage, ctx *ConvertContext) (map[string]any, bool) {
	names := SortedKeys(page.Properties)
	var titles, others []string
	for _, name := range names {
		if kind, _ := StrAt(page.Properties[name], "type"); kind == "title" {
			titles = append(titles, name)
		} else {
			others = append(others, name)
		}
	}
	rows := []any{}
	for _, name := range append(titles, others...) {
		content, ok := propertyInline(page.Properties[name], ctx)
		if !ok || len(content) == 0 {
			continue
		}
		rows = append(rows, map[string]any{"cells": []any{tableCell([]any{plain(name)}), tableCell(content)}})
	}
	if len(rows) == 0 {
		return nil, false
	}
	return makeBlock(ctx, "table", tableProps(), tableContent(2, false, true, rows), nil), true
}

// propertyInline is a property value as inline content; false for empty or unsupported values.
func propertyInline(value any, ctx *ConvertContext) ([]any, bool) {
	kind, ok := StrAt(value, "type")
	if !ok {
		return nil, false
	}
	data, _ := jsonField(value, kind)
	switch kind {
	case "title", "rich_text":
		items, ok := data.([]any)
		if !ok {
			return nil, false
		}
		return richTextToInline(items, ctx), true
	case "number":
		number, ok := data.(json.Number)
		if !ok {
			return nil, false
		}
		return propertyText(formatNumber(number))
	case "select", "status":
		name, ok := StrAt(data, "name")
		if !ok {
			return nil, false
		}
		return propertyText(name)
	case "multi_select":
		options, ok := data.([]any)
		if !ok {
			return nil, false
		}
		var names []string
		for _, option := range options {
			if name, ok := StrAt(option, "name"); ok {
				names = append(names, name)
			}
		}
		return propertyText(joinNonBlank(names))
	case "date":
		formatted, ok := formatDateValue(data)
		if !ok {
			return nil, false
		}
		return propertyText(formatted)
	case "people":
		users, ok := data.([]any)
		if !ok {
			return nil, false
		}
		names := make([]string, 0, len(users))
		for _, user := range users {
			names = append(names, propertyUserName(user, ctx))
		}
		return propertyText(joinNonBlank(names))
	case "checkbox":
		checked, ok := data.(bool)
		if !ok {
			return nil, false
		}
		return propertyText(yesNo(checked))
	case "url":
		url, ok := data.(string)
		if !ok {
			return nil, false
		}
		return urlLink(url, url, ctx)
	case "email":
		email, ok := data.(string)
		if !ok {
			return nil, false
		}
		email = strings.TrimSpace(email)
		return urlLink("mailto:"+email, email, ctx)
	case "phone_number":
		phone, ok := data.(string)
		if !ok {
			return nil, false
		}
		return propertyText(phone)
	case "relation":
		related, ok := data.([]any)
		if !ok {
			return nil, false
		}
		return relationInline(value, related, ctx), true
	case "formula":
		resultKind, ok := StrAt(data, "type")
		if !ok {
			return nil, false
		}
		result, ok := jsonField(data, resultKind)
		if !ok {
			return nil, false
		}
		switch resultKind {
		case "string":
			if text, ok := result.(string); ok {
				return propertyText(text)
			}
		case "number":
			if number, ok := result.(json.Number); ok {
				return propertyText(formatNumber(number))
			}
		case "boolean":
			if flag, ok := result.(bool); ok {
				return propertyText(yesNo(flag))
			}
		case "date":
			if formatted, ok := formatDateValue(result); ok {
				return propertyText(formatted)
			}
		}
		return nil, false
	case "rollup":
		resultKind, ok := StrAt(data, "type")
		if !ok {
			return nil, false
		}
		result, ok := jsonField(data, resultKind)
		if !ok {
			return nil, false
		}
		switch resultKind {
		case "number":
			if number, ok := result.(json.Number); ok {
				return propertyText(formatNumber(number))
			}
		case "date":
			if formatted, ok := formatDateValue(result); ok {
				return propertyText(formatted)
			}
		case "array":
			items, ok := result.([]any)
			if !ok {
				return nil, false
			}
			out := []any{}
			for _, item := range items {
				content, ok := propertyInline(item, ctx)
				if !ok || len(content) == 0 {
					continue
				}
				if len(out) > 0 {
					out = append(out, plain(", "))
				}
				out = append(out, content...)
			}
			return out, true
		}
		return nil, false
	case "files":
		files, ok := data.([]any)
		if !ok {
			return nil, false
		}
		var names []string
		for _, file := range files {
			if name, ok := StrAt(file, "name"); ok {
				names = append(names, name)
			} else if url, ok := StrAt(file, "external", "url"); ok {
				names = append(names, url)
			}
		}
		return propertyText(joinNonBlank(names))
	case "created_time", "last_edited_time":
		raw, ok := data.(string)
		if !ok {
			return nil, false
		}
		return propertyText(formatTimestamp(raw))
	case "created_by", "last_edited_by":
		return propertyText(propertyUserName(data, ctx))
	case "unique_id":
		field, _ := jsonField(data, "number")
		number, ok := field.(json.Number)
		if !ok {
			return nil, false
		}
		formatted := formatNumber(number)
		if prefix, ok := StrAt(data, "prefix"); ok && prefix != "" {
			return propertyText(prefix + "-" + formatted)
		}
		return propertyText(formatted)
	case "place":
		label, ok := StrAt(data, "name")
		if !ok {
			label, ok = StrAt(data, "address")
		}
		if !ok {
			lat, hasLat := jsonField(data, "lat")
			lon, hasLon := jsonField(data, "lon")
			latNumber, isLat := lat.(json.Number)
			lonNumber, isLon := lon.(json.Number)
			if !hasLat || !hasLon || !isLat || !isLon {
				return nil, false
			}
			// The JSON text of the number.
			label = string(latNumber) + ", " + string(lonNumber)
		}
		return propertyText(label)
	case "verification":
		state, ok := StrAt(data, "state")
		if !ok {
			return nil, false
		}
		date, _ := jsonField(data, "date")
		if end, ok := StrAt(date, "end"); ok && state == "verified" {
			return propertyText("verified until " + formatTimestamp(end))
		}
		return propertyText(state)
	case "button":
		return nil, false
	}
	ctx.lossy("property:" + kind)
	return nil, false
}

// propertyText is one plain text item, or false when the value is blank.
func propertyText(value string) ([]any, bool) {
	if strings.TrimSpace(value) == "" {
		return nil, false
	}
	return []any{plain(value)}, true
}

func yesNo(flag bool) string {
	if flag {
		return "Yes"
	}
	return "No"
}

func urlLink(href, label string, ctx *ConvertContext) ([]any, bool) {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil, false
	}
	if resolved, ok := resolveHref(href, ctx); ok {
		return []any{link(resolved, []any{plain(label)})}, true
	}
	return []any{plain(label)}, true
}

// relationInline is the imported related pages as /docs links, the rest as a count.
func relationInline(value any, related []any, ctx *ConvertContext) []any {
	out := []any{}
	var unresolved uint32
	for _, item := range related {
		raw, ok := StrAt(item, "id")
		if !ok {
			continue
		}
		notionID, ok := NormalizeID(raw)
		if !ok {
			continue
		}
		orbitID, ok := ctx.resolver.PageLink(notionID)
		if !ok {
			unresolved++
			continue
		}
		title, ok := ctx.resolver.PageTitle(notionID)
		if !ok {
			title = "Linked page"
		}
		if len(out) > 0 {
			out = append(out, plain(", "))
		}
		out = append(out, link("/docs/"+orbitID, []any{plain(title)}))
	}
	ctx.report.UnresolvedPageLinks += unresolved
	if unresolved > 0 {
		separator, prefix, noun := "", "", "pages"
		if len(out) > 0 {
			separator, prefix = ", ", "+"
		}
		if unresolved == 1 {
			noun = "page"
		}
		out = append(out, plain(fmt.Sprintf("%s%s%d linked %s", separator, prefix, unresolved, noun)))
	}
	if jsonTrue(value, "has_more") {
		if len(out) == 0 {
			out = append(out, plain("More than 25 linked pages"))
		} else {
			out = append(out, plain(" and more"))
		}
	}
	return out
}

func propertyUserName(user any, ctx *ConvertContext) string {
	if name, ok := StrAt(user, "name"); ok {
		return name
	}
	if userID, ok := StrAt(user, "id"); ok {
		if name, ok := ctx.resolver.UserName(userID); ok {
			return name
		}
	}
	return "Unknown user"
}

func joinNonBlank(values []string) string {
	kept := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			kept = append(kept, value)
		}
	}
	return strings.Join(kept, ", ")
}

// formatNumber: integers as they are; floats without a fraction below 1e15 as integers; other floats in
// their shortest digits, never an exponent.
func formatNumber(number json.Number) string {
	text := string(number)
	if !strings.ContainsAny(text, ".eE") {
		if value, err := strconv.ParseInt(text, 10, 64); err == nil {
			return strconv.FormatInt(value, 10)
		}
		if value, err := strconv.ParseUint(text, 10, 64); err == nil {
			return strconv.FormatUint(value, 10)
		}
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return text
	}
	if value == math.Trunc(value) && math.Abs(value) < 1e15 {
		return strconv.FormatInt(int64(value), 10)
	}
	return strconv.FormatFloat(value, 'f', -1, 64)
}
