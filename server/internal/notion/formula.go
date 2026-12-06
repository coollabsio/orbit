package notion

import (
	"strings"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Notion formulas as live Orbit formulas (spec P2/P3 15.10). Notion's API returns a formula's
// expression with each property as `{{notion:block_property:<property id>:…}}` (older responses use
// `prop("Name")`). An expression that parses and type checks with the Orbit parser stays a live formula; any
// other keeps the static values of its result type.

const formulaTokenStart = "{{notion:block_property:"

// KeepLive turns each planned formula property of plan whose expression Orbit can run into a formula.
func KeepLive(database id.ID, source *Source, plan *DatabasePlan) {
	properties := make([]databases.Property, len(plan.Properties))
	for position, planned := range plan.Properties {
		kind, err := databases.ParseKind(planned.Type, planned.Config)
		if err != nil {
			kind = databases.DefaultKind(planned.Type)
		}
		properties[position] = databases.Property{ID: planned.ID, Name: planned.Name, Kind: kind,
			Position: int64(position)}
	}
	for _, name := range SortedKeys(source.DataSource.Properties) {
		schema := source.DataSource.Properties[name]
		if kind, ok := StrAt(schema, "type"); !ok || kind != "formula" {
			continue
		}
		notionID, ok := StrAt(schema, "id")
		if !ok {
			notionID = name
		}
		propertyID := PropertyID(database, notionID)
		at := -1
		for i := range properties {
			if properties[i].ID == propertyID {
				at = i
				break
			}
		}
		if at < 0 {
			continue
		}
		raw, ok := StrAt(schema, "formula", "expression")
		if !ok {
			continue
		}
		expression, ok := orbitExpression(database, raw)
		if !ok {
			continue
		}
		candidate := properties[at]
		candidate.Kind = databases.DefaultKind(databases.TypeFormula)
		candidate.Kind.Formula.Expression = expression
		others := make([]databases.Property, 0, len(properties)-1)
		for _, property := range properties {
			if property.ID != propertyID {
				others = append(others, property)
			}
		}
		live, err := databases.CheckFormula(others, candidate)
		if err != nil {
			continue
		}
		plan.Properties[at].Type = databases.TypeFormula
		plan.Properties[at].Config = rawJSON(live.Kind.ConfigJSON())
		properties[at] = live
		if count, ok := plan.Report.Lossy["formula_values"]; ok {
			if count <= 1 {
				delete(plan.Report.Lossy, "formula_values")
			} else {
				plan.Report.Lossy["formula_values"] = count - 1
			}
		}
	}
}

// orbitExpression is the expression with each Notion property token as `prop("<Orbit property id>")`; false for
// a token that does not close.
func orbitExpression(database id.ID, expression string) (string, bool) {
	var out strings.Builder
	rest := expression
	for {
		start := strings.Index(rest, formulaTokenStart)
		if start < 0 {
			break
		}
		out.WriteString(rest[:start])
		token := rest[start+len(formulaTokenStart):]
		end := strings.Index(token, "}}")
		if end < 0 {
			return "", false
		}
		notionID, _, _ := strings.Cut(token[:end], ":")
		out.WriteString(`prop("` + PropertyID(database, notionID).String() + `")`)
		rest = token[end+2:]
	}
	out.WriteString(rest)
	return out.String(), true
}
