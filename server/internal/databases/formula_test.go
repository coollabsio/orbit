package databases

// The formula cases (formula_cases.json, shared with the web app) and the engine's limits.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

const formulaOwner = "0190a0a0-0000-7000-8000-000000000001"

func testKind(t *testing.T, propertyType string, config string) PropertyKind {
	t.Helper()
	var raw json.RawMessage
	if config != "" {
		raw = json.RawMessage(config)
	}
	kind, err := ParseKind(PropertyType(propertyType), raw)
	if err != nil {
		t.Fatalf("kind %s %s: %v", propertyType, config, err)
	}
	return kind
}

func testFormula(t *testing.T, name, expression string) Property {
	text, _ := json.Marshal(map[string]string{"expression": expression})
	return Property{ID: id.New(), Name: name, Kind: testKind(t, "formula", string(text)), Position: 100}
}

func formulaFixtureProperties(t *testing.T) []Property {
	options := func(pairs ...string) string {
		var items []string
		for i := 0; i < len(pairs); i += 2 {
			items = append(items, fmt.Sprintf(`{"id":%q,"name":%q,"color":"blue"}`, pairs[i], pairs[i+1]))
		}
		return `{"options":[` + strings.Join(items, ",") + `]}`
	}
	specs := []struct{ name, kind, config string }{
		{"Name", "title", ""}, {"Price", "number", ""}, {"Qty", "number", ""}, {"Empty", "number", ""},
		{"Note", "text", ""}, {"Done", "checkbox", ""}, {"Due", "date", ""}, {"Meeting", "date", ""},
		{"Tags", "multi_select", options("t-a", "alpha", "t-b", "beta")},
		{"Stage", "select", options("s-1", "Open")}, {"Owner", "person", ""},
	}
	out := make([]Property, len(specs))
	for at, spec := range specs {
		out[at] = Property{ID: id.New(), Name: spec.name, Kind: testKind(t, spec.kind, spec.config),
			Position: int64(at)}
	}
	return out
}

func formulaRow(t *testing.T, properties []Property, values string) DatabaseRow {
	t.Helper()
	var decoded map[string]any
	if err := jsonx.Decode([]byte(values), &decoded); err != nil {
		t.Fatal(err)
	}
	owner := id.MustParse(formulaOwner)
	row := DatabaseRow{ID: id.New(), CreatedBy: owner, UpdatedBy: owner, Values: map[string]any{}}
	for name, value := range decoded {
		var property *Property
		for i := range properties {
			if properties[i].Name == name {
				property = &properties[i]
			}
		}
		if value == "OWNER" {
			value = []any{formulaOwner}
		}
		if property.Kind.Type == TypeTitle {
			row.Title = value.(string)
		} else {
			row.Values[property.ID.String()] = value
		}
	}
	return row
}

func formulaFillIn(properties []Property, rows []DatabaseRow, tz string) {
	people := map[id.ID]formulaMember{id.MustParse(formulaOwner): {name: "Owner Person", email: "owner@example.com"}}
	formulaFill(properties, rows, fillScope{tz: tz, people: people, pages: map[string]RelatedPage{}})
}

func saveFormula(others []Property, candidate Property) (Property, *FormulaProblem) {
	property, err := formulaChecked(others, candidate)
	if err != nil {
		invalid, ok := err.(*FormulaInvalidError)
		if !ok {
			panic(err)
		}
		return Property{}, &invalid.Problem
	}
	return property, nil
}

// normalJSON is a value as JSON text decoded back (numbers as float64).
func normalJSON(value any) any {
	text, _ := jsonx.Marshal(value)
	var out any
	_ = json.Unmarshal(text, &out)
	return out
}

// sameJSON is JSON equality with numbers compared as float64.
func sameJSON(got, expected any) bool {
	switch e := expected.(type) {
	case float64:
		g, ok := got.(float64)
		return ok && math.Abs(g-e) < 1e-9
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(e) {
			return false
		}
		for i := range e {
			if !sameJSON(g[i], e[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || len(g) != len(e) {
			return false
		}
		for key := range e {
			if !sameJSON(g[key], e[key]) {
				return false
			}
		}
		return true
	}
	return fmt.Sprint(got) == fmt.Sprint(expected) && fmt.Sprintf("%T", got) == fmt.Sprintf("%T", expected)
}

func TestFormulaCasesGiveTheirTypeValueOrError(t *testing.T) {
	text, err := os.ReadFile("testdata/formula_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Row   json.RawMessage `json:"row"`
		Cases []map[string]json.RawMessage
	}
	if err := json.Unmarshal(text, &cases); err != nil {
		t.Fatal(err)
	}
	properties := formulaFixtureProperties(t)
	var failures []string
	for _, c := range cases.Cases {
		var source string
		_ = json.Unmarshal(c["expression"], &source)
		saved, problem := saveFormula(properties, testFormula(t, "Result", source))
		invalid, wantInvalid := c["invalid"]
		switch {
		case problem != nil && wantInvalid:
			var expected, got any
			_ = json.Unmarshal(invalid, &expected)
			got = normalJSON(map[string]any{"message": problem.Message, "start": problem.Start, "end": problem.End})
			if !sameJSON(got, expected) {
				failures = append(failures, fmt.Sprintf("%s\n  expected 422 %s\n  got      %v", source, invalid, got))
			}
			continue
		case problem != nil:
			failures = append(failures, fmt.Sprintf("%s\n  unexpected 422 %+v", source, *problem))
			continue
		case wantInvalid:
			failures = append(failures, fmt.Sprintf("%s\n  expected 422 %s\n  saved as %s", source, invalid,
				saved.Kind.Formula.ResultType.name()))
			continue
		}
		if wantType, ok := c["type"]; ok {
			var expected string
			_ = json.Unmarshal(wantType, &expected)
			if got := saved.Kind.Formula.ResultType.name(); got != expected {
				failures = append(failures, fmt.Sprintf("%s\n  expected type %s\n  got           %s", source, expected,
					got))
			}
		}
		all := append(append([]Property{}, properties...), saved)
		rows := []DatabaseRow{formulaRow(t, properties, string(cases.Row))}
		formulaFillIn(all, rows, "UTC")
		got := normalJSON(rows[0].Values[saved.ID.String()])
		var expected any
		if message, ok := c["error"]; ok {
			var text string
			_ = json.Unmarshal(message, &text)
			expected = map[string]any{"error": text}
		} else {
			value := strings.ReplaceAll(string(c["value"]), `"OWNER"`, `"`+formulaOwner+`"`)
			_ = json.Unmarshal([]byte(value), &expected)
		}
		if !sameJSON(got, expected) {
			failures = append(failures, fmt.Sprintf("%s\n  expected %v\n  got      %v", source, expected, got))
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d of %d cases failed:\n%s", len(failures), len(cases.Cases), strings.Join(failures, "\n"))
	}
}

func TestSavedFormulaStoresPropertyIDs(t *testing.T) {
	properties := formulaFixtureProperties(t)
	saved, problem := saveFormula(properties, testFormula(t, "Total", `prop("Price") * prop("Qty")`))
	if problem != nil {
		t.Fatal(problem)
	}
	want := fmt.Sprintf(`prop("%s") * prop("%s")`, properties[1].ID, properties[2].ID)
	if saved.Kind.Formula.Expression != want || saved.Kind.Formula.ResultType.name() != "number" {
		t.Fatalf("saved %+v", saved.Kind.Formula)
	}
	again, problem := saveFormula(properties, saved)
	if problem != nil || again.Kind.Formula != saved.Kind.Formula {
		t.Fatalf("again %+v %v", again.Kind.Formula, problem)
	}
}

func TestFormulaSyntaxLimitsNameTheLimit(t *testing.T) {
	properties := formulaFixtureProperties(t)
	_, problem := saveFormula(properties, testFormula(t, "Long", `"`+strings.Repeat("x", 1999)+`"`))
	if problem == nil || problem.Message != "A formula has at most 2000 characters." || problem.Start != 2000 ||
		problem.End != 2001 {
		t.Fatalf("long: %+v", problem)
	}
	if _, problem := saveFormula(properties, testFormula(t, "Fits", `"`+strings.Repeat("x", 1998)+`"`)); problem != nil {
		t.Fatal(problem)
	}
	nested := func(depth int) string { return strings.Repeat("(", depth) + "1" + strings.Repeat(")", depth) }
	deepest := 0
	for depth := 1; depth <= 40; depth++ {
		if _, err := formulaParse(nested(depth)); err != nil {
			break
		}
		deepest = depth
	}
	_, problem = saveFormula(properties, testFormula(t, "Deep", nested(deepest+1)))
	if problem == nil || problem.Message != "This formula is nested too deeply (at most 32 levels)." || deepest < 30 {
		t.Fatalf("deep %d: %+v", deepest, problem)
	}
	list := func(items int) string {
		return "[" + strings.TrimSuffix(strings.Repeat("1,", items), ",") + "].length()"
	}
	_, problem = saveFormula(properties, testFormula(t, "Wide", list(500)))
	if problem == nil || problem.Message != "This formula is too long (at most 500 parts)." {
		t.Fatalf("wide: %+v", problem)
	}
	fits, problem := saveFormula(properties, testFormula(t, "Wide", list(498)))
	if problem != nil {
		t.Fatal(problem)
	}
	rows := []DatabaseRow{formulaRow(t, properties, "{}")}
	formulaFillIn(append(append([]Property{}, properties...), fits), rows, "UTC")
	if got, _ := jsonx.Marshal(rows[0].Values[fits.ID.String()]); string(got) != "498.0" {
		t.Fatalf("got %s", got)
	}
}

func TestFormulaCycleNamesTheFormulaItRunsThrough(t *testing.T) {
	properties := formulaFixtureProperties(t)
	a := testFormula(t, "A", "1")
	b := testFormula(t, "B", fmt.Sprintf(`prop("%s") + 1`, a.ID))
	properties = append(properties, a, b)
	var others []Property
	for _, property := range properties {
		if property.ID != a.ID {
			others = append(others, property)
		}
	}
	candidate := a
	candidate.Kind = testKind(t, "formula", `{"expression":"prop(\"B\") * 2"}`)
	_, problem := saveFormula(others, candidate)
	if problem == nil || problem.Message != `This formula uses itself through "B".` || problem.Start != 0 ||
		problem.End != 13 {
		t.Fatalf("%+v", problem)
	}
	candidate.Kind = testKind(t, "formula", `{"expression":"prop(\"A\")"}`)
	_, problem = saveFormula(others, candidate)
	if problem == nil || problem.Message != `This formula uses itself through "A".` {
		t.Fatalf("%+v", problem)
	}
}

func TestFormulasReadFormulasInOrderAndErrorsPassDown(t *testing.T) {
	properties := formulaFixtureProperties(t)
	aID, bID := id.New(), id.New()
	c := testFormula(t, "C", fmt.Sprintf(`prop("%s") * 10`, bID))
	b := testFormula(t, "B", fmt.Sprintf(`prop("%s") + 1`, aID))
	b.ID = bID
	a := testFormula(t, "A", `prop("Qty") / prop("Empty")`)
	a.ID = aID
	properties = append(properties, c, b, a)
	for at := len(properties) - 3; at < len(properties); at++ {
		var others []Property
		for index, property := range properties {
			if index != at {
				others = append(others, property)
			}
		}
		saved, problem := saveFormula(others, properties[at])
		if problem != nil {
			t.Fatal(problem)
		}
		properties[at] = saved
	}
	for _, retyped := range retypedFormulas(properties) {
		properties[retyped.index].Kind = PropertyKind{Type: TypeFormula, Formula: retyped.config}
	}
	rows := []DatabaseRow{formulaRow(t, properties, `{"Qty":4,"Empty":2}`),
		formulaRow(t, properties, `{"Qty":4,"Empty":0}`)}
	formulaFillIn(properties, rows, "UTC")
	cells := func(row DatabaseRow) string {
		text, _ := jsonx.Marshal([]any{row.Values[aID.String()], row.Values[bID.String()], row.Values[c.ID.String()]})
		return string(text)
	}
	if got := cells(rows[0]); got != `[2.0,3.0,30.0]` {
		t.Fatalf("row 0: %s", got)
	}
	if got := cells(rows[1]); got != `[{"error":"Division by zero."},{"error":"\"A\" has an error."},`+
		`{"error":"\"B\" has an error."}]` {
		t.Fatalf("row 1: %s", got)
	}
}

func TestFormulaChainOfMoreThan15FailsAtThe16th(t *testing.T) {
	properties := formulaFixtureProperties(t)
	var chain []id.ID
	for layer := 1; layer <= 16; layer++ {
		expression := "1"
		if len(chain) > 0 {
			expression = fmt.Sprintf(`prop("%s") + 1`, chain[len(chain)-1])
		}
		property := testFormula(t, fmt.Sprintf("L%d", layer), expression)
		chain = append(chain, property.ID)
		properties = append(properties, property)
	}
	for _, retyped := range retypedFormulas(properties) {
		properties[retyped.index].Kind = PropertyKind{Type: TypeFormula, Formula: retyped.config}
	}
	rows := []DatabaseRow{formulaRow(t, properties, "{}")}
	formulaFillIn(properties, rows, "UTC")
	got, _ := jsonx.Marshal([]any{rows[0].Values[chain[14].String()], rows[0].Values[chain[15].String()]})
	if string(got) != `[15.0,{"error":"This formula reads more than 15 formulas in a chain."}]` {
		t.Fatalf("%s", got)
	}
}

func TestDatabaseHoldsAtMost20Formulas(t *testing.T) {
	properties := formulaFixtureProperties(t)
	for at := 0; at < 20; at++ {
		properties = append(properties, testFormula(t, fmt.Sprintf("F%d", at), "1"))
	}
	_, problem := saveFormula(properties, testFormula(t, "F20", "1"))
	if problem == nil || problem.Message != "A database holds at most 20 formulas." {
		t.Fatalf("%+v", problem)
	}
}

func TestDeletedPropertyTurnsCellsIntoAnErrorAndRetypes(t *testing.T) {
	properties := formulaFixtureProperties(t)
	total, _ := saveFormula(properties, testFormula(t, "Total", `prop("Price") * 2`))
	label, _ := saveFormula(properties, testFormula(t, "Label", `prop("Note")`))
	properties = append(properties, total, label)
	var kept []Property
	for _, property := range properties {
		if property.Name != "Price" {
			kept = append(kept, property)
		}
	}
	rows := []DatabaseRow{formulaRow(t, kept, `{"Note":"kept"}`)}
	formulaFillIn(kept, rows, "UTC")
	got, _ := jsonx.Marshal([]any{rows[0].Values[total.ID.String()], rows[0].Values[label.ID.String()]})
	if string(got) != `[{"error":"A property was deleted."},"kept"]` {
		t.Fatalf("%s", got)
	}
	var others []Property
	for _, property := range kept {
		if property.ID != total.ID {
			others = append(others, property)
		}
	}
	_, problem := saveFormula(others, total)
	if problem == nil || problem.Message != "A property was deleted." || problem.Start != 5 {
		t.Fatalf("%+v", problem)
	}
	properties = formulaFixtureProperties(t)
	echo, _ := saveFormula(properties, testFormula(t, "Echo", `prop("Qty")`))
	properties = append(properties, echo)
	properties[2].Kind = testKind(t, "text", "")
	retyped := retypedFormulas(properties)
	if len(retyped) != 1 || retyped[0].config.ResultType.name() != "text" {
		t.Fatalf("%+v", retyped)
	}
}

func TestFormulaStepLimitIsTheSameOnEveryRun(t *testing.T) {
	properties := formulaFixtureProperties(t)
	saved, problem := saveFormula(properties, testFormula(t, "Heavy",
		`map(split(repeat("x", 999)), map(split("abc"), current))`))
	if problem != nil {
		t.Fatal(problem)
	}
	all := append(append([]Property{}, properties...), saved)
	rows := make([]DatabaseRow, 5)
	for i := range rows {
		rows[i] = formulaRow(t, properties, "{}")
	}
	formulaFillIn(all, rows, "UTC")
	for _, row := range rows {
		got, _ := jsonx.Marshal(row.Values[saved.ID.String()])
		if string(got) != `{"error":"This formula needs more than 2,000 steps for this row."}` {
			t.Fatalf("%s", got)
		}
	}
}

func TestFormulaReadPastItsBudgetIsTooSlow(t *testing.T) {
	properties := formulaFixtureProperties(t)
	saved, _ := saveFormula(properties, testFormula(t, "Slow", `map(split(repeat("x", 300)), current).length()`))
	all := append(append([]Property{}, properties...), saved)
	compiled := compileAll(all)
	ir := compiled[len(compiled)-1].ir
	inputs := make([]formulaInput, len(all))
	ctx := &evalContext{tz: time.UTC, now: time.Now(), deadline: time.Now().Add(time.Minute)}
	value, err := (&machine{ctx: ctx, inputs: inputs}).run(ir)
	if err != nil || value.number != 300 {
		t.Fatalf("%+v %v", value, err)
	}
	ctx.deadline = time.Now().Add(-time.Millisecond)
	if _, err := (&machine{ctx: ctx, inputs: inputs}).run(ir); err == nil || err.Error() != formulaTooSlow {
		t.Fatalf("%v", err)
	}
}

func TestFormulaTodayFollowsTheReadersZone(t *testing.T) {
	properties := formulaFixtureProperties(t)
	saved, _ := saveFormula(properties, testFormula(t, "Today", "today()"))
	all := append(append([]Property{}, properties...), saved)
	for _, zone := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago", "UTC", "Mars/Olympus"} {
		rows := []DatabaseRow{formulaRow(t, properties, "{}")}
		formulaFillIn(all, rows, zone)
		location := formulaZone(zone)
		want := fmt.Sprintf(`{"end":null,"start":"%s"}`, time.Now().In(location).Format("2006-01-02"))
		if got, _ := jsonx.Marshal(rows[0].Values[saved.ID.String()]); string(got) != want {
			t.Fatalf("%s: %s, want %s", zone, got, want)
		}
	}
}

func TestFormulaMomentReadsInTheReadersZone(t *testing.T) {
	properties := formulaFixtureProperties(t)
	saved, _ := saveFormula(properties, testFormula(t, "Local", `formatDate(prop("Meeting"), "YYYY-MM-DD HH:mm")`))
	all := append(append([]Property{}, properties...), saved)
	rows := []DatabaseRow{formulaRow(t, properties, `{"Meeting":{"start":"2026-03-28T23:30:00Z","end":null}}`)}
	formulaFillIn(all, rows, "Europe/Budapest")
	if got := rows[0].Values[saved.ID.String()]; got != "2026-03-29 00:30" {
		t.Fatalf("%v", got)
	}
}

func TestFormulaPreviewReturnsTypeOrErrorAndSamples(t *testing.T) {
	properties := formulaFixtureProperties(t)
	scope := fillScope{tz: "UTC", pages: map[string]RelatedPage{}}
	rows := []DatabaseRow{formulaRow(t, properties, `{"Price":2,"Qty":3}`), formulaRow(t, properties, `{"Price":5}`)}
	result := formulaPreview(properties, nil, `prop("Price") * prop("Qty")`, rows, scope)
	got, _ := jsonx.Marshal(result)
	want := fmt.Sprintf(`{"result_type":"number","samples":[{"row_id":"%s","value":6.0},{"row_id":"%s"}]}`,
		rows[0].ID, rows[1].ID)
	if string(got) != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	result = formulaPreview(properties, nil, `prop("Price") +`, rows, scope)
	got, _ = jsonx.Marshal(result)
	if string(got) != `{"error":{"message":"Expected a value, found the end of the formula.","start":15,"end":15},`+
		`"samples":[]}` {
		t.Fatalf("%s", got)
	}
}
