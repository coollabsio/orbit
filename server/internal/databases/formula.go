package databases

// Formula properties (spec P2/P3 item 13, decisions D-P3-1 and D-P3-3). An expression over the
// row's other properties, run only here, on the server, each time a database is read. Nothing is stored but the
// expression (property ids in prop("…")) and its inferred result type.
//
// formula_syntax.go lexes and parses, formula_check.go resolves prop("…") and checks types, formula_eval.go runs
// the IR per row with a step counter and a deadline per read, and compileAll orders a database's formulas by
// their references, so a formula reads the results of the formulas it uses.

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// formulaReadBudget: all formulas of one database read share this much time; later cells show an error. A variable
// so a test can run out of it.
var formulaReadBudget = 2 * time.Second

// compiledFormula is one compiled formula of a database: its index in the properties, and its program or error.
type compiledFormula struct {
	index int
	ir    *fir
	ty    FormulaType
	err   *formulaError
}

func formulaExpression(property Property) (string, bool) {
	if property.Kind.Type != TypeFormula {
		return "", false
	}
	return property.Kind.Formula.Expression, true
}

// resolveProperty finds the property that prop("…") names: an id first, then a name.
func resolveProperty(properties []Property, reference string) (int, string) {
	for i, property := range properties {
		if property.ID.String() == reference {
			return i, ""
		}
	}
	for i, property := range properties {
		if property.Name == reference {
			return i, ""
		}
	}
	if _, err := id.Parse(reference); err == nil {
		return 0, "A property was deleted."
	}
	return 0, fmt.Sprintf("No property named \"%s\".", reference)
}

type formulaReference struct {
	span      fspan
	reference string
}

// formulaReferences are the prop("…") texts of a tree with the span of each quoted text.
func formulaReferences(node *fnode, out *[]formulaReference) {
	if node.kind == nodeCall && node.text == "prop" && len(node.items) == 1 && node.items[0].kind == nodeText {
		*out = append(*out, formulaReference{span: node.items[0].span, reference: node.items[0].text})
	}
	switch node.kind {
	case nodeNumber, nodeText, nodeBool, nodeName:
		return
	}
	for _, item := range node.items {
		formulaReferences(item, out)
	}
	for _, step := range node.rest {
		formulaReferences(step.node, out)
	}
}

// compileAll compiles every formula of properties, each after the formulas it reads. A formula in a cycle, past
// MaxFormulas or more than maxFormulaLayers deep fails, and so does every formula that reads a failed one.
func compileAll(properties []Property) []compiledFormula {
	var formulas []int
	for at, property := range properties {
		if _, ok := formulaExpression(property); ok {
			formulas = append(formulas, at)
		}
	}
	whole := func(source string) fspan { return fspan{0, len(source)} }
	type parsedTree struct {
		node *fnode
		err  *formulaError
		none bool // an empty formula, which is valid and gives no value
	}
	parsed := map[int]*parsedTree{}
	deps := map[int][]int{}
	for count, at := range formulas {
		source, _ := formulaExpression(properties[at])
		tree := &parsedTree{}
		switch {
		case count >= MaxFormulas:
			tree.err = ferr(fmt.Sprintf("A database holds at most %d formulas.", MaxFormulas), whole(source))
		case strings.TrimFunc(source, isRustWhitespace) == "":
			tree.none = true
		default:
			node, err := formulaParse(source)
			if err != nil {
				tree.err = err.(*formulaError)
			} else {
				tree.node = node
			}
		}
		var refs []formulaReference
		if tree.node != nil {
			formulaReferences(tree.node, &refs)
		}
		var uses []int
		for _, ref := range refs {
			if index, message := resolveProperty(properties, ref.reference); message == "" &&
				slices.Contains(formulas, index) {
				uses = append(uses, index)
			}
		}
		sort.Ints(uses)
		deps[at] = slices.Compact(uses)
		parsed[at] = tree
	}
	reaches := func(from, target int) bool {
		seen := []int{from}
		stack := append([]int{}, deps[from]...)
		for len(stack) > 0 {
			next := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if next == target {
				return true
			}
			if !slices.Contains(seen, next) {
				seen = append(seen, next)
				stack = append(stack, deps[next]...)
			}
		}
		return false
	}
	props := make([]propInfo, len(properties))
	for i, property := range properties {
		if property.Kind.Type == TypeFormula {
			props[i] = propInfo{err: fmt.Sprintf("\"%s\" has an error.", property.Name)}
		} else {
			ty, message := formulaPropertyType(property.Kind)
			props[i] = propInfo{ty: ty, err: message}
		}
	}
	layers := map[int]int{}
	var done []compiledFormula
	pending := append([]int{}, formulas...)
	for len(pending) > 0 {
		var ready []int
		for _, at := range pending {
			ok := true
			for _, dep := range deps[at] {
				if slices.Contains(pending, dep) && !reaches(dep, dep) {
					ok = false
					break
				}
			}
			if ok {
				ready = append(ready, at)
			}
		}
		// Only formulas in a cycle (and those that read them) are left.
		next := ready
		if len(ready) == 0 {
			next = append([]int{}, pending...)
		}
		for _, at := range next {
			pending = slices.DeleteFunc(pending, func(other int) bool { return other == at })
			source, _ := formulaExpression(properties[at])
			cycle := -1
			for _, dep := range deps[at] {
				if dep == at || reaches(dep, at) {
					cycle = dep
					break
				}
			}
			layer := 0
			for _, dep := range deps[at] {
				if value, ok := layers[dep]; ok {
					layer = max(layer, value)
				}
			}
			layer++
			layers[at] = layer
			tree := parsed[at]
			delete(parsed, at)
			compiled := compiledFormula{index: at}
			switch {
			case tree != nil && tree.err != nil:
				compiled.err = tree.err
			case cycle >= 0:
				compiled.err = ferr(fmt.Sprintf("This formula uses itself through \"%s\".", properties[cycle].Name),
					whole(source))
			case layer > maxFormulaLayers:
				compiled.err = ferr(fmt.Sprintf("This formula reads more than %d formulas in a chain.",
					maxFormulaLayers), whole(source))
			case tree != nil && tree.node != nil:
				checker := &formulaChecker{props: props,
					resolve: func(reference string) (int, string) { return resolveProperty(properties, reference) }}
				ir, ty, err := checker.check(tree.node)
				if err != nil {
					compiled.err = err.(*formulaError)
				} else {
					compiled.ir, compiled.ty = ir, ty
				}
			default:
				compiled.ir, compiled.ty = constIR(emptyVal), tText
			}
			if compiled.err == nil {
				props[at] = propInfo{ty: compiled.ty}
			}
			done = append(done, compiled)
		}
	}
	return done
}

// prepareFormula checks the formula of properties[index] as a client sent it (names or ids) against the
// database; it returns its config to store, with ids in prop("…") and the result type.
func prepareFormula(properties []Property, index int) (FormulaConfig, *formulaError) {
	source, _ := formulaExpression(properties[index])
	if utf8.RuneCountInString(source) > MaxExpressionChars {
		start, count := 0, 0
		for at := range source {
			if count == MaxExpressionChars {
				start = at
				break
			}
			count++
		}
		return FormulaConfig{}, ferr(fmt.Sprintf("A formula has at most %d characters.", MaxExpressionChars),
			fspan{start, len(source)})
	}
	resultType := tText
	for _, compiled := range compileAll(properties) {
		if compiled.index == index {
			if compiled.err != nil {
				return FormulaConfig{}, compiled.err
			}
			resultType = compiled.ty
		}
	}
	var refs []formulaReference
	if strings.TrimFunc(source, isRustWhitespace) != "" {
		node, err := formulaParse(source)
		if err != nil {
			return FormulaConfig{}, err.(*formulaError)
		}
		formulaReferences(node, &refs)
	}
	sort.SliceStable(refs, func(a, b int) bool { return refs[a].span.start > refs[b].span.start })
	stored := source
	for _, ref := range refs {
		if target, message := resolveProperty(properties, ref.reference); message == "" {
			stored = stored[:ref.span.start] + "\"" + properties[target].ID.String() + "\"" + stored[ref.span.end:]
		}
	}
	return FormulaConfig{Expression: stored, ResultType: resultType}, nil
}

type retypedFormula struct {
	index  int
	config FormulaConfig
}

// retypedFormulas are the formulas whose result type changed with the other properties (a referenced property
// changed type or was deleted): their index and new config.
func retypedFormulas(properties []Property) []retypedFormula {
	var out []retypedFormula
	for _, compiled := range compileAll(properties) {
		kind := properties[compiled.index].Kind
		if kind.Type != TypeFormula || compiled.err != nil || compiled.ty == kind.Formula.ResultType {
			continue
		}
		out = append(out, retypedFormula{index: compiled.index,
			config: FormulaConfig{Expression: kind.Formula.Expression, ResultType: compiled.ty}})
	}
	return out
}

func hasFormulas(properties []Property) bool {
	for _, property := range properties {
		if property.Kind.Type == TypeFormula {
			return true
		}
	}
	return false
}

func markUsed(ir *fir, used []bool) {
	switch ir.kind {
	case irProp:
		used[ir.index] = true
	case irConst, irLocal:
	}
	for _, item := range ir.items {
		markUsed(item, used)
	}
	for _, step := range ir.rest {
		markUsed(step.ir, used)
	}
}

// fillScope is what a formula pass reads besides the rows.
type fillScope struct {
	// The reader's IANA zone; an unknown zone reads as UTC.
	tz     string
	people map[id.ID]formulaMember
	// The related pages of the read's relation cells, for page titles.
	pages map[string]RelatedPage
}

// formulaFill writes every formula value of rows into Values: the result in its type's JSON shape, nothing for
// no value, {"error": message} for a failed cell. It never fails the read.
func formulaFill(properties []Property, rows []DatabaseRow, scope fillScope) {
	formulaFillExcept(properties, rows, scope, nil)
}

// formulaFillExcept is formulaFill that keeps the served values (stored values the read put in rows). A served
// formula is still evaluated when an evaluated formula reads it, so that one reads what it reads in formulaFill.
func formulaFillExcept(properties []Property, rows []DatabaseRow, scope fillScope, served map[servedKey]bool) {
	compiled := compileAll(properties)
	if len(compiled) == 0 {
		return
	}
	used := make([]bool, len(properties))
	reads := make([][]bool, len(compiled))
	for i, formula := range compiled {
		reads[i] = make([]bool, len(properties))
		if formula.err == nil {
			markUsed(formula.ir, reads[i])
		}
		for at, read := range reads[i] {
			used[at] = used[at] || read
		}
	}
	names := make([]string, len(properties))
	for i, property := range properties {
		names[i] = property.Name
	}
	ctx := &evalContext{tz: formulaZone(scope.tz), now: time.Now(), people: scope.people,
		deadline: time.Now().Add(formulaReadBudget), names: names}
	evaluate := make([]bool, len(compiled))
	for r := range rows {
		row := &rows[r]
		if row.Values == nil {
			row.Values = map[string]any{}
		}
		some := false
		for i, formula := range compiled {
			evaluate[i] = !served[servedKey{row.ID, properties[formula.index].ID}]
			some = some || evaluate[i]
		}
		if !some {
			continue
		}
		// Until no change: a formula in a cycle can come before one that reads it.
		for changed := true; changed; {
			changed = false
			for i, formula := range compiled {
				if evaluate[i] {
					continue
				}
				for by := range compiled {
					if evaluate[by] && reads[by][formula.index] {
						evaluate[i], changed = true, true
						break
					}
				}
			}
		}
		inputs := make([]formulaInput, len(properties))
		for at, property := range properties {
			if used[at] && property.Kind.Type != TypeFormula {
				raw, present := row.Values[property.ID.String()]
				inputs[at] = formulaInput{val: formulaRead(property.Kind, row, raw, present, scope.pages)}
			}
		}
		for i, formula := range compiled {
			if !evaluate[i] {
				continue
			}
			key := properties[formula.index].ID.String()
			var value fval
			var message string
			switch {
			case formula.err != nil:
				message = formula.err.message
			case time.Now().After(ctx.deadline):
				message = formulaTooSlow
			default:
				m := &machine{ctx: ctx, inputs: inputs, rowID: row.ID}
				result, err := m.run(formula.ir)
				if err != nil {
					message = err.Error()
				} else {
					value = result
				}
			}
			if message != "" {
				row.Values[key] = map[string]any{"error": message}
				inputs[formula.index] = formulaInput{failed: true}
				continue
			}
			if json, ok := value.toJSON(); ok {
				row.Values[key] = json
			} else {
				delete(row.Values, key)
			}
			inputs[formula.index] = formulaInput{val: value}
		}
	}
}

// FormulaPreview is POST …/formula/preview: the result type of expression as the formula of property_id (a new
// property when absent), or its error, and its values for the first rows.
type FormulaPreview struct {
	// number, text, boolean, date, person, page or list<…>; absent with error.
	ResultType *string         `json:"result_type,omitempty"`
	Error      *FormulaProblem `json:"error,omitempty"`
	Samples    []FormulaSample `json:"samples"`
}

type FormulaSample struct {
	RowID id.ID `json:"row_id"`
	// The cell value as GET returns it; absent when empty.
	Value any `json:"value,omitempty"`
}

// formulaPreview previews expression on rows (rows with their computed values filled).
func formulaPreview(properties []Property, propertyID *id.ID, expression string, rows []DatabaseRow,
	scope fillScope) FormulaPreview {
	properties = slices.Clone(properties)
	kind := PropertyKind{Type: TypeFormula, Formula: FormulaConfig{Expression: expression,
		ResultType: tUnknown}}
	index := -1
	if propertyID != nil {
		for i := range properties {
			if properties[i].ID == *propertyID {
				index = i
				break
			}
		}
	}
	if index >= 0 {
		properties[index].Kind = kind
	} else {
		properties = append(properties, Property{ID: id.New(), Kind: kind, Position: math.MaxInt64})
		index = len(properties) - 1
	}
	config, err := prepareFormula(properties, index)
	if err != nil {
		problem := err.problem(expression)
		return FormulaPreview{Error: &problem, Samples: []FormulaSample{}}
	}
	resultType := config.ResultType.name()
	properties[index].Kind = PropertyKind{Type: TypeFormula, Formula: config}
	formulaFill(properties, rows, scope)
	key := properties[index].ID.String()
	samples := make([]FormulaSample, len(rows))
	for i, row := range rows {
		samples[i] = FormulaSample{RowID: row.ID, Value: row.Values[key]}
	}
	return FormulaPreview{ResultType: &resultType, Samples: samples}
}

// formulaChecked is candidate (a formula property, its expression as the client sent it) checked against the
// database's others: stored with ids in prop("…") and its result type.
func formulaChecked(others []Property, candidate Property) (Property, error) {
	if candidate.Kind.Type != TypeFormula {
		return candidate, nil
	}
	source := candidate.Kind.Formula.Expression
	properties := append(slices.Clone(others), candidate)
	index := len(properties) - 1
	formulas := 0
	for _, property := range properties {
		if property.Kind.Type == TypeFormula {
			formulas++
		}
	}
	var config FormulaConfig
	var err *formulaError
	if formulas > MaxFormulas {
		err = ferr(fmt.Sprintf("A database holds at most %d formulas.", MaxFormulas), fspan{0, 0})
	} else {
		config, err = prepareFormula(properties, index)
	}
	if err != nil {
		return Property{}, &FormulaInvalidError{Problem: err.problem(source)}
	}
	candidate.Kind = PropertyKind{Type: TypeFormula, Formula: config}
	return candidate, nil
}

// formulaMembers are the workspace members by user id, for name() and email().
func formulaMembers(ctx context.Context, tx *sql.Tx, workspaceID id.ID) (map[id.ID]formulaMember, error) {
	rows, err := tx.QueryContext(ctx, "SELECT users.id AS id, users.display_name AS name, users.email AS email "+
		"FROM memberships JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1",
		workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[id.ID]formulaMember{}
	for rows.Next() {
		var userID, name, email string
		if err := rows.Scan(&userID, &name, &email); err != nil {
			return nil, err
		}
		if parsed, err := id.Parse(userID); err == nil {
			out[parsed] = formulaMember{name: name, email: email}
		}
	}
	return out, rows.Err()
}

// formulaFillRows is the formula pass of the computed-value layer: every formula value of rows, after the
// relation and rollup passes.
func formulaFillRows(ctx context.Context, tx *sql.Tx, scope ComputeScope, properties []Property, rows []DatabaseRow,
	related map[string]RelatedPage, served map[servedKey]bool) error {
	if len(rows) == 0 || !hasFormulas(properties) {
		return nil
	}
	people, err := formulaMembers(ctx, tx, scope.WorkspaceID)
	if err != nil {
		return err
	}
	formulaFillExcept(properties, rows, fillScope{tz: scope.TZ, people: people, pages: related}, served)
	return nil
}

// refreshTypes stores the new result type of each formula whose type followed a change of the properties it
// reads (a type change or a deletion).
func refreshTypes(ctx context.Context, tx *sql.Tx, properties []Property, now timestamp.Millis) error {
	for _, retyped := range retypedFormulas(properties) {
		properties[retyped.index].Kind = PropertyKind{Type: TypeFormula, Formula: retyped.config}
		if _, err := tx.ExecContext(ctx,
			"UPDATE database_properties SET config_json = $1, updated_at = $2 WHERE id = $3",
			properties[retyped.index].Kind.ConfigText(), now.Int64(), properties[retyped.index].ID.String()); err != nil {
			return err
		}
	}
	return nil
}

// PreviewFormula is expression as the formula of propertyID (a new property when nil): its result type or
// error, and its values on the first PreviewRows rows. It writes nothing.
func (s *Store) PreviewFormula(ctx context.Context, scope ComputeScope, databaseID id.ID, propertyID *id.ID,
	expression string) (FormulaPreview, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return FormulaPreview{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, scope.WorkspaceID, databaseID, scope.ActorID); err != nil {
		return FormulaPreview{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return FormulaPreview{}, err
	}
	if propertyID != nil && findProperty(properties, *propertyID) == nil {
		return FormulaPreview{}, ErrPropertyNotFound
	}
	rows, err := rowsInTx(ctx, tx, databaseID, nil)
	if err != nil {
		return FormulaPreview{}, err
	}
	if len(rows) > PreviewRows {
		rows = rows[:PreviewRows]
	}
	computed, err := computedFill(ctx, tx, scope, databaseID, properties, rows)
	if err != nil {
		return FormulaPreview{}, err
	}
	people, err := formulaMembers(ctx, tx, scope.WorkspaceID)
	if err != nil {
		return FormulaPreview{}, err
	}
	return formulaPreview(properties, propertyID, expression, rows,
		fillScope{tz: scope.TZ, people: people, pages: computed.RelatedPages}), nil
}
