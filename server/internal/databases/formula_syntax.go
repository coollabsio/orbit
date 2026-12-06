package databases

// Lexer and parser of the formula grammar (spec 15.4). The parser caps nesting while it
// recurses and counts nodes as it builds them, so an untrusted expression cannot overflow the stack or build a
// large tree.

import (
	"fmt"
	"strconv"
	"unicode/utf8"
)

const (
	MaxExpressionChars = 2_000
	maxFormulaNodes    = 500
	maxFormulaDepth    = 32
	maxFormulaSteps    = 2_000
	maxFormulaList     = 1_000
	maxFormulaResult   = 10_000
	MaxFormulas        = 20
	// maxFormulaLayers: formulas that read formulas, at most this many in a chain (Notion's layer limit).
	maxFormulaLayers = 15
	// PreviewRows: rows a preview computes.
	PreviewRows = 10
)

// fspan is a byte range of the expression.
type fspan struct{ start, end int }

func (s fspan) to(other fspan) fspan { return fspan{s.start, other.end} }

// formulaError is a parse or type error of a formula, at a place in its expression.
type formulaError struct {
	message string
	span    fspan
}

func (e *formulaError) Error() string { return e.message }

func ferr(message string, span fspan) *formulaError {
	return &formulaError{message: message, span: span}
}

// problem is the error as the API returns it, with UTF-16 offsets into source (JavaScript string indexes).
func (e *formulaError) problem(source string) FormulaProblem {
	utf16 := func(at int) int {
		if at > len(source) {
			at = len(source)
		}
		for at > 0 && at < len(source) && !utf8.RuneStart(source[at]) {
			at--
		}
		count := 0
		for _, r := range source[:at] {
			if r >= 0x10000 {
				count += 2
			} else {
				count++
			}
		}
		return count
	}
	return FormulaProblem{Message: e.message, Start: utf16(e.span.start), End: utf16(e.span.end)}
}

type tokKind uint8

const (
	tokNumber tokKind = iota
	tokText
	tokName
	tokLParen
	tokRParen
	tokLBracket
	tokRBracket
	tokComma
	tokDot
	tokQuestion
	tokColon
	tokPlus
	tokMinus
	tokStar
	tokSlash
	tokPercent
	tokCaret
	tokEqEq
	tokNotEq
	tokLt
	tokLe
	tokGt
	tokGe
	tokAndAnd
	tokOrOr
	tokBang
	tokEnd
)

var tokSymbols = map[tokKind]string{tokLParen: "(", tokRParen: ")", tokLBracket: "[", tokRBracket: "]",
	tokComma: ",", tokDot: ".", tokQuestion: "?", tokColon: ":", tokPlus: "+", tokMinus: "-", tokStar: "*",
	tokSlash: "/", tokPercent: "%", tokCaret: "^", tokEqEq: "==", tokNotEq: "!=", tokLt: "<", tokLe: "<=",
	tokGt: ">", tokGe: ">=", tokAndAnd: "&&", tokOrOr: "||", tokBang: "!"}

type ftoken struct {
	kind   tokKind
	number float64
	text   string // tokText, tokName
	span   fspan
}

func (t ftoken) describe() string {
	switch t.kind {
	case tokNumber:
		return "the number " + formatNumber(t.number)
	case tokText:
		return "a text"
	case tokName:
		return "`" + t.text + "`"
	case tokEnd:
		return "the end of the formula"
	}
	return "`" + tokSymbols[t.kind] + "`"
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func formulaLex(source string) ([]ftoken, error) {
	var tokens []ftoken
	twos := map[string]tokKind{"==": tokEqEq, "!=": tokNotEq, "<=": tokLe, ">=": tokGe, "&&": tokAndAnd,
		"||": tokOrOr}
	ones := map[byte]tokKind{'(': tokLParen, ')': tokRParen, '[': tokLBracket, ']': tokRBracket, ',': tokComma,
		'.': tokDot, '?': tokQuestion, ':': tokColon, '+': tokPlus, '-': tokMinus, '*': tokStar, '/': tokSlash,
		'%': tokPercent, '^': tokCaret, '<': tokLt, '>': tokGt, '!': tokBang}
	at := 0
	for at < len(source) {
		start := at
		b := source[at]
		switch b {
		case ' ', '\t', '\n', '\r', '\f':
			at++
			continue
		}
		if at+2 <= len(source) {
			if kind, ok := twos[source[at:at+2]]; ok {
				tokens = append(tokens, ftoken{kind: kind, span: fspan{start, start + 2}})
				at += 2
				continue
			}
		}
		if kind, ok := ones[b]; ok {
			tokens = append(tokens, ftoken{kind: kind, span: fspan{start, start + 1}})
			at++
			continue
		}
		switch {
		case b == '"':
			text, end, err := lexText(source, at)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, ftoken{kind: tokText, text: text, span: fspan{start, end}})
			at = end
		case isDigit(b):
			end := numberEnd(source, at)
			number, err := strconv.ParseFloat(source[at:end], 64)
			if err != nil && !isRangeError(err) || isInfOrNaN(number) {
				return nil, ferr("This number is too large.", fspan{at, end})
			}
			tokens = append(tokens, ftoken{kind: tokNumber, number: number, span: fspan{start, end}})
			at = end
		case b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_':
			end := at
			for end < len(source) && (isDigit(source[end]) || source[end] >= 'a' && source[end] <= 'z' ||
				source[end] >= 'A' && source[end] <= 'Z' || source[end] == '_') {
				end++
			}
			tokens = append(tokens, ftoken{kind: tokName, text: source[at:end], span: fspan{start, end}})
			at = end
		default:
			_, size := utf8.DecodeRuneInString(source[at:])
			return nil, ferr(fmt.Sprintf("Unexpected `%s`.", source[at:at+size]), fspan{at, at + size})
		}
	}
	tokens = append(tokens, ftoken{kind: tokEnd, span: fspan{len(source), len(source)}})
	return tokens, nil
}

func isRangeError(err error) bool {
	numErr, ok := err.(*strconv.NumError)
	return ok && numErr.Err == strconv.ErrRange
}

// lexText is a string from its opening quote at start: the text and the index after the closing quote.
func lexText(source string, start int) (string, int, error) {
	var text []byte
	at := start + 1
	for at < len(source) {
		r, size := utf8.DecodeRuneInString(source[at:])
		switch r {
		case '"':
			return string(text), at + size, nil
		case '\\':
			if at+1 >= len(source) {
				return "", 0, ferr("This text has no closing `\"`.", fspan{start, len(source)})
			}
			next, nextSize := utf8.DecodeRuneInString(source[at+1:])
			switch next {
			case '"':
				text = append(text, '"')
			case '\\':
				text = append(text, '\\')
			case 'n':
				text = append(text, '\n')
			default:
				return "", 0, ferr(fmt.Sprintf("Unknown escape `\\%c`. Use \\\", \\\\ or \\n.", next),
					fspan{at, at + 1 + nextSize})
			}
			at += 1 + nextSize
			continue
		}
		text = append(text, source[at:at+size]...)
		at += size
	}
	return "", 0, ferr("This text has no closing `\"`.", fspan{start, len(source)})
}

func numberEnd(source string, start int) int {
	digits := func(at int) int {
		for at < len(source) && isDigit(source[at]) {
			at++
		}
		return at
	}
	end := digits(start)
	if end < len(source) && source[end] == '.' && end+1 < len(source) && isDigit(source[end+1]) {
		end = digits(end + 1)
	}
	if end < len(source) && (source[end] == 'e' || source[end] == 'E') {
		sign := 0
		if end+1 < len(source) && source[end+1] == '-' {
			sign = 1
		}
		if end+1+sign < len(source) && isDigit(source[end+1+sign]) {
			end = digits(end + 1 + sign)
		}
	}
	return end
}

type binaryOp uint8

const (
	opAdd binaryOp = iota
	opSubtract
	opMultiply
	opDivide
	opRemainder
	opPower
	opEqual
	opNotEqual
	opLess
	opLessEqual
	opGreater
	opGreaterEqual
	opAnd
	opOr
)

var opSymbols = [...]string{"+", "-", "*", "/", "%", "^", "==", "!=", "<", "<=", ">", ">=", "and", "or"}

func (op binaryOp) symbol() string { return opSymbols[op] }

type nodeKind uint8

const (
	nodeNumber nodeKind = iota
	nodeText
	nodeBool
	nodeList
	// nodeName: a let variable, current or index.
	nodeName
	// nodeCall: f(a, b), and a.f(b) as f(a, b).
	nodeCall
	nodeNegate
	nodeNot
	nodeBinary
	// nodeChain: a left-to-right run of or, and, +/- or */%: flat, so its length adds no depth.
	nodeChain
	nodeTernary
)

type chainStep struct {
	op   binaryOp
	node *fnode
}

type fnode struct {
	kind     nodeKind
	span     fspan
	number   float64
	text     string // nodeText; nodeName and nodeCall: the name
	flag     bool
	nameSpan fspan
	items    []*fnode // nodeList items, nodeCall args, nodeNegate/nodeNot [inner], nodeBinary [left, right],
	// nodeTernary [test, then, other], nodeChain [first]
	op   binaryOp
	rest []chainStep
}

// formulaParse parses source, at most maxFormulaNodes nodes and maxFormulaDepth levels deep.
func formulaParse(source string) (*fnode, error) {
	tokens, err := formulaLex(source)
	if err != nil {
		return nil, err
	}
	p := &fparser{tokens: tokens}
	node, err := p.expr()
	if err != nil {
		return nil, err
	}
	next := p.peek()
	if next.kind != tokEnd {
		return nil, ferr(fmt.Sprintf("Unexpected %s after the end of the formula.", next.describe()), next.span)
	}
	if nodeDepth(node) > maxFormulaDepth {
		return nil, tooDeep(node.span)
	}
	return node, nil
}

func tooDeep(span fspan) *formulaError {
	return ferr(fmt.Sprintf("This formula is nested too deeply (at most %d levels).", maxFormulaDepth), span)
}

func nodeDepth(node *fnode) int {
	children := 0
	switch node.kind {
	case nodeNumber, nodeText, nodeBool, nodeName:
		return 1
	case nodeChain:
		children = nodeDepth(node.items[0])
		for _, step := range node.rest {
			children = max(children, nodeDepth(step.node))
		}
	default:
		for _, item := range node.items {
			children = max(children, nodeDepth(item))
		}
	}
	return children + 1
}

type fparser struct {
	tokens []ftoken
	at     int
	nodes  int
	depth  int
}

func (p *fparser) peek() ftoken { return p.tokens[p.at] }

func (p *fparser) next() ftoken {
	token := p.tokens[p.at]
	if token.kind != tokEnd {
		p.at++
	}
	return token
}

func (p *fparser) eat(kind tokKind) bool {
	if p.peek().kind == kind {
		p.next()
		return true
	}
	return false
}

func (p *fparser) eatName(name string) bool {
	if token := p.peek(); token.kind == tokName && token.text == name {
		p.next()
		return true
	}
	return false
}

func (p *fparser) expect(kind tokKind, after string) (fspan, error) {
	token := p.peek()
	if token.kind == kind {
		p.next()
		return token.span, nil
	}
	return fspan{}, ferr(fmt.Sprintf("Expected `%s` %s, found %s.", tokSymbols[kind], after, token.describe()),
		token.span)
}

func (p *fparser) node(node *fnode) (*fnode, error) {
	if err := p.count(node.span); err != nil {
		return nil, err
	}
	return node, nil
}

func (p *fparser) count(span fspan) error {
	p.nodes++
	if p.nodes > maxFormulaNodes {
		return ferr(fmt.Sprintf("This formula is too long (at most %d parts).", maxFormulaNodes), span)
	}
	return nil
}

func (p *fparser) enter() error {
	p.depth++
	if p.depth > maxFormulaDepth {
		return tooDeep(p.peek().span)
	}
	return nil
}

func (p *fparser) expr() (*fnode, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	node, err := p.ternary()
	p.depth--
	return node, err
}

func (p *fparser) ternary() (*fnode, error) {
	test, err := p.or()
	if err != nil {
		return nil, err
	}
	if !p.eat(tokQuestion) {
		return test, nil
	}
	then, err := p.expr()
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(tokColon, "after the `?` branch"); err != nil {
		return nil, err
	}
	other, err := p.expr()
	if err != nil {
		return nil, err
	}
	return p.node(&fnode{kind: nodeTernary, items: []*fnode{test, then, other}, span: test.span.to(other.span)})
}

// chain is operands joined by the operators op eats, one node per operator.
func (p *fparser) chain(operand func() (*fnode, error), op func() (binaryOp, bool)) (*fnode, error) {
	first, err := operand()
	if err != nil {
		return nil, err
	}
	var rest []chainStep
	for {
		next, ok := op()
		if !ok {
			break
		}
		right, err := operand()
		if err != nil {
			return nil, err
		}
		if err := p.count(first.span.to(right.span)); err != nil {
			return nil, err
		}
		rest = append(rest, chainStep{op: next, node: right})
	}
	if len(rest) == 0 {
		return first, nil
	}
	return &fnode{kind: nodeChain, items: []*fnode{first}, rest: rest,
		span: first.span.to(rest[len(rest)-1].node.span)}, nil
}

func (p *fparser) or() (*fnode, error) {
	return p.chain(p.and, func() (binaryOp, bool) { return opOr, p.eat(tokOrOr) || p.eatName("or") })
}

func (p *fparser) and() (*fnode, error) {
	return p.chain(p.not, func() (binaryOp, bool) { return opAnd, p.eat(tokAndAnd) || p.eatName("and") })
}

func (p *fparser) not() (*fnode, error) {
	start := p.peek().span
	if p.eat(tokBang) || p.eatName("not") {
		if err := p.enter(); err != nil {
			return nil, err
		}
		inner, err := p.not()
		p.depth--
		if err != nil {
			return nil, err
		}
		return p.node(&fnode{kind: nodeNot, items: []*fnode{inner}, span: start.to(inner.span)})
	}
	return p.compare()
}

func (p *fparser) compare() (*fnode, error) {
	left, err := p.add()
	if err != nil {
		return nil, err
	}
	var op binaryOp
	switch p.peek().kind {
	case tokEqEq:
		op = opEqual
	case tokNotEq:
		op = opNotEqual
	case tokLt:
		op = opLess
	case tokLe:
		op = opLessEqual
	case tokGt:
		op = opGreater
	case tokGe:
		op = opGreaterEqual
	default:
		return left, nil
	}
	p.next()
	right, err := p.add()
	if err != nil {
		return nil, err
	}
	return p.node(&fnode{kind: nodeBinary, op: op, items: []*fnode{left, right}, span: left.span.to(right.span)})
}

func (p *fparser) add() (*fnode, error) {
	return p.chain(p.mul, func() (binaryOp, bool) {
		switch p.peek().kind {
		case tokPlus:
			p.next()
			return opAdd, true
		case tokMinus:
			p.next()
			return opSubtract, true
		}
		return 0, false
	})
}

func (p *fparser) mul() (*fnode, error) {
	return p.chain(p.unary, func() (binaryOp, bool) {
		switch p.peek().kind {
		case tokStar:
			p.next()
			return opMultiply, true
		case tokSlash:
			p.next()
			return opDivide, true
		case tokPercent:
			p.next()
			return opRemainder, true
		}
		return 0, false
	})
}

func (p *fparser) unary() (*fnode, error) {
	start := p.peek().span
	if p.eat(tokMinus) {
		if err := p.enter(); err != nil {
			return nil, err
		}
		inner, err := p.unary()
		p.depth--
		if err != nil {
			return nil, err
		}
		return p.node(&fnode{kind: nodeNegate, items: []*fnode{inner}, span: start.to(inner.span)})
	}
	return p.power()
}

func (p *fparser) power() (*fnode, error) {
	base, err := p.postfix()
	if err != nil {
		return nil, err
	}
	if !p.eat(tokCaret) {
		return base, nil
	}
	if err := p.enter(); err != nil {
		return nil, err
	}
	exponent, err := p.unary()
	p.depth--
	if err != nil {
		return nil, err
	}
	return p.node(&fnode{kind: nodeBinary, op: opPower, items: []*fnode{base, exponent},
		span: base.span.to(exponent.span)})
}

func (p *fparser) postfix() (*fnode, error) {
	node, err := p.primary()
	if err != nil {
		return nil, err
	}
	for p.eat(tokDot) {
		token := p.next()
		if token.kind != tokName {
			return nil, ferr(fmt.Sprintf("Expected a function name after `.`, found %s.", token.describe()),
				token.span)
		}
		name := token.text
		if _, err := p.expect(tokLParen, "after `."+name+"`"); err != nil {
			return nil, err
		}
		args := []*fnode{node}
		end, err := p.args(&args, name)
		if err != nil {
			return nil, err
		}
		if node, err = p.node(&fnode{kind: nodeCall, text: name, nameSpan: token.span, items: args,
			span: args[0].span.to(end)}); err != nil {
			return nil, err
		}
	}
	return node, nil
}

// args is the arguments after ( up to and with ); returns the span of ).
func (p *fparser) args(args *[]*fnode, name string) (fspan, error) {
	if p.eat(tokRParen) {
		return p.tokens[p.at-1].span, nil
	}
	for {
		arg, err := p.expr()
		if err != nil {
			return fspan{}, err
		}
		*args = append(*args, arg)
		if !p.eat(tokComma) {
			return p.expect(tokRParen, "after the arguments of `"+name+"`")
		}
	}
}

func (p *fparser) primary() (*fnode, error) {
	token := p.next()
	span := token.span
	switch token.kind {
	case tokNumber:
		return p.node(&fnode{kind: nodeNumber, number: token.number, span: span})
	case tokText:
		return p.node(&fnode{kind: nodeText, text: token.text, span: span})
	case tokLParen:
		inner, err := p.expr()
		if err != nil {
			return nil, err
		}
		end, err := p.expect(tokRParen, "to close `(`")
		if err != nil {
			return nil, err
		}
		copied := *inner
		copied.span = span.to(end)
		return &copied, nil
	case tokLBracket:
		var items []*fnode
		if !p.eat(tokRBracket) {
			for {
				item, err := p.expr()
				if err != nil {
					return nil, err
				}
				items = append(items, item)
				if !p.eat(tokComma) {
					break
				}
			}
			if _, err := p.expect(tokRBracket, "to close the list"); err != nil {
				return nil, err
			}
		}
		end := p.tokens[p.at-1].span
		return p.node(&fnode{kind: nodeList, items: items, span: span.to(end)})
	case tokName:
		switch {
		case token.text == "true":
			return p.node(&fnode{kind: nodeBool, flag: true, span: span})
		case token.text == "false":
			return p.node(&fnode{kind: nodeBool, span: span})
		case p.eat(tokLParen):
			var args []*fnode
			end, err := p.args(&args, token.text)
			if err != nil {
				return nil, err
			}
			return p.node(&fnode{kind: nodeCall, text: token.text, nameSpan: span, items: args, span: span.to(end)})
		}
		return p.node(&fnode{kind: nodeName, text: token.text, span: span})
	}
	return nil, ferr(fmt.Sprintf("Expected a value, found %s.", token.describe()), span)
}
