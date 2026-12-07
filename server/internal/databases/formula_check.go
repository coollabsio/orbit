package databases

// The type checker. It turns a parsed formula into IR with property references resolved,
// variables as stack slots and every call checked against its signature (spec 15.5, 15.6). The tree is at most
// maxFormulaDepth deep, so the recursion is bounded.

import (
	"fmt"
	"math"
	"strings"
)

// formulaFunctions are the built-in functions (if, ifs, let, lets and prop compile to their own nodes).
var formulaFunctions = map[string]bool{}

func init() {
	for _, name := range strings.Fields(`empty equal unequal length substring contains lower upper trim replace
		replaceAll repeat format split join link add subtract multiply divide mod pow abs round ceil floor sqrt min
		max sum mean median sign toNumber pi e now today dateAdd dateSubtract dateBetween dateStart dateEnd
		dateRange formatDate parseDate year month date day hour minute week timestamp fromTimestamp name email at
		first last slice concat sort reverse unique includes find findIndex filter some every map flat id`) {
		formulaFunctions[name] = true
	}
}

// formulaUnits are the date units of dateAdd, dateSubtract and dateBetween.
var formulaUnits = []string{"years", "quarters", "months", "weeks", "days", "hours", "minutes"}

func isLambda(name string) bool {
	switch name {
	case "find", "findIndex", "filter", "some", "every", "map":
		return true
	}
	return false
}

type irKind uint8

const (
	irConst irKind = iota
	irList
	// irProp: the value of the property at index of the database's properties.
	irProp
	// irLocal: a variable, a slot of the local stack counted from the bottom.
	irLocal
	irCall
	// irLambda: map, filter and friends; items[1] (the body) runs with current and index pushed.
	irLambda
	// irLet: items[0] is pushed while items[1] runs.
	irLet
	irIf
	irNegate
	irNot
	irBinary
	// irChain: each operator in turn on the value so far and its operand.
	irChain
)

type irStep struct {
	op binaryOp
	ir *fir
}

type fir struct {
	kind  irKind
	val   fval
	items []*fir
	index int    // irProp, irLocal
	fn    string // irCall, irLambda
	op    binaryOp
	rest  []irStep
}

func constIR(value fval) *fir { return &fir{kind: irConst, val: value} }

// propInfo is a property as the checker sees it: its formula type, or why a formula cannot read it.
type propInfo struct {
	ty  FormulaType
	err string
}

type scopeVar struct {
	name string
	ty   FormulaType
}

type formulaChecker struct {
	props   []propInfo
	resolve func(string) (int, string)
	scope   []scopeVar
}

var (
	tNumber  = formulaScalar(FormulaNumber)
	tText    = formulaScalar(FormulaText)
	tBoolean = formulaScalar(FormulaBoolean)
	tDate    = formulaScalar(FormulaDate)
	tPerson  = formulaScalar(FormulaPerson)
	tPage    = formulaScalar(FormulaPage)
	tUnknown = formulaScalar(FormulaUnknown)
)

func fits(a, b FormulaType) bool {
	_, ok := a.unify(b)
	return ok
}

// itemOf is the item type of a list type (Unknown for Unknown).
func itemOf(t FormulaType) (FormulaType, bool) {
	if t.Lists > 0 {
		return t.item(), true
	}
	if t.Base == FormulaUnknown {
		return tUnknown, true
	}
	return FormulaType{}, false
}

func (c *formulaChecker) check(node *fnode) (*fir, FormulaType, error) {
	span := node.span
	switch node.kind {
	case nodeNumber:
		return constIR(numberVal(node.number)), tNumber, nil
	case nodeText:
		return constIR(textVal(node.text)), tText, nil
	case nodeBool:
		return constIR(boolVal(node.flag)), tBoolean, nil
	case nodeList:
		ty := tUnknown
		irs := make([]*fir, 0, len(node.items))
		for _, item := range node.items {
			ir, itemTy, err := c.check(item)
			if err != nil {
				return nil, FormulaType{}, err
			}
			unified, ok := ty.unify(itemTy)
			if !ok {
				return nil, FormulaType{}, ferr(fmt.Sprintf("A list holds one type: found %s and %s.", ty.name(),
					itemTy.name()), item.span)
			}
			ty = unified
			irs = append(irs, ir)
		}
		return &fir{kind: irList, items: irs}, listOf(ty), nil
	case nodeName:
		for slot := len(c.scope) - 1; slot >= 0; slot-- {
			if c.scope[slot].name == node.text {
				return &fir{kind: irLocal, index: slot}, c.scope[slot].ty, nil
			}
		}
		if node.text == "current" || node.text == "index" {
			return nil, FormulaType{}, ferr(fmt.Sprintf("`%s` works only inside map(), filter() and friends.",
				node.text), span)
		}
		return nil, FormulaType{}, ferr(fmt.Sprintf("Unknown name `%s`. Use prop(\"Name\") for a property.",
			node.text), span)
	case nodeNegate:
		ir, err := c.expect(node.items[0], tNumber, "`-`")
		if err != nil {
			return nil, FormulaType{}, err
		}
		return &fir{kind: irNegate, items: []*fir{ir}}, tNumber, nil
	case nodeNot:
		ir, err := c.expect(node.items[0], tBoolean, "`not`")
		if err != nil {
			return nil, FormulaType{}, err
		}
		return &fir{kind: irNot, items: []*fir{ir}}, tBoolean, nil
	case nodeTernary:
		return c.branch(node.items[0], node.items[1], node.items[2], "`?`")
	case nodeBinary:
		left, leftTy, err := c.check(node.items[0])
		if err != nil {
			return nil, FormulaType{}, err
		}
		right, rightTy, err := c.check(node.items[1])
		if err != nil {
			return nil, FormulaType{}, err
		}
		ty, err := binaryType(node.op, leftTy, rightTy, span)
		if err != nil {
			return nil, FormulaType{}, err
		}
		return &fir{kind: irBinary, op: node.op, items: []*fir{left, right}}, ty, nil
	case nodeChain:
		first := node.items[0]
		firstIR, ty, err := c.check(first)
		if err != nil {
			return nil, FormulaType{}, err
		}
		steps := make([]irStep, 0, len(node.rest))
		for _, step := range node.rest {
			rightIR, rightTy, err := c.check(step.node)
			if err != nil {
				return nil, FormulaType{}, err
			}
			if ty, err = binaryType(step.op, ty, rightTy, first.span.to(step.node.span)); err != nil {
				return nil, FormulaType{}, err
			}
			steps = append(steps, irStep{op: step.op, ir: rightIR})
		}
		return &fir{kind: irChain, items: []*fir{firstIR}, rest: steps}, ty, nil
	}
	return c.call(node.text, node.nameSpan, node.items, span)
}

func (c *formulaChecker) expect(node *fnode, ty FormulaType, what string) (*fir, error) {
	ir, found, err := c.check(node)
	if err != nil {
		return nil, err
	}
	if !fits(found, ty) {
		return nil, ferr(fmt.Sprintf("%s needs %s, found %s.", what, ty.article(), found.article()), node.span)
	}
	return ir, nil
}

func (c *formulaChecker) branch(test, then, other *fnode, what string) (*fir, FormulaType, error) {
	testIR, err := c.expect(test, tBoolean, "The condition of "+what)
	if err != nil {
		return nil, FormulaType{}, err
	}
	thenIR, thenTy, err := c.check(then)
	if err != nil {
		return nil, FormulaType{}, err
	}
	otherIR, otherTy, err := c.check(other)
	if err != nil {
		return nil, FormulaType{}, err
	}
	ty, ok := thenTy.unify(otherTy)
	if !ok {
		return nil, FormulaType{}, ferr(fmt.Sprintf("Both results of %s need the same type: found %s and %s.", what,
			thenTy.name(), otherTy.name()), other.span)
	}
	return &fir{kind: irIf, items: []*fir{testIR, thenIR, otherIR}}, ty, nil
}

func (c *formulaChecker) call(name string, nameSpan fspan, args []*fnode, span fspan) (*fir, FormulaType, error) {
	count := func(least, most int) error {
		if len(args) >= least && len(args) <= most {
			return nil
		}
		var wanted string
		switch {
		case least == most:
			wanted = fmt.Sprint(least)
		case most == math.MaxInt:
			wanted = fmt.Sprintf("at least %d", least)
		default:
			wanted = fmt.Sprintf("%d to %d", least, most)
		}
		plural := "s"
		if wanted == "1" {
			plural = ""
		}
		return ferr(fmt.Sprintf("`%s` takes %s argument%s, found %d.", name, wanted, plural, len(args)), span)
	}
	switch name {
	case "prop":
		if err := count(1, 1); err != nil {
			return nil, FormulaType{}, err
		}
		if args[0].kind != nodeText {
			return nil, FormulaType{}, ferr("prop() takes the name of a property in quotes.", args[0].span)
		}
		index, message := c.resolve(args[0].text)
		if message != "" {
			return nil, FormulaType{}, ferr(message, args[0].span)
		}
		info := c.props[index]
		if info.err != "" {
			return nil, FormulaType{}, ferr(info.err, args[0].span)
		}
		return &fir{kind: irProp, index: index}, info.ty, nil
	case "if":
		if err := count(3, 3); err != nil {
			return nil, FormulaType{}, err
		}
		return c.branch(args[0], args[1], args[2], "`if`")
	case "ifs":
		if err := count(2, math.MaxInt); err != nil {
			return nil, FormulaType{}, err
		}
		return c.ifs(args)
	case "let":
		if err := count(3, 3); err != nil {
			return nil, FormulaType{}, err
		}
		return c.lets(args)
	case "lets":
		if err := count(3, math.MaxInt); err != nil {
			return nil, FormulaType{}, err
		}
		if len(args)%2 == 0 {
			return nil, FormulaType{}, ferr("lets() takes pairs of a name and a value, then the result.", span)
		}
		return c.lets(args)
	}
	if !formulaFunctions[name] {
		return nil, FormulaType{}, ferr(fmt.Sprintf("Unknown function `%s`.", name), nameSpan)
	}
	if isLambda(name) {
		if err := count(2, 2); err != nil {
			return nil, FormulaType{}, err
		}
		return c.lambda(name, args[0], args[1])
	}
	irs := make([]*fir, len(args))
	types := make([]FormulaType, len(args))
	spans := make([]fspan, len(args))
	for i, arg := range args {
		ir, ty, err := c.check(arg)
		if err != nil {
			return nil, FormulaType{}, err
		}
		irs[i], types[i], spans[i] = ir, ty, arg.span
	}
	result, err := signature(name, types, spans, span, count)
	if err != nil {
		return nil, FormulaType{}, err
	}
	if (name == "dateAdd" || name == "dateSubtract" || name == "dateBetween") && len(args) > 2 &&
		args[2].kind == nodeText {
		known := false
		for _, unit := range formulaUnits {
			known = known || unit == args[2].text
		}
		if !known {
			return nil, FormulaType{}, ferr(unknownUnit(args[2].text), args[2].span)
		}
	}
	return &fir{kind: irCall, fn: name, items: irs}, result, nil
}

func (c *formulaChecker) ifs(args []*fnode) (*fir, FormulaType, error) {
	pairs := len(args) / 2
	tail, ty := constIR(emptyVal), tUnknown
	if len(args)%2 == 1 {
		var err error
		if tail, ty, err = c.check(args[len(args)-1]); err != nil {
			return nil, FormulaType{}, err
		}
	}
	type branch struct{ test, value *fir }
	branches := make([]branch, 0, pairs)
	for pair := 0; pair < pairs; pair++ {
		test, err := c.expect(args[pair*2], tBoolean, "The condition of `ifs`")
		if err != nil {
			return nil, FormulaType{}, err
		}
		value, valueTy, err := c.check(args[pair*2+1])
		if err != nil {
			return nil, FormulaType{}, err
		}
		unified, ok := ty.unify(valueTy)
		if !ok {
			return nil, FormulaType{}, ferr(fmt.Sprintf("Every result of `ifs` needs the same type: found %s and %s.",
				ty.name(), valueTy.name()), args[pair*2+1].span)
		}
		ty = unified
		branches = append(branches, branch{test, value})
	}
	for i := len(branches) - 1; i >= 0; i-- {
		tail = &fir{kind: irIf, items: []*fir{branches[i].test, branches[i].value, tail}}
	}
	return tail, ty, nil
}

// lets is let(name, value, result) and lets(name, value, …, result).
func (c *formulaChecker) lets(args []*fnode) (*fir, FormulaType, error) {
	pairs := len(args) / 2
	values := make([]*fir, 0, pairs)
	depth := len(c.scope)
	defer func() { c.scope = c.scope[:depth] }()
	for pair := 0; pair < pairs; pair++ {
		if args[pair*2].kind != nodeName {
			return nil, FormulaType{}, ferr("Expected a variable name (letters, no quotes).", args[pair*2].span)
		}
		ir, ty, err := c.check(args[pair*2+1])
		if err != nil {
			return nil, FormulaType{}, err
		}
		c.scope = append(c.scope, scopeVar{name: args[pair*2].text, ty: ty})
		values = append(values, ir)
	}
	ir, ty, err := c.check(args[len(args)-1])
	if err != nil {
		return nil, FormulaType{}, err
	}
	for i := len(values) - 1; i >= 0; i-- {
		ir = &fir{kind: irLet, items: []*fir{values[i], ir}}
	}
	return ir, ty, nil
}

func (c *formulaChecker) lambda(name string, items, body *fnode) (*fir, FormulaType, error) {
	listIR, listTy, err := c.check(items)
	if err != nil {
		return nil, FormulaType{}, err
	}
	item, ok := itemOf(listTy)
	if !ok {
		return nil, FormulaType{}, ferr(fmt.Sprintf("`%s` needs a list, found %s.", name, listTy.article()),
			items.span)
	}
	depth := len(c.scope)
	c.scope = append(c.scope, scopeVar{"current", item}, scopeVar{"index", tNumber})
	bodyIR, bodyTy, err := c.check(body)
	c.scope = c.scope[:depth]
	if err != nil {
		return nil, FormulaType{}, err
	}
	if name != "map" && !fits(bodyTy, tBoolean) {
		return nil, FormulaType{}, ferr(fmt.Sprintf("The test of `%s` needs true/false, found %s.", name,
			bodyTy.article()), body.span)
	}
	var ty FormulaType
	switch name {
	case "find":
		ty = item
	case "findIndex":
		ty = tNumber
	case "filter":
		ty = listOf(item)
	case "map":
		ty = listOf(bodyTy)
	default:
		ty = tBoolean
	}
	return &fir{kind: irLambda, fn: name, items: []*fir{listIR, bodyIR}}, ty, nil
}

// signature is the result type of name called with types, or the error at the first bad argument.
func signature(name string, types []FormulaType, spans []fspan, span fspan,
	count func(int, int) error) (FormulaType, error) {
	arg := func(at int, want FormulaType) error {
		if fits(types[at], want) {
			return nil
		}
		return ferr(fmt.Sprintf("Argument %d of `%s` needs %s, found %s.", at+1, name, want.article(),
			types[at].article()), spans[at])
	}
	listArg := func(at int) (FormulaType, error) {
		item, ok := itemOf(types[at])
		if !ok {
			return FormulaType{}, ferr(fmt.Sprintf("Argument %d of `%s` needs a list, found %s.", at+1, name,
				types[at].article()), spans[at])
		}
		return item, nil
	}
	all := func(want FormulaType) error {
		for at := range types {
			if err := arg(at, want); err != nil {
				return err
			}
		}
		return nil
	}
	from := func(start int, want FormulaType) error {
		for at := start; at < len(types); at++ {
			if err := arg(at, want); err != nil {
				return err
			}
		}
		return nil
	}
	// run runs the checks in order and stops at the first error.
	run := func(result FormulaType, checks ...func() error) (FormulaType, error) {
		for _, check := range checks {
			if err := check(); err != nil {
				return FormulaType{}, err
			}
		}
		return result, nil
	}
	counted := func(least, most int) func() error { return func() error { return count(least, most) } }
	allOf := func(want FormulaType) func() error { return func() error { return all(want) } }
	argOf := func(at int, want FormulaType) func() error { return func() error { return arg(at, want) } }
	switch name {
	case "empty":
		return run(tBoolean, counted(1, 1))
	case "format":
		return run(tText, counted(1, 1))
	case "equal", "unequal":
		if err := count(2, 2); err != nil {
			return FormulaType{}, err
		}
		if !fits(types[0], types[1]) {
			return FormulaType{}, ferr(fmt.Sprintf("`%s` cannot compare %s and %s.", name, types[0].name(),
				types[1].name()), span)
		}
		return tBoolean, nil
	case "length":
		if err := count(1, 1); err != nil {
			return FormulaType{}, err
		}
		if _, ok := itemOf(types[0]); !ok {
			if err := arg(0, tText); err != nil {
				return FormulaType{}, err
			}
		}
		return tNumber, nil
	case "substring":
		return run(tText, counted(2, 3), argOf(0, tText), func() error { return from(1, tNumber) })
	case "contains":
		return run(tBoolean, counted(2, 2), allOf(tText))
	case "lower", "upper", "trim":
		return run(tText, counted(1, 1), allOf(tText))
	case "replace", "replaceAll":
		return run(tText, counted(3, 3), allOf(tText))
	case "repeat":
		return run(tText, counted(2, 2), argOf(0, tText), argOf(1, tNumber))
	case "split":
		return run(listOf(tText), counted(1, 2), allOf(tText))
	case "join":
		return run(tText, counted(1, 2), func() error { _, err := listArg(0); return err }, func() error {
			if len(types) == 2 {
				return arg(1, tText)
			}
			return nil
		})
	case "link":
		return run(tText, counted(2, 2), allOf(tText))
	case "add":
		if err := count(2, 2); err != nil {
			return FormulaType{}, err
		}
		if fits(types[0], tText) && fits(types[1], tText) {
			return tText, nil
		}
		return run(tNumber, allOf(tNumber))
	case "subtract", "multiply", "divide", "mod", "pow":
		return run(tNumber, counted(2, 2), allOf(tNumber))
	case "abs", "ceil", "floor", "sqrt", "sign":
		return run(tNumber, counted(1, 1), allOf(tNumber))
	case "round":
		return run(tNumber, counted(1, 2), allOf(tNumber))
	case "min", "max", "sum", "mean", "median":
		if err := count(1, math.MaxInt); err != nil {
			return FormulaType{}, err
		}
		for at := range types {
			if !fits(types[at], listOf(tNumber)) {
				if err := arg(at, tNumber); err != nil {
					return FormulaType{}, err
				}
			}
		}
		return tNumber, nil
	case "toNumber":
		return run(tNumber, counted(1, 1))
	case "pi", "e":
		return run(tNumber, counted(0, 0))
	case "now", "today":
		return run(tDate, counted(0, 0))
	case "dateAdd", "dateSubtract":
		return run(tDate, counted(3, 3), argOf(0, tDate), argOf(1, tNumber), argOf(2, tText))
	case "dateBetween":
		return run(tNumber, counted(3, 3), argOf(0, tDate), argOf(1, tDate), argOf(2, tText))
	case "dateStart", "dateEnd":
		return run(tDate, counted(1, 1), allOf(tDate))
	case "dateRange":
		return run(tDate, counted(2, 2), allOf(tDate))
	case "formatDate":
		return run(tText, counted(2, 2), argOf(0, tDate), argOf(1, tText))
	case "parseDate":
		return run(tDate, counted(1, 1), allOf(tText))
	case "year", "month", "date", "day", "hour", "minute", "week", "timestamp":
		return run(tNumber, counted(1, 1), allOf(tDate))
	case "fromTimestamp":
		return run(tDate, counted(1, 1), allOf(tNumber))
	case "name", "email":
		if err := count(1, 1); err != nil {
			return FormulaType{}, err
		}
		if fits(types[0], listOf(tPerson)) && types[0] != tUnknown {
			return listOf(tText), nil
		}
		return run(tText, argOf(0, tPerson))
	case "id":
		if err := count(0, 1); err != nil {
			return FormulaType{}, err
		}
		if len(types) > 0 {
			return run(tText, argOf(0, tPage))
		}
		return tText, nil
	case "at":
		if err := count(2, 2); err != nil {
			return FormulaType{}, err
		}
		item, err := listArg(0)
		if err != nil {
			return FormulaType{}, err
		}
		return run(item, argOf(1, tNumber))
	case "first", "last":
		if err := count(1, 1); err != nil {
			return FormulaType{}, err
		}
		return listArg(0)
	case "slice":
		if err := count(2, 3); err != nil {
			return FormulaType{}, err
		}
		return run(types[0], func() error { _, err := listArg(0); return err },
			func() error { return from(1, tNumber) })
	case "concat":
		if err := count(1, math.MaxInt); err != nil {
			return FormulaType{}, err
		}
		ty := listOf(tUnknown)
		for at := range types {
			if _, err := listArg(at); err != nil {
				return FormulaType{}, err
			}
			unified, ok := ty.unify(types[at])
			if !ok {
				return FormulaType{}, ferr(fmt.Sprintf("`concat` joins lists of one type: found %s and %s.",
					ty.name(), types[at].name()), spans[at])
			}
			ty = unified
		}
		return ty, nil
	case "sort":
		if err := count(1, 1); err != nil {
			return FormulaType{}, err
		}
		item, err := listArg(0)
		if err != nil {
			return FormulaType{}, err
		}
		if item.Lists > 0 || item.Base == FormulaPerson || item.Base == FormulaPage {
			return FormulaType{}, ferr(fmt.Sprintf("`sort` cannot order a list of %s.", item.name()), spans[0])
		}
		return types[0], nil
	case "reverse", "unique":
		if err := count(1, 1); err != nil {
			return FormulaType{}, err
		}
		if _, err := listArg(0); err != nil {
			return FormulaType{}, err
		}
		return types[0], nil
	case "includes":
		if err := count(2, 2); err != nil {
			return FormulaType{}, err
		}
		item, err := listArg(0)
		if err != nil {
			return FormulaType{}, err
		}
		if !fits(item, types[1]) {
			return FormulaType{}, ferr(fmt.Sprintf("`includes` looks for %s in this list, found %s.", item.article(),
				types[1].article()), spans[1])
		}
		return tBoolean, nil
	case "flat":
		if err := count(1, 1); err != nil {
			return FormulaType{}, err
		}
		item, err := listArg(0)
		if err != nil {
			return FormulaType{}, err
		}
		if item.Lists > 0 {
			return item, nil
		}
		return types[0], nil
	}
	panic("checked as a lambda: " + name)
}

func binaryType(op binaryOp, left, right FormulaType, span fspan) (FormulaType, error) {
	symbol := op.symbol()
	both := func(ty FormulaType) bool { return fits(left, ty) && fits(right, ty) }
	switch op {
	case opAdd:
		switch {
		case both(tNumber):
			return tNumber, nil
		case both(tText):
			return tText, nil
		}
		hint := ""
		if left == tText || right == tText {
			hint = " Use format() to make text."
		}
		return FormulaType{}, ferr(fmt.Sprintf("`+` cannot add %s and %s.%s", left.name(), right.name(), hint), span)
	case opSubtract, opMultiply, opDivide, opRemainder, opPower:
		if !both(tNumber) {
			return FormulaType{}, ferr(fmt.Sprintf("`%s` needs numbers, found %s and %s.", symbol, left.name(),
				right.name()), span)
		}
		return tNumber, nil
	case opAnd, opOr:
		if !both(tBoolean) {
			return FormulaType{}, ferr(fmt.Sprintf("`%s` needs true/false values, found %s and %s.", symbol,
				left.name(), right.name()), span)
		}
		return tBoolean, nil
	case opEqual, opNotEqual:
		if !fits(left, right) {
			return FormulaType{}, ferr(fmt.Sprintf("`%s` cannot compare %s and %s.", symbol, left.name(),
				right.name()), span)
		}
		return tBoolean, nil
	}
	unified, ok := left.unify(right)
	if !ok || unified.Lists > 0 || unified.Base == FormulaBoolean || unified.Base == FormulaPerson ||
		unified.Base == FormulaPage {
		return FormulaType{}, ferr(fmt.Sprintf("`%s` compares two numbers, texts or dates, found %s and %s.", symbol,
			left.name(), right.name()), span)
	}
	return tBoolean, nil
}
