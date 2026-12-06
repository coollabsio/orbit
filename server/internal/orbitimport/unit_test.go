package orbitimport

// Unit tests of the client's origin check (accepts_only_public_https_origins) and the custom field mapping
// (maps_option_ids_and_checks_values, cleans_untrusted_options).

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

func TestAcceptsOnlyPublicHTTPSOrigins(t *testing.T) {
	origin, err := ParseOrigin("https://orbit.example.com/settings?x=1#y", false)
	if err != nil || origin != "https://orbit.example.com/" {
		t.Fatalf("origin = %q, %v", origin, err)
	}
	for _, refused := range []struct {
		raw        string
		allowLocal bool
	}{
		{"http://orbit.example.com", false},
		{"https://user:pw@orbit.example.com", false},
		{"https://10.0.0.1", false},
		{"https://127.0.0.1:8080", false},
		{"http://127.0.0.1:8080", false},
		{"https://localhost", false},
		{"ftp://orbit.example.com", true},
		{"http://10.0.0.1:8080/", true},
	} {
		if _, err := ParseOrigin(refused.raw, refused.allowLocal); err == nil {
			t.Errorf("ParseOrigin(%q, %v) was accepted", refused.raw, refused.allowLocal)
		}
	}
	origin, err = ParseOrigin("http://127.0.0.1:8080/", true)
	if err != nil || origin != "http://127.0.0.1:8080/" {
		t.Fatalf("local origin = %q, %v", origin, err)
	}
}

// decodedValue is a JSON value as an archive record holds it (numbers as json.Number).
func decodedValue(t *testing.T, raw string) any {
	t.Helper()
	var field FieldValue
	if !field.decodeStrict(json.RawMessage(`{"field_id": "f", "value": ` + raw + `}`)) {
		t.Fatalf("value %s does not decode", raw)
	}
	return field.Value
}

func target(kind tasks.TaskFieldKind) fieldTarget {
	return fieldTarget{
		id:   id.New(),
		kind: kind,
		options: []tasks.TaskFieldOption{
			{ID: "new-a", Name: "A", Color: "#ff0000"},
			{ID: "new-b", Name: "B", Color: "#00ff00"},
		},
		optionIDs: map[string]string{"old-a": "new-a", "old-b": "new-b"},
	}
}

func TestMapsOptionIDsAndChecksValues(t *testing.T) {
	check := func(kind tasks.TaskFieldKind, raw string, want any) {
		t.Helper()
		got, ok := mappedValue(target(kind), decodedValue(t, raw))
		if want == nil {
			if ok {
				t.Errorf("%s %s = %#v, want left out", kind, raw, got)
			}
			return
		}
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s %s = %#v (%v), want %#v", kind, raw, got, ok, want)
		}
	}
	check(tasks.FieldSelect, `"old-b"`, "new-b")
	check(tasks.FieldSelect, `"forged"`, nil)
	check(tasks.FieldSelect, `3`, nil)
	check(tasks.FieldMultiSelect, `["old-a", "gone", "old-b"]`, []any{"new-a", "new-b"})
	check(tasks.FieldMultiSelect, `["gone"]`, nil)
	check(tasks.FieldMultiSelect, `"old-a"`, nil)
	check(tasks.FieldDate, `"2026-02-30"`, nil)
	check(tasks.FieldDate, `"2026-02-28"`, "2026-02-28")
	check(tasks.FieldURL, `"javascript:alert(1)"`, nil)
	check(tasks.FieldNumber, `1e300`, nil)
}

func TestCleansUntrustedOptions(t *testing.T) {
	var workspace Workspace
	if err := decodeRecord([]byte(`{"task_fields": [{"id": "f", "name": "  Stage  ", "kind": "select",
		"options": [
			{"id": "1", "name": " Open ", "color": "#ABCDEF"},
			{"id": "2", "name": "open", "color": "#000000"},
			{"id": "3", "name": "   ", "color": "#000000"},
			{"id": "4", "name": "Done", "color": "red"},
			"not an option"
		]}]}`), &workspace); err != nil {
		t.Fatal(err)
	}
	field := &workspace.TaskFields[0]
	if name := fieldName(field); name != "Stage" {
		t.Errorf("name = %q", name)
	}
	var got [][3]string
	for _, option := range checkedOptions(field) {
		got = append(got, [3]string{option.sourceID, option.option.Name, option.option.Color})
	}
	want := [][3]string{{"1", "Open", "#abcdef"}, {"4", "Done", taskimport.LabelColors[1]}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("options = %v, want %v", got, want)
	}

	var options []string
	for n := range 500 {
		options = append(options, fmt.Sprintf(`{"id": "%d", "name": "O%d", "color": "#000000"}`, n, n))
	}
	var many TaskField
	if err := json.Unmarshal([]byte(`{"options": [`+strings.Join(options, ", ")+`]}`), &struct {
		Options *lenientList[TaskFieldOption] `json:"options"`
	}{&many.Options}); err != nil {
		t.Fatal(err)
	}
	if count := len(checkedOptions(&many)); count != tasks.MaxOptions {
		t.Errorf("%d options kept, want %d", count, tasks.MaxOptions)
	}
	if _, known := kindOf(&TaskField{ID: "f", Name: "X", Kind: "formula"}); known {
		t.Error("formula is a known kind")
	}
}
