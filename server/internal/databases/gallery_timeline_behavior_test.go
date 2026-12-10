package databases

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Gallery and timeline views, on the store.

// msAddView creates a view; config is its JSON as a request sends it ("" for none), decoded as the route does.
func msAddView(t *testing.T, f *fixture, database id.ID, name string, viewType ViewType, config string) (
	map[string]any, error) {
	t.Helper()
	input := NewView{Name: name, ViewType: viewType}
	if config != "" {
		var parsed ViewConfig
		if err := jsonx.Decode([]byte(config), &parsed); err != nil {
			t.Fatalf("%s: %v", config, err)
		}
		input.Config = &parsed
	}
	view, err := f.store.CreateView(context.Background(), f.workspace, database, f.owner, input, "req",
		timestamp.Now())
	if err != nil {
		return nil, err
	}
	return decodeJSON(t, encodeJSON(t, view)).(map[string]any), nil
}

func msMustView(t *testing.T, f *fixture, database id.ID, name string, viewType ViewType, config string) map[string]any {
	t.Helper()
	view, err := msAddView(t, f, database, name, viewType, config)
	if err != nil {
		t.Fatalf("%s: %v", config, err)
	}
	return view
}

// msViewConfig is the config of view in the database's detail.
func msViewConfig(t *testing.T, f *fixture, database id.ID, view any) map[string]any {
	t.Helper()
	for _, item := range msItems(msDetail(t, f, database)["views"]) {
		if item.(map[string]any)["id"] == view {
			return item.(map[string]any)["config"].(map[string]any)
		}
	}
	t.Fatalf("no view %v", view)
	return nil
}

func msDeleteProperty(t *testing.T, f *fixture, database, property id.ID) {
	t.Helper()
	if err := f.store.DeleteProperty(context.Background(), f.workspace, database, property, f.owner, "req",
		timestamp.Now()); err != nil {
		t.Fatal(err)
	}
}

func msAbsent(t *testing.T, config map[string]any, key string, context ...any) {
	t.Helper()
	if value, ok := config[key]; ok {
		t.Fatalf("%v: %s is %v, want absent", context, key, value)
	}
}

func msImage(url string) map[string]any {
	return map[string]any{"id": "img-" + url, "type": "image", "props": map[string]any{"url": url},
		"content": []any{}, "children": []any{}}
}

func msParagraph(text string, children ...any) map[string]any {
	return map[string]any{"id": "p-" + text, "type": "paragraph", "props": map[string]any{},
		"content":  []any{map[string]any{"type": "text", "text": text, "styles": map[string]any{}}},
		"children": append([]any{}, children...)}
}

// msSetContent writes a page body as the page store does: the blocks and their plain text.
func msSetContent(t *testing.T, f *fixture, page id.ID, text string, blocks ...any) {
	t.Helper()
	f.exec(t, "UPDATE pages SET content_json = $1, content_text = $2 WHERE id = $3", encodeJSON(t, blocks), text, page)
}

// msViewRows is the rows of a page of a view (nil: no view), as decoded JSON.
func msViewRows(t *testing.T, f *fixture, database id.ID, view any) []any {
	t.Helper()
	body := map[string]any{"view_id": view}
	if view == nil {
		body = map[string]any{}
	}
	text, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	page := f.http(t, f.owner).must(200, "POST", "databases/"+database.String()+"/query", string(text))
	return msItems(page.(map[string]any)["rows"])
}

func TestRowsCarryAPreviewOnlyInAGalleryThatShowsOne(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		board := msDatabase(t, f, "Moodboard")
		pictured := msRow(t, f, board, "Pictured", nil)
		written := msRow(t, f, board, "Written", nil)
		blank := msRow(t, f, board, "Blank", nil)
		msSetContent(t, f, pictured, "Intro", msParagraph("Intro", msImage("https://example.com/nested.png")),
			msImage("https://example.com/second.png"))
		long := strings.Repeat("word ", 100)
		msSetContent(t, f, written, strings.TrimSpace(long), msParagraph(strings.TrimSpace(long)))

		noPreview := func(view any, context string) {
			for _, row := range msViewRows(t, f, board, view) {
				msAbsent(t, row.(map[string]any), "preview", context)
			}
		}
		none := msMustView(t, f, board, "Plain", ViewGallery, `{"card_preview": "none"}`)
		msSame(t, none["config"].(map[string]any)["card_preview"], "none")
		noPreview(none["id"], "a gallery without previews")

		gallery := msMustView(t, f, board, "Cards", ViewGallery, "")
		msAbsent(t, gallery["config"].(map[string]any), "card_preview", "content is the default and is not stored")
		noPreview(nil, "no view, no preview")
		byTitle := map[string]map[string]any{}
		for _, row := range msViewRows(t, f, board, gallery["id"]) {
			byTitle[row.(map[string]any)["title"].(string)] = row.(map[string]any)
		}
		msSame(t, byTitle["Pictured"]["preview"],
			map[string]any{"image_url": "https://example.com/nested.png", "text": "Intro"})
		text := byTitle["Written"]["preview"].(map[string]any)["text"].(string)
		if utf8.RuneCountInString(text) != 299 || !strings.HasPrefix(long, text) {
			t.Fatalf("300 characters, trimmed: %q", text)
		}
		msSame(t, byTitle["Blank"]["preview"], map[string]any{})
		msSame(t, byTitle["Blank"]["id"], blank.String())
	})
}

func TestAGalleryChecksAndRepairsItsFilesPreview(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		board := msDatabase(t, f, "Moodboard")
		files := msAdd(t, f, board, "Photos", TypeFiles, "")
		caption := msAdd(t, f, board, "Caption", TypeText, "")

		_, err := msAddView(t, f, board, "Bad", ViewGallery, `{"card_preview": {"files": "`+caption.String()+`"}}`)
		msWantField(t, err, "config.card_preview")
		// A config that does not decode is refused by the route.
		f.http(t, f.owner).must(422, "POST", "databases/"+board.String()+"/views",
			`{"name": "Bad", "type": "gallery", "config": {"card_size": "huge"}}`)

		gallery := msMustView(t, f, board, "Photos", ViewGallery,
			`{"card_preview": {"files": "`+files.String()+`"}, "card_size": "large", "fit_image": true}`)
		config := gallery["config"].(map[string]any)
		msSame(t, config["card_preview"], map[string]any{"files": files.String()})
		msSame(t, config["card_size"], "large")
		msSame(t, config["fit_image"], true)

		msDeleteProperty(t, f, board, files)
		repaired := msViewConfig(t, f, board, gallery["id"])
		msAbsent(t, repaired, "card_preview", "back to the content default")
		msSame(t, repaired["card_size"], "large")
	})
}

func TestATimelineNeedsDatePropertiesAndRepairsWhenTheyGo(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		roadmap := msDatabase(t, f, "Roadmap")
		start := msAdd(t, f, roadmap, "Start", TypeDate, "").String()
		end := msAdd(t, f, roadmap, "End", TypeDate, "")
		created := msAdd(t, f, roadmap, "Created", TypeCreatedTime, "").String()
		owner := msAdd(t, f, roadmap, "Owner", TypePerson, "")
		title := msPropertyNamed(t, msDetail(t, f, roadmap), "Name")["id"].(string)

		for _, bad := range []struct{ config, field string }{
			{`{"start_property_id": "` + created + `"}`, "config.start_property_id"},
			{`{"start_property_id": "` + owner.String() + `"}`, "config.start_property_id"},
			{`{"end_property_id": "` + created + `"}`, "config.end_property_id"},
		} {
			_, err := msAddView(t, f, roadmap, "Bad", ViewTimeline, bad.config)
			msWantField(t, err, bad.field, bad.config)
		}
		f.http(t, f.owner).must(422, "POST", "databases/"+roadmap.String()+"/views",
			`{"name": "Bad", "type": "timeline", "config": {"zoom": "decade"}}`)

		// No start: the first date property. Defaults are not stored.
		plain := msMustView(t, f, roadmap, "Plain", ViewTimeline, "")["config"].(map[string]any)
		msSame(t, plain["start_property_id"], start)
		msAbsent(t, plain, "zoom")
		msAbsent(t, plain, "end_property_id")

		timeline := msMustView(t, f, roadmap, "Plan", ViewTimeline, encodeJSON(t, map[string]any{
			"start_property_id": end.String(), "end_property_id": end.String(), "zoom": "quarter",
			"show_table": false, "table_columns": []string{owner.String(), title, owner.String(), start},
		}))
		config := timeline["config"].(map[string]any)
		msSame(t, config["start_property_id"], end.String())
		msAbsent(t, config, "end_property_id", "an end equal to the start is dropped")
		msSame(t, config["zoom"], "quarter")
		msSame(t, config["show_table"], false)
		msSame(t, config["table_columns"], []string{owner.String(), start}, "the title and repeats are dropped")

		ranged := msMustView(t, f, roadmap, "Ranged", ViewTimeline,
			`{"start_property_id": "`+start+`", "end_property_id": "`+end.String()+`"}`)
		msSame(t, ranged["config"].(map[string]any)["end_property_id"], end.String())
		msDeleteProperty(t, f, roadmap, end)
		rangedConfig := msViewConfig(t, f, roadmap, ranged["id"])
		msSame(t, rangedConfig["start_property_id"], start)
		msAbsent(t, rangedConfig, "end_property_id")
		msSame(t, msViewConfig(t, f, roadmap, timeline["id"])["start_property_id"], start,
			"a deleted start falls back to the first date property")
		msDeleteProperty(t, f, roadmap, owner)
		msSame(t, msViewConfig(t, f, roadmap, timeline["id"])["table_columns"], []string{start})
	})
}
