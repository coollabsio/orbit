package databases

// The formula result types and the formula property config.

import (
	"encoding/json"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
)

// FormulaBase is the item type of a FormulaType.
type FormulaBase uint8

const (
	FormulaNumber FormulaBase = iota
	FormulaText
	FormulaBoolean
	FormulaDate
	FormulaPerson
	FormulaPage
	// FormulaUnknown: the items of []: fits any type.
	FormulaUnknown
)

// FormulaType is the type of a formula's result (spec 15.3): Base wrapped in Lists levels of list<…>.
type FormulaType struct {
	Base  FormulaBase
	Lists int
}

func formulaScalar(base FormulaBase) FormulaType { return FormulaType{Base: base} }

// listOf is list<t>.
func listOf(t FormulaType) FormulaType { return FormulaType{Base: t.Base, Lists: t.Lists + 1} }

func (t FormulaType) isList() bool { return t.Lists > 0 }

// item is the item type of a list.
func (t FormulaType) item() FormulaType { return FormulaType{Base: t.Base, Lists: t.Lists - 1} }

// unify is the type both fit, if any (Unknown fits everything).
func (t FormulaType) unify(other FormulaType) (FormulaType, bool) {
	switch {
	case t.Base == FormulaUnknown && t.Lists <= other.Lists:
		return other, true
	case other.Base == FormulaUnknown && other.Lists <= t.Lists:
		return t, true
	case t == other:
		return t, true
	}
	return FormulaType{}, false
}

var formulaBaseNames = [...]string{"number", "text", "boolean", "date", "person", "page", "text"}

func (t FormulaType) name() string {
	return strings.Repeat("list<", t.Lists) + formulaBaseNames[t.Base] + strings.Repeat(">", t.Lists)
}

func (t FormulaType) String() string { return t.name() }

// article is the type for messages: "a number", "a list of texts".
func (t FormulaType) article() string {
	switch {
	case t.Lists == 0:
		switch t.Base {
		case FormulaNumber:
			return "a number"
		case FormulaBoolean:
			return "true/false"
		case FormulaDate:
			return "a date"
		case FormulaPerson:
			return "a person"
		case FormulaPage:
			return "a page"
		}
		return "a text"
	case t.Lists == 1 && t.Base == FormulaBoolean:
		return "a list of true/false values"
	case t.Lists == 1 && t.Base == FormulaPerson:
		return "a list of people"
	}
	return "a list of " + t.item().name() + "s"
}

// parseFormulaType reads name back.
func parseFormulaType(text string) (FormulaType, bool) {
	rest, lists := text, 0
	for strings.HasPrefix(rest, "list<") {
		inner, ok := strings.CutSuffix(rest[len("list<"):], ">")
		if !ok {
			return FormulaType{}, false
		}
		rest = inner
		lists++
	}
	for base, name := range formulaBaseNames[:FormulaUnknown] {
		if name == rest {
			return FormulaType{Base: FormulaBase(base), Lists: lists}, true
		}
	}
	return FormulaType{}, false
}

// filterType is the stored type whose filters, sorts and calculations fit this result: a list, person or page
// result only filters on empty.
func (t FormulaType) filterType() PropertyType {
	if t.Lists > 0 {
		return TypeFormula
	}
	switch t.Base {
	case FormulaNumber:
		return TypeNumber
	case FormulaBoolean:
		return TypeCheckbox
	case FormulaDate:
		return TypeDate
	case FormulaPerson, FormulaPage:
		return TypeFormula
	}
	return TypeText
}

// FormulaConfig is the config of a formula property. Clients send {expression} (names or ids in prop("…")); the
// server stores ids and the inferred result_type.
type FormulaConfig struct {
	Expression string
	ResultType FormulaType
}

func defaultFormulaConfig() FormulaConfig {
	return FormulaConfig{ResultType: formulaScalar(FormulaText)}
}

// parseFormulaConfig parses a sent or stored config; errors name the field path.
func parseFormulaConfig(config json.RawMessage) (FormulaConfig, error) {
	var input struct {
		Expression string  `json:"expression" default:""`
		ResultType *string `json:"result_type"`
	}
	if err := httpx.DecodeStrict(seqAsObject(config, "expression", "result_type"), &input); err != nil {
		return FormulaConfig{}, fieldError("config")
	}
	out := FormulaConfig{Expression: input.Expression, ResultType: formulaScalar(FormulaText)}
	if input.ResultType != nil {
		t, ok := parseFormulaType(*input.ResultType)
		if !ok {
			return FormulaConfig{}, fieldError("config.result_type")
		}
		out.ResultType = t
	}
	return out, nil
}

func (c FormulaConfig) toJSON() any {
	return map[string]any{"expression": c.Expression, "result_type": c.ResultType.name()}
}

// FormulaProblem is a formula error in an API response: start..end are UTF-16 offsets into the expression.
type FormulaProblem struct {
	Message string `json:"message"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
}
