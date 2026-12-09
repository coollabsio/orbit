package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	api "github.com/coollabsio/orbit/packages/api"
)

// openAPIValue is the committed OpenAPI document as plain JSON values, with lookups that give nil for a missing
// step.
type openAPIValue struct{ v any }

func (o openAPIValue) at(keys ...string) openAPIValue {
	v := o.v
	for _, key := range keys {
		object, _ := v.(map[string]any)
		v = object[key]
	}
	return openAPIValue{v}
}

func (o openAPIValue) present() bool { return o.v != nil }

func (o openAPIValue) text() string {
	text, _ := o.v.(string)
	return text
}

// parameterNames is the names of an operation's parameters in location (query, header, path), in order.
func (o openAPIValue) parameterNames(location string) []string {
	parameters, _ := o.at("parameters").v.([]any)
	var names []string
	for _, parameter := range parameters {
		p := openAPIValue{parameter}
		if p.at("in").text() == location {
			names = append(names, p.at("name").text())
		}
	}
	return names
}

// codes is the problem codes that an operation lists for status (its description: "code, code, …").
func (o openAPIValue) codes(status string) []string {
	return strings.Split(o.at("responses", status, "description").text(), ", ")
}

// Ported from drive_routes_are_documented (tests/openapi_contract.rs).
func TestDriveRoutesAreDocumented(t *testing.T) {
	var decoded any
	if err := json.Unmarshal(api.OpenAPI, &decoded); err != nil {
		t.Fatal(err)
	}
	document := openAPIValue{decoded}
	const drive = "/api/v1/workspaces/{workspace_id}/drive"
	const public = "/api/public/v1/workspaces/{workspace_id}/drive"
	operation := func(path, method string) openAPIValue {
		t.Helper()
		found := document.at("paths", path, method)
		if !found.present() {
			t.Fatalf("no %s %s", method, path)
		}
		return found
	}

	// Every Drive operation answers with the Drive problem body and lists its stable codes.
	items := operation(drive+"/drives/{drive_id}/items", "get")
	if names := items.parameterNames("query"); !slices.Equal(names, []string{"parent_id", "cursor", "sort", "desc", "limit"}) {
		t.Fatalf("items query %q", names)
	}
	if ref := items.at("responses", "404", "content", "application/problem+json", "schema", "$ref").text(); ref !=
		"#/components/schemas/DriveProblem" {
		t.Fatalf("404 schema %q", ref)
	}
	if !slices.Contains(items.codes("404"), "drive_not_found") || !slices.Contains(items.codes("403"), "drive_forbidden") {
		t.Fatal("items codes")
	}
	rename := operation(drive+"/items/{item_id}", "patch")
	for _, code := range []string{"name_taken", "conflict"} {
		if !slices.Contains(rename.codes("409"), code) {
			t.Fatalf("rename 409 lacks %s", code)
		}
	}
	if _, ok := document.at("components", "schemas", "DriveProblem").v.(map[string]any); !ok {
		t.Fatal("no DriveProblem schema")
	}

	// Downloads: Range and If-Range, 206 and 416.
	download := operation(drive+"/items/{item_id}/download", "get")
	if !download.at("responses", "200", "content", "application/octet-stream").present() {
		t.Fatal("download body")
	}
	for _, status := range []string{"206", "416"} {
		if !download.at("responses", status).present() {
			t.Fatalf("download %s", status)
		}
	}
	if headers := download.parameterNames("header"); !slices.Contains(headers, "Range") || !slices.Contains(headers, "If-Range") {
		t.Fatalf("download headers %q", headers)
	}
	operation(drive+"/items/{item_id}/zip", "get")

	// tus.
	uploads := drive + "/uploads"
	upload := uploads + "/{upload_id}"
	for _, op := range [][2]string{{uploads, "options"}, {uploads, "post"}, {upload, "head"}, {upload, "patch"},
		{upload, "delete"}} {
		operation(op[0], op[1])
	}
	create := operation(uploads, "post")
	for _, name := range []string{"Tus-Resumable", "Upload-Length", "Upload-Metadata"} {
		if !slices.Contains(create.parameterNames("header"), name) {
			t.Fatalf("create upload lacks header %s", name)
		}
	}
	for _, header := range []string{"Location", "Orbit-Item-Id", "Upload-Expires"} {
		if !create.at("responses", "201", "headers", header).present() {
			t.Fatalf("201 lacks header %s", header)
		}
	}
	if !create.at("responses", "413").present() || create.at("responses", "507").present() {
		t.Fatal("create upload 413/507")
	}
	appendUpload := operation(upload, "patch")
	if !appendUpload.at("responses", "204", "headers", "Upload-Offset").present() {
		t.Fatal("append 204 Upload-Offset")
	}
	for _, status := range []string{"409", "412", "413", "423"} {
		if !appendUpload.at("responses", status).present() {
			t.Fatalf("append %s", status)
		}
	}

	// The public API: bearer tokens, `public_` operation ids, scopes in the summaries.
	for _, op := range [][3]string{
		{"/drives", "get", "drive:read"},
		{"/items/{item_id}/download", "get", "drive:read"},
		{"/folders", "post", "drive:write"},
		{"/uploads", "post", "drive:write"},
		{"/uploads/{upload_id}", "head", "drive:write"},
	} {
		found := operation(public+op[0], op[1])
		if !strings.Contains(found.at("summary").text(), op[2]) {
			t.Fatalf("%s summary lacks %s", op[0], op[2])
		}
		tags, _ := found.at("tags").v.([]any)
		if len(tags) != 1 || tags[0] != "public-api" {
			t.Fatalf("%s tags %v", op[0], tags)
		}
	}
	scopes, _ := document.at("components", "schemas", "ApiTokenScope", "enum").v.([]any)
	if !slices.Contains(scopes, any("drive:write")) {
		t.Fatalf("ApiTokenScope %v", scopes)
	}
}
