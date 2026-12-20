package flow

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// ConditionContext supplies node, graph, and run state to condition evaluators.
type ConditionContext struct {
	RunID    string
	Node     *Node
	NodeData *NodeData
	Outputs  map[string]any
	Inputs   map[string]any
	Vars     map[string]string
	State    *WorkflowState
	Graph    *Graph
}

// ConditionFunc evaluates a programmatic edge condition.
type ConditionFunc func(ctx *ConditionContext) (bool, error)

// IsDefaultCondition reports whether cond designates an else/default fallback edge.
func IsDefaultCondition(cond string) bool {
	c := strings.ToLower(strings.TrimSpace(cond))
	return c == "default" || c == "else"
}

// ValidateConditionExpr statically validates the lexical and grammatical structure
// of a declarative edge condition expression without evaluating runtime side effects.
func ValidateConditionExpr(expr string) error {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" || IsDefaultCondition(trimmed) ||
		strings.EqualFold(trimmed, "always") ||
		strings.EqualFold(trimmed, "true") ||
		strings.EqualFold(trimmed, "false") ||
		strings.EqualFold(trimmed, "never") ||
		strings.EqualFold(trimmed, "approved") ||
		strings.EqualFold(trimmed, "rejected") {
		return nil
	}

	tokens, err := tokenizeCond(trimmed)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("empty condition expression")
	}

	p := &condParser{
		tokens:     tokens,
		syntaxOnly: true,
	}
	if _, err := p.parseOr(); err != nil {
		return err
	}
	if p.pos < len(p.tokens) {
		return fmt.Errorf("unexpected token %q in condition %q", p.tokens[p.pos].raw, expr)
	}
	return nil
}

// EvalConditionExpr evaluates a declarative edge condition expression against evalCtx.
// Syntax errors or incompatible comparisons fail closed by returning an error.
func EvalConditionExpr(expr string, evalCtx *ConditionContext) (bool, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" || strings.EqualFold(trimmed, "always") || strings.EqualFold(trimmed, "true") {
		return true, nil
	}
	if strings.EqualFold(trimmed, "false") || strings.EqualFold(trimmed, "never") {
		return false, nil
	}

	tokens, err := tokenizeCond(trimmed)
	if err != nil {
		return false, err
	}
	if len(tokens) == 0 {
		return false, fmt.Errorf("empty condition expression")
	}

	p := &condParser{
		tokens: tokens,
		ctx:    evalCtx,
	}
	val, err := p.parseOr()
	if err != nil {
		return false, err
	}
	if p.pos < len(p.tokens) {
		return false, fmt.Errorf("unexpected token %q in condition %q", p.tokens[p.pos].raw, expr)
	}
	return toBool(val), nil
}

type tokKind int

const (
	tokIdent tokKind = iota
	tokString
	tokNumber
	tokBool
	tokNull
	tokLParen
	tokRParen
	tokLBracket
	tokRBracket
	tokComma
	tokNot
	tokAnd
	tokOr
	tokEq
	tokNeq
	tokGt
	tokGte
	tokLt
	tokLte
)

type condToken struct {
	kind tokKind
	raw  string
	num  float64
	b    bool
}

func tokenizeCond(s string) ([]condToken, error) {
	var tokens []condToken
	i := 0
	for i < len(s) {
		c := s[i]
		if unicode.IsSpace(rune(c)) {
			i++
			continue
		}

		// Two-char operators
		if i+1 < len(s) {
			two := s[i : i+2]
			switch two {
			case "&&":
				tokens = append(tokens, condToken{kind: tokAnd, raw: two})
				i += 2
				continue
			case "||":
				tokens = append(tokens, condToken{kind: tokOr, raw: two})
				i += 2
				continue
			case "==":
				tokens = append(tokens, condToken{kind: tokEq, raw: two})
				i += 2
				continue
			case "!=":
				tokens = append(tokens, condToken{kind: tokNeq, raw: two})
				i += 2
				continue
			case ">=":
				tokens = append(tokens, condToken{kind: tokGte, raw: two})
				i += 2
				continue
			case "<=":
				tokens = append(tokens, condToken{kind: tokLte, raw: two})
				i += 2
				continue
			}
		}

		// Single-char tokens
		switch c {
		case '(':
			tokens = append(tokens, condToken{kind: tokLParen, raw: "("})
			i++
			continue
		case ')':
			tokens = append(tokens, condToken{kind: tokRParen, raw: ")"})
			i++
			continue
		case '[':
			tokens = append(tokens, condToken{kind: tokLBracket, raw: "["})
			i++
			continue
		case ']':
			tokens = append(tokens, condToken{kind: tokRBracket, raw: "]"})
			i++
			continue
		case ',':
			tokens = append(tokens, condToken{kind: tokComma, raw: ","})
			i++
			continue
		case '!':
			tokens = append(tokens, condToken{kind: tokNot, raw: "!"})
			i++
			continue
		case '>':
			tokens = append(tokens, condToken{kind: tokGt, raw: ">"})
			i++
			continue
		case '<':
			tokens = append(tokens, condToken{kind: tokLt, raw: "<"})
			i++
			continue
		case '"', '\'':
			quote := c
			i++
			var buf strings.Builder
			closed := false
			for i < len(s) {
				ch := s[i]
				if ch == '\\' && i+1 < len(s) {
					i++
					switch s[i] {
					case 'n':
						buf.WriteByte('\n')
					case 't':
						buf.WriteByte('\t')
					default:
						buf.WriteByte(s[i])
					}
					i++
					continue
				}
				if ch == quote {
					closed = true
					i++
					break
				}
				buf.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string literal in condition %q", s)
			}
			tokens = append(tokens, condToken{kind: tokString, raw: buf.String()})
			continue
		}

		// Numbers (including negative numbers)
		if isDigit(c) || (c == '-' && i+1 < len(s) && isDigit(s[i+1])) {
			start := i
			if c == '-' {
				i++
			}
			dotSeen := false
			for i < len(s) {
				ch := s[i]
				if isDigit(ch) {
					i++
					continue
				}
				if ch == '.' && !dotSeen && i+1 < len(s) && isDigit(s[i+1]) {
					dotSeen = true
					i++
					continue
				}
				break
			}
			numStr := s[start:i]
			num, err := strconv.ParseFloat(numStr, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid number %q: %w", numStr, err)
			}
			tokens = append(tokens, condToken{kind: tokNumber, raw: numStr, num: num})
			continue
		}

		// Identifiers / dotted paths / keyword operators
		if isIdentStart(c) {
			start := i
			for i < len(s) && isIdentPart(s[i]) {
				i++
			}
			ident := s[start:i]
			switch strings.ToLower(ident) {
			case "true":
				tokens = append(tokens, condToken{kind: tokBool, raw: ident, b: true})
			case "false":
				tokens = append(tokens, condToken{kind: tokBool, raw: ident, b: false})
			case "null", "nil":
				tokens = append(tokens, condToken{kind: tokNull, raw: ident})
			default:
				tokens = append(tokens, condToken{kind: tokIdent, raw: ident})
			}
			continue
		}

		return nil, fmt.Errorf("unexpected character %q in condition %q", c, s)
	}
	return tokens, nil
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || isDigit(c) || c == '.' || c == '-'
}

type condParser struct {
	tokens     []condToken
	pos        int
	ctx        *ConditionContext
	syntaxOnly bool
}

func (p *condParser) peek() (condToken, bool) {
	if p.pos >= len(p.tokens) {
		return condToken{}, false
	}
	return p.tokens[p.pos], true
}

func (p *condParser) next() (condToken, bool) {
	if p.pos >= len(p.tokens) {
		return condToken{}, false
	}
	t := p.tokens[p.pos]
	p.pos++
	return t, true
}

func (p *condParser) parseOr() (any, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokOr {
			break
		}
		p.pos++
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = toBool(left) || toBool(right)
	}
	return left, nil
}

func (p *condParser) parseAnd() (any, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for {
		tok, ok := p.peek()
		if !ok || tok.kind != tokAnd {
			break
		}
		p.pos++
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = toBool(left) && toBool(right)
	}
	return left, nil
}

func (p *condParser) parseUnary() (any, error) {
	if tok, ok := p.peek(); ok && tok.kind == tokNot {
		p.pos++
		val, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return !toBool(val), nil
	}
	return p.parseComparison()
}

func (p *condParser) parseComparison() (any, error) {
	left, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}

	tok, ok := p.peek()
	if !ok {
		return left, nil
	}

	switch tok.kind {
	case tokEq, tokNeq, tokGt, tokGte, tokLt, tokLte:
		p.pos++
		right, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		if p.syntaxOnly {
			return true, nil
		}
		return evalCompare(tok.kind, left, right)
	case tokIdent:
		op := strings.ToLower(tok.raw)
		switch op {
		case "contains", "startswith", "endswith", "in":
			p.pos++
			right, err := p.parsePrimary()
			if err != nil {
				return nil, err
			}
			if p.syntaxOnly {
				return true, nil
			}
			return evalKeywordOp(op, left, right)
		}
	}
	return left, nil
}

func (p *condParser) parsePrimary() (any, error) {
	tok, ok := p.next()
	if !ok {
		return nil, fmt.Errorf("unexpected end of condition expression")
	}

	switch tok.kind {
	case tokLParen:
		val, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		closeTok, ok := p.next()
		if !ok || closeTok.kind != tokRParen {
			return nil, fmt.Errorf("expected closing ')'")
		}
		return val, nil
	case tokLBracket:
		var list []any
		if nextTok, ok := p.peek(); ok && nextTok.kind == tokRBracket {
			p.pos++
			return list, nil
		}
		for {
			item, err := p.parsePrimary()
			if err != nil {
				return nil, err
			}
			list = append(list, item)
			sep, ok := p.next()
			if !ok {
				return nil, fmt.Errorf("unterminated list literal")
			}
			if sep.kind == tokRBracket {
				break
			}
			if sep.kind != tokComma {
				return nil, fmt.Errorf("expected ',' or ']' in list literal, got %q", sep.raw)
			}
		}
		return list, nil
	case tokString:
		return tok.raw, nil
	case tokNumber:
		return tok.num, nil
	case tokBool:
		return tok.b, nil
	case tokNull:
		return nil, nil
	case tokIdent:
		if p.syntaxOnly {
			return nil, nil
		}
		return resolveConditionPath(tok.raw, p.ctx), nil
	default:
		return nil, fmt.Errorf("unexpected token %q", tok.raw)
	}
}

func resolveConditionPath(path string, ctx *ConditionContext) any {
	if ctx == nil {
		return nil
	}
	switch path {
	case "approved":
		if ctx.Outputs != nil {
			if v, ok := ctx.Outputs["approved"]; ok {
				return v
			}
		}
		return nil
	case "rejected":
		if ctx.Outputs != nil {
			if d, ok := ctx.Outputs["decision"].(string); ok && strings.EqualFold(d, "rejected") {
				return true
			}
			if v, ok := ctx.Outputs["approved"].(bool); ok {
				return !v
			}
		}
		return false
	case "status":
		if ctx.NodeData != nil {
			return ctx.NodeData.Status
		}
		return ""
	case "attempts":
		if ctx.NodeData != nil {
			return float64(ctx.NodeData.Attempts)
		}
		return float64(0)
	case "step_count":
		if ctx.State != nil {
			return float64(ctx.State.StepCount)
		}
		return float64(0)
	}

	if strings.HasPrefix(path, "outputs.") {
		return lookupDotPath(ctx.Outputs, strings.TrimPrefix(path, "outputs."))
	}
	if strings.HasPrefix(path, "inputs.") {
		return lookupDotPath(ctx.Inputs, strings.TrimPrefix(path, "inputs."))
	}
	if strings.HasPrefix(path, "vars.") {
		if ctx.Vars == nil {
			return nil
		}
		v, ok := ctx.Vars[strings.TrimPrefix(path, "vars.")]
		if !ok {
			return nil
		}
		return v
	}
	if strings.HasPrefix(path, "nodes.") {
		rest := strings.TrimPrefix(path, "nodes.")
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 || ctx.State == nil {
			return nil
		}
		nodeID := rest[:dot]
		field := rest[dot+1:]
		nd := ctx.State.Nodes[nodeID]
		if nd == nil {
			return nil
		}
		switch {
		case field == "status":
			return nd.Status
		case field == "attempts":
			return float64(nd.Attempts)
		case strings.HasPrefix(field, "outputs."):
			return lookupDotPath(nd.Outputs, strings.TrimPrefix(field, "outputs."))
		case strings.HasPrefix(field, "inputs."):
			return lookupDotPath(nd.Inputs, strings.TrimPrefix(field, "inputs."))
		}
	}
	return nil
}

func lookupDotPath(m map[string]any, dotPath string) any {
	if len(m) == 0 || dotPath == "" {
		return nil
	}
	parts := strings.Split(dotPath, ".")
	var cur any = m
	for _, part := range parts {
		mp, ok := cur.(map[string]any)
		if !ok || mp == nil {
			return nil
		}
		cur, ok = mp[part]
		if !ok {
			return nil
		}
	}
	return cur
}

func evalCompare(op tokKind, left, right any) (bool, error) {
	if op == tokEq || op == tokNeq {
		eq := valuesEqual(left, right)
		if op == tokEq {
			return eq, nil
		}
		return !eq, nil
	}

	ln, lok := toFloat(left)
	rn, rok := toFloat(right)
	if lok && rok {
		switch op {
		case tokGt:
			return ln > rn, nil
		case tokGte:
			return ln >= rn, nil
		case tokLt:
			return ln < rn, nil
		case tokLte:
			return ln <= rn, nil
		}
	}

	ls, lokS := left.(string)
	rs, rokS := right.(string)
	if lokS && rokS {
		switch op {
		case tokGt:
			return ls > rs, nil
		case tokGte:
			return ls >= rs, nil
		case tokLt:
			return ls < rs, nil
		case tokLte:
			return ls <= rs, nil
		}
	}

	return false, fmt.Errorf("cannot compare %T and %T", left, right)
}

func evalKeywordOp(op string, left, right any) (bool, error) {
	switch op {
	case "contains":
		if list, ok := rightSlice(left); ok {
			for _, item := range list {
				if valuesEqual(item, right) {
					return true, nil
				}
			}
			return false, nil
		}
		ls, lok := left.(string)
		rs, rok := right.(string)
		if !lok || !rok {
			return false, nil
		}
		return strings.Contains(ls, rs), nil
	case "startswith":
		ls, lok := left.(string)
		rs, rok := right.(string)
		if !lok || !rok {
			return false, nil
		}
		return strings.HasPrefix(ls, rs), nil
	case "endswith":
		ls, lok := left.(string)
		rs, rok := right.(string)
		if !lok || !rok {
			return false, nil
		}
		return strings.HasSuffix(ls, rs), nil
	case "in":
		list, ok := rightSlice(right)
		if !ok {
			return false, fmt.Errorf("right operand of 'in' must be a list")
		}
		for _, item := range list {
			if valuesEqual(left, item) {
				return true, nil
			}
		}
		return false, nil
	default:
		return false, fmt.Errorf("unsupported operator %q", op)
	}
}

func rightSlice(v any) ([]any, bool) {
	switch s := v.(type) {
	case []any:
		return s, true
	case []string:
		out := make([]any, len(s))
		for i, item := range s {
			out[i] = item
		}
		return out, true
	default:
		return nil, false
	}
}

func valuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if an, aok := toFloat(a); aok {
		if bn, bok := toFloat(b); bok {
			return an == bn
		}
	}
	if ab, aok := a.(bool); aok {
		if bb, bok := b.(bool); bok {
			return ab == bb
		}
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}

func toBool(v any) bool {
	if v == nil {
		return false
	}
	switch val := v.(type) {
	case bool:
		return val
	case string:
		return val != ""
	case int:
		return val != 0
	case int64:
		return val != 0
	case float64:
		return val != 0
	case []any:
		return len(val) > 0
	case map[string]any:
		return len(val) > 0
	default:
		return true
	}
}
