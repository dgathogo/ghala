package parser

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// ParseError records the position and description of a syntax error.
type ParseError struct {
	Pos token.Pos
	Msg string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("syntax error at line %d, column %d: %s", e.Pos.Line, e.Pos.Column, e.Msg)
}

// Precedence levels, loosest first, matching PRQL's operator table. Function
// application binds loosest of all, so `sum a + b` is `sum (a + b)` and a nested
// call must be parenthesized: `f (g x)`, not `f g x`. An expression-level pipe
// (`x | in coll`) binds looser still, so it is only reachable where a full
// expression is expected (inside parentheses or a transform argument). All
// comparisons share one level, `**` is right-associative, and `..` binds tighter
// than `**` but looser than unary.
const (
	precLowest         int = iota // entry sentinel: parse a full expression
	precArrow                     // -> (function definition)
	precInto                      // into (postfix variable binding)
	precPipe                      // | (expression-level pipe)
	precFuncApply                 // whitespace function application
	precOr                        // ||
	precAnd                       // &&
	precCoalesce                  // ??
	precCompare                   // == != < <= > >= ~=
	precAdditive                  // + -
	precMultiplicative            // * / // %
	precPow                       // ** (right-associative)
	precRange                     // ..
	precUnary                     // - + ! ==
	precMember                    // .
)

const maxExprDepth = 500

// Parser parses PRQL tokens into AST nodes.
type Parser struct {
	tokens       []token.Token
	pos          int
	depth        int
	source       string         // original input, for capturing source spans
	params       map[string]int // named parameter -> positional index
	nextParam    int
	numericParam bool // a numeric id ($1) has been seen
	namedParam   bool // a named id ($id) has been seen
}

func NewParser(tokens []token.Token) *Parser {
	return &Parser{tokens: tokens, pos: 0}
}

// newParser builds a parser that retains the source text, so constructs that
// store their source verbatim (a column CHECK predicate) can slice it.
func newParser(tokens []token.Token, source string) *Parser {
	return &Parser{tokens: tokens, pos: 0, source: source}
}

func (p *Parser) cur() token.Token {
	if p.pos >= len(p.tokens) {
		lastPos := token.Pos{Line: 1, Column: 1}
		if len(p.tokens) > 0 {
			lastPos = p.tokens[len(p.tokens)-1].Pos
		}
		return token.Token{Type: token.TokenEOF, Literal: "", Pos: lastPos}
	}
	return p.tokens[p.pos]
}

func (p *Parser) advance() token.Token {
	tok := p.cur()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

// peek returns the token after the current one, or EOF at the end of input.
func (p *Parser) peek() token.Token {
	if p.pos+1 >= len(p.tokens) {
		return token.Token{Type: token.TokenEOF}
	}
	return p.tokens[p.pos+1]
}

func (p *Parser) curPrecedence() int {
	return p.precedenceOf(p.cur())
}

func (p *Parser) precedenceOf(tok token.Token) int {
	switch tok.Type {
	case token.TokenPipe:
		return precPipe
	case token.TokenOr:
		return precOr
	case token.TokenAnd:
		return precAnd
	case token.TokenCoalesce:
		return precCoalesce
	case token.TokenEq,
		token.TokenNeq,
		token.TokenLt,
		token.TokenLte,
		token.TokenGt,
		token.TokenGte,
		token.TokenRegex,
		token.TokenTilde:
		return precCompare
	case token.TokenPlus, token.TokenMinus:
		return precAdditive
	case token.TokenStar, token.TokenSlash, token.TokenIntDiv, token.TokenPercent:
		return precMultiplicative
	case token.TokenPow:
		return precPow
	case token.TokenRange:
		return precRange
	case token.TokenDot:
		return precMember
	case token.TokenKeyword:
		if tok.Literal == "into" {
			return precInto
		}
	}
	if startsExpr(tok) {
		return precFuncApply
	}
	return precLowest
}

// startsExpr reports whether tok can begin an expression, and therefore whether
// it can begin a function-call argument in whitespace application.
func startsExpr(tok token.Token) bool {
	switch tok.Type {
	case token.TokenIdentifier, token.TokenNumber, token.TokenString, token.TokenDate,
		token.TokenQuotedIdent, token.TokenParam, token.TokenFString, token.TokenSString,
		token.TokenLBrack, token.TokenLBrace, token.TokenLParen, token.TokenNot, token.TokenRange:
		return true
	case token.TokenKeyword:
		switch tok.Literal {
		case "true", "false", "null", "this", "that":
			return true
		}
	}
	return false
}

// spaceAfter reports whether inline whitespace separates the token just
// consumed from the one that follows it. It must be called with p.pos pointing
// at the token after the consumed one.
func (p *Parser) spaceAfter() bool {
	if p.pos >= len(p.tokens) {
		return false
	}
	return p.tokens[p.pos].SpaceBefore
}

// paramIndex returns the positional index bound to a parameter name. Numeric
// ids (`$3`) are positional — the index is the number, matching PRQL's note that
// most engines only support numeric positional ids. Named ids (`$id`) are
// assigned indices by first appearance. Mixing the two kinds is rejected.
func (p *Parser) paramIndex(name string) (int, error) {
	if isAllDigits(name) {
		if p.namedParam {
			return 0, errors.New("cannot mix numeric and named parameters")
		}
		p.numericParam = true
		n, err := strconv.Atoi(name)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("invalid parameter id %q", name)
		}
		return n, nil
	}

	if p.numericParam {
		return 0, errors.New("cannot mix numeric and named parameters")
	}
	p.namedParam = true
	if p.params == nil {
		p.params = make(map[string]int)
	}
	if idx, ok := p.params[name]; ok {
		return idx, nil
	}
	p.nextParam++
	p.params[name] = p.nextParam
	return p.nextParam, nil
}

// isAllDigits reports whether s is a non-empty string of ASCII digits.
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// resetParams clears the parameter binding table at the start of a statement.
func (p *Parser) resetParams() {
	p.params = nil
	p.nextParam = 0
	p.numericParam = false
	p.namedParam = false
}

// ParseExpr parses a PRQL expression string into an ast.Expr AST node.
func ParseExpr(input string) (ast.Expr, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer tokenBufPool.Put(bufp)
	if len(tokens) == 0 {
		return nil, &ParseError{Pos: token.Pos{Line: 1, Column: 1}, Msg: "empty expression"}
	}
	p := newParser(tokens, input)
	p.resetParams()
	expr, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenEOF {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected extra token %q", p.cur().Literal),
		}
	}
	return expr, nil
}

// ParseExpression parses an expression using Pratt top-down operator precedence.
func (p *Parser) ParseExpression(precedence int) (ast.Expr, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxExprDepth {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "maximum expression nesting depth exceeded"}
	}

	tok := p.cur()
	if tok.Type == token.TokenEOF {
		return nil, &ParseError{Pos: tok.Pos, Msg: "unexpected end of expression"}
	}

	// Function definition: `x y -> body` (and `low:0 high x -> body`). The
	// parameter list is not a normal expression, so it is parsed directly when a
	// top-level `->` lies ahead.
	if precedence <= precArrow && p.lambdaAhead() {
		return p.parseLambda()
	}

	left, err := p.parsePrefix()
	if err != nil {
		return nil, err
	}

	for p.cur().Type != token.TokenEOF && precedence < p.curPrecedence() {
		left, err = p.parseInfix(left)
		if err != nil {
			return nil, err
		}
	}

	return left, nil
}

func (p *Parser) parsePrefix() (ast.Expr, error) {
	tok := p.cur()

	switch tok.Type {
	case token.TokenNumber, token.TokenString, token.TokenDate:
		p.advance()
		return &ast.LiteralExpr{Type: tok.Type, Value: tok.Literal, Position: tok.Pos}, nil

	case token.TokenQuotedIdent:
		p.advance()
		return &ast.IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil

	case token.TokenLBrack:
		return p.parseArrayLiteral()

	case token.TokenLBrace:
		return p.parseTupleLiteral()

	case token.TokenRange:
		return p.parseRangePrefix()

	case token.TokenFString:
		p.advance()
		parts, err := parseFStringParts(tok.Literal, tok.Pos, "f-string")
		if err != nil {
			return nil, err
		}
		return &ast.FStringExpr{Parts: parts, Position: tok.Pos}, nil

	case token.TokenSString:
		p.advance()
		parts, err := parseFStringParts(tok.Literal, tok.Pos, "s-string")
		if err != nil {
			return nil, err
		}
		return &ast.SStringExpr{Parts: parts, Position: tok.Pos}, nil

	case token.TokenParam:
		p.advance()
		idx, err := p.paramIndex(tok.Literal)
		if err != nil {
			return nil, &ParseError{Pos: tok.Pos, Msg: err.Error()}
		}
		return &ast.ParamExpr{Name: tok.Literal, Index: idx, Position: tok.Pos}, nil

	case token.TokenIdentifier:
		p.advance()
		return &ast.IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil

	case token.TokenKeyword:
		if tok.Literal == "true" || tok.Literal == "false" || tok.Literal == "null" {
			p.advance()
			return &ast.LiteralExpr{
				Type:     token.TokenKeyword,
				Value:    tok.Literal,
				Position: tok.Pos,
			}, nil
		}
		if tok.Literal == "this" || tok.Literal == "that" {
			p.advance()
			return &ast.IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil
		}
		if tok.Literal == "case" {
			return p.parseCaseExpr()
		}
		if tok.Literal == "func" {
			return p.parseFuncExpr()
		}
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("unexpected keyword %q in expression", tok.Literal),
		}

	case token.TokenPlus, token.TokenMinus, token.TokenNot, token.TokenEq:
		p.advance()
		sub, err := p.ParseExpression(precUnary)
		if err != nil {
			return nil, err
		}
		if tok.Type == token.TokenPlus {
			return sub, nil
		}
		return &ast.UnaryExpr{Op: tok.Type, Expr: sub, Position: tok.Pos}, nil

	case token.TokenLParen:
		p.advance()
		sub, err := p.ParseExpression(precLowest)
		if err != nil {
			return nil, err
		}
		if p.cur().Type != token.TokenRParen {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected closing parenthesis ')'"}
		}
		p.advance()
		return sub, nil

	default:
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unexpected token %q", tok.Literal)}
	}
}

func (p *Parser) parseInfix(left ast.Expr) (ast.Expr, error) {
	tok := p.cur()

	if tok.Type == token.TokenDot {
		p.advance()
		// `rel.*` is a wildcard field path, used by `select !{rel.*}`.
		if p.cur().Type == token.TokenStar {
			starTok := p.advance()
			return &ast.FieldAccessExpr{Parent: left, Field: "*", Position: starTok.Pos}, nil
		}
		if !isIdentLike(p.cur()) {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		identTok := p.advance()
		return &ast.FieldAccessExpr{Parent: left, Field: identTok.Literal, Position: tok.Pos}, nil
	}

	// Expression-level pipe: `x | f a` applies `f a` to `x` as its last
	// argument, matching PRQL's pipeline semantics.
	if tok.Type == token.TokenPipe {
		p.advance() // consume '|'
		rhs, err := p.ParseExpression(precPipe)
		if err != nil {
			return nil, err
		}
		return applyPipe(left, rhs, tok.Pos)
	}

	// Postfix variable binding: `expr into name` names the preceding expression.
	if tok.Type == token.TokenKeyword && tok.Literal == "into" {
		p.advance() // consume 'into'
		name, err := p.parseIdentName("expected a name after 'into'")
		if err != nil {
			return nil, err
		}
		return &ast.IntoExpr{Value: left, Name: name, Position: tok.Pos}, nil
	}

	// Range: `start..end`, with either bound optional. PRQL's lexer marks a
	// `..` with `bind_left` (no whitespace before) and `bind_right` (no
	// whitespace after), and the range parser mirrors that:
	//   - a `..` adjacent to its left operand binds it as the start bound, so
	//     `lo..hi` is a range;
	//   - a `..` separated from the left by whitespace does not bind it, so it
	//     becomes a prefix-range argument to a function application
	//     (`in ..10` is `in (..10)`);
	//   - a `..` separated from the right by whitespace has no end bound.
	if tok.Type == token.TokenRange && !tok.SpaceBefore {
		p.advance() // consume '..'
		if p.spaceAfter() || !startsExpr(p.cur()) {
			return &ast.RangeExpr{Start: left, Position: tok.Pos}, nil
		}
		end, err := p.ParseExpression(precRange)
		if err != nil {
			return nil, err
		}
		return &ast.RangeExpr{Start: left, End: end, Position: tok.Pos}, nil
	}

	// Whitespace function application: a (possibly module-qualified) name
	// followed by an expression.
	if startsExpr(tok) {
		name, ok := callName(left)
		if !ok {
			return nil, &ParseError{
				Pos: tok.Pos,
				Msg: fmt.Sprintf("unexpected token %q", tok.Literal),
			}
		}
		return p.parseCall(name, left.Pos())
	}

	// Binary operators
	opTok := p.advance()
	prec := p.precedenceOf(opTok)
	rhsPrec := prec
	if opTok.Type == token.TokenPow {
		rhsPrec = prec - 1 // `**` is right-associative
	}
	right, err := p.ParseExpression(rhsPrec)
	if err != nil {
		return nil, err
	}
	return &ast.BinaryExpr{Left: left, Op: opTok.Type, Right: right, Position: opTok.Pos}, nil
}

// parseRangePrefix parses an open-start range `..end`, or a range with no end
// bound when whitespace follows the `..` or no expression follows (`..`).
func (p *Parser) parseRangePrefix() (ast.Expr, error) {
	pos := p.advance().Pos // consume '..'
	if p.spaceAfter() || !startsExpr(p.cur()) {
		return &ast.RangeExpr{Position: pos}, nil
	}
	end, err := p.ParseExpression(precRange)
	if err != nil {
		return nil, err
	}
	return &ast.RangeExpr{End: end, Position: pos}, nil
}

// applyPipe rewrites `left | right` into a function call, appending left as the
// last argument of right (PRQL's pipeline semantics). right must be a function
// call or a bare function name.
func applyPipe(left, right ast.Expr, pos token.Pos) (ast.Expr, error) {
	if call, ok := right.(*ast.CallExpr); ok {
		call.Args = append(call.Args, ast.CallArg{Value: left})
		return call, nil
	}
	name, ok := callName(right)
	if !ok {
		return nil, &ParseError{Pos: pos, Msg: "the right side of a pipe must be a function call"}
	}
	return &ast.CallExpr{Func: name, Args: []ast.CallArg{{Value: left}}, Position: pos}, nil
}

// parseCall parses the whitespace-separated argument list of a function call.
// Arguments are parsed at precFuncApply, so a nested call must be parenthesized
// (`f (g x)`, not `f g x`). A named argument is `name:value`; a positional
// argument may carry an alias (`name = value`), as in `from e = employees`.
func (p *Parser) parseCall(name string, pos token.Pos) (ast.Expr, error) {
	var args []ast.CallArg
	for startsExpr(p.cur()) {
		if p.cur().Type == token.TokenIdentifier && p.peek().Type == token.TokenColon {
			argName := p.advance().Literal
			p.advance() // consume ':'
			val, err := p.ParseExpression(precFuncApply)
			if err != nil {
				return nil, err
			}
			args = append(args, ast.CallArg{Name: argName, Value: val})
			continue
		}
		if name, ok := p.tryDottedAssign(); ok {
			val, err := p.ParseExpression(precFuncApply)
			if err != nil {
				return nil, err
			}
			args = append(args, ast.CallArg{Alias: name, Value: val})
			continue
		}
		val, err := p.ParseExpression(precFuncApply)
		if err != nil {
			return nil, err
		}
		args = append(args, ast.CallArg{Value: val})
	}
	return &ast.CallExpr{Func: name, Args: args, Position: pos}, nil
}

// parseArrayLiteral parses an array literal `[a, b, c]`.
func (p *Parser) parseArrayLiteral() (ast.Expr, error) {
	pos := p.advance().Pos // consume '['
	var items []ast.Expr
	for p.cur().Type != token.TokenRBrack {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '[' in array literal"}
		}
		item, err := p.ParseExpression(precPipe)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type != token.TokenRBrack {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in array literal"}
		}
	}
	p.advance() // consume ']'
	return &ast.ArrayExpr{Items: items, Position: pos}, nil
}

// parseTupleLiteral parses a tuple literal `{a = 1, b}`.
func (p *Parser) parseTupleLiteral() (ast.Expr, error) {
	pos := p.advance().Pos // consume '{'
	var fields []ast.TupleField
	for p.cur().Type != token.TokenRBrace {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '{' in tuple literal"}
		}
		field, err := p.parseTupleField()
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type != token.TokenRBrace {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in tuple literal"}
		}
	}
	p.advance() // consume '}'
	return &ast.TupleExpr{Fields: fields, Position: pos}, nil
}

// parseTupleField parses one tuple item: `name = expr` (named, possibly dotted)
// or a bare expression (positional).
func (p *Parser) parseTupleField() (ast.TupleField, error) {
	if name, ok := p.tryDottedAssign(); ok {
		val, err := p.ParseExpression(precPipe)
		if err != nil {
			return ast.TupleField{}, err
		}
		return ast.TupleField{Name: name, Value: val}, nil
	}
	val, err := p.ParseExpression(precPipe)
	if err != nil {
		return ast.TupleField{}, err
	}
	return ast.TupleField{Value: val}, nil
}

// tryDottedAssign parses a (possibly dotted) name followed by `=`, consuming
// both, and returns the name. It restores the position and reports false when
// the tokens do not form `name =`, so callers can fall back to parsing an
// expression. The name is only built once the `=` is seen, so the common
// non-assignment path allocates nothing.
func (p *Parser) tryDottedAssign() (string, bool) {
	if !isIdentLike(p.cur()) {
		return "", false
	}
	save := p.pos
	p.advance()
	for p.cur().Type == token.TokenDot {
		p.advance()
		if !isIdentLike(p.cur()) {
			p.pos = save
			return "", false
		}
		p.advance()
	}
	if p.cur().Type != token.TokenAssign {
		p.pos = save
		return "", false
	}
	p.advance() // consume '='

	var b strings.Builder
	for i := save; i < p.pos-1; i++ {
		if p.tokens[i].Type == token.TokenDot {
			b.WriteByte('.')
			continue
		}
		b.WriteString(p.tokens[i].Literal)
	}
	return b.String(), true
}

// parseIdentName consumes an identifier-like token (a plain identifier, a
// keyword used as a name, or a backtick-quoted identifier), reporting msg when
// the current token is not one.
func (p *Parser) parseIdentName(msg string) (string, error) {
	if !isIdentLike(p.cur()) {
		return "", &ParseError{Pos: p.cur().Pos, Msg: msg}
	}
	return p.advance().Literal, nil
}

// lambdaAhead reports whether a top-level `->` lies ahead before the current
// expression ends (a newline, a pipe, or EOF at bracket depth zero). It is what
// distinguishes a function definition (`x y -> body`) from an ordinary
// expression, whose parameter list is not itself a valid expression.
func (p *Parser) lambdaAhead() bool {
	// `func` introduces an explicit function definition; its parameter list is
	// parsed by parseFuncExpr, not here.
	if p.cur().Type == token.TokenKeyword && p.cur().Literal == "func" {
		return false
	}
	depth := 0
	for i := p.pos; i < len(p.tokens); i++ {
		switch p.tokens[i].Type {
		case token.TokenLParen, token.TokenLBrack, token.TokenLBrace:
			depth++
		case token.TokenRParen, token.TokenRBrack, token.TokenRBrace:
			if depth == 0 {
				return false
			}
			depth--
		case token.TokenArrow:
			if depth == 0 {
				return true
			}
		case token.TokenNewline, token.TokenPipe, token.TokenEOF:
			if depth == 0 {
				return false
			}
		}
	}
	return false
}

// parseLambda parses the arrow form of a function definition: a parameter list
// followed by `->` and a body.
func (p *Parser) parseLambda() (ast.Expr, error) {
	pos := p.cur().Pos
	params, err := p.parseFuncParams()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenArrow {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '->' in function definition"}
	}
	p.advance() // consume '->'
	body, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	return &ast.FuncExpr{Params: params, Body: body, Position: pos}, nil
}

// parseFuncExpr parses the explicit `func params -> body` form.
func (p *Parser) parseFuncExpr() (ast.Expr, error) {
	pos := p.advance().Pos // consume 'func'
	params, err := p.parseFuncParams()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenArrow {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '->' in function definition"}
	}
	p.advance() // consume '->'
	body, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	return &ast.FuncExpr{Params: params, Body: body, Position: pos}, nil
}

// parseFuncParams parses a function's parameter list up to the `->`. Each
// parameter is a name, an optional `<type>` annotation, and an optional
// `:default` value.
func (p *Parser) parseFuncParams() ([]ast.FuncParam, error) {
	var params []ast.FuncParam
	for p.cur().Type != token.TokenArrow {
		if p.cur().Type == token.TokenEOF || p.cur().Type == token.TokenNewline {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '->' in function definition"}
		}
		if !isIdentLike(p.cur()) {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected a parameter name in function definition",
			}
		}
		name := p.advance().Literal

		var ann *ast.TypeAnnotation
		if p.cur().Type == token.TokenLt {
			var err error
			ann, err = p.parseTypeAnnotation()
			if err != nil {
				return nil, err
			}
		}

		var def ast.Expr
		if p.cur().Type == token.TokenColon {
			p.advance() // consume ':'
			var err error
			def, err = p.ParseExpression(precFuncApply)
			if err != nil {
				return nil, err
			}
		}
		params = append(params, ast.FuncParam{Name: name, Annotation: ann, Default: def})
	}
	return params, nil
}

// parseCaseExpr parses `case [ cond => value, ... ]`.
func (p *Parser) parseCaseExpr() (ast.Expr, error) {
	pos := p.advance().Pos // consume 'case'
	if p.cur().Type != token.TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after 'case'"}
	}
	p.advance() // consume '['

	var branches []ast.CaseBranch
	for p.cur().Type != token.TokenRBrack {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '[' in case expression"}
		}
		cond, err := p.ParseExpression(precLowest)
		if err != nil {
			return nil, err
		}
		if p.cur().Type != token.TokenFatArrow {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '=>' in case branch"}
		}
		p.advance() // consume '=>'
		val, err := p.ParseExpression(precLowest)
		if err != nil {
			return nil, err
		}
		branches = append(branches, ast.CaseBranch{Condition: cond, Value: val})

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type != token.TokenRBrack {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in case expression"}
		}
	}
	p.advance() // consume ']'
	return &ast.CaseExpr{Branches: branches, Position: pos}, nil
}

// parseFStringParts splits an f-string or s-string body into literal text and
// interpolated identifiers. `{{` and `}}` are literal braces; `{name}`
// interpolates the plain identifier name, matching PRQL's restriction to
// variable names. kind names the string form in error messages.
func parseFStringParts(body string, pos token.Pos, kind string) ([]ast.FStringPart, error) {
	var parts []ast.FStringPart
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			parts = append(parts, ast.FStringPart{Text: text.String()})
			text.Reset()
		}
	}
	for i := 0; i < len(body); {
		switch body[i] {
		case '{':
			if i+1 < len(body) && body[i+1] == '{' {
				text.WriteByte('{')
				i += 2
				continue
			}
			end := strings.IndexByte(body[i:], '}')
			if end < 0 {
				return nil, &ParseError{Pos: pos, Msg: "unterminated interpolation in " + kind}
			}
			name := body[i+1 : i+end]
			if !isPlainIdent(name) {
				return nil, &ParseError{
					Pos: pos,
					Msg: fmt.Sprintf(
						"invalid %s interpolation %q: expected a variable name",
						kind,
						name,
					),
				}
			}
			flush()
			parts = append(parts, ast.FStringPart{Expr: &ast.IdentExpr{Name: name, Position: pos}})
			i += end + 1
		case '}':
			if i+1 < len(body) && body[i+1] == '}' {
				text.WriteByte('}')
				i += 2
				continue
			}
			return nil, &ParseError{Pos: pos, Msg: "unmatched '}' in " + kind}
		default:
			text.WriteByte(body[i])
			i++
		}
	}
	flush()
	return parts, nil
}

// isPlainIdent reports whether s is a plain identifier. PRQL f-string
// interpolations may only contain variable names, not whole expressions.
func isPlainIdent(s string) bool {
	for i, r := range s {
		if i == 0 {
			if r != '_' && !unicode.IsLetter(r) {
				return false
			}
			continue
		}
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return s != ""
}

// callName returns the dotted name of a function-call head, which may be a bare
// identifier or a module-qualified name such as `math.round`.
func callName(e ast.Expr) (string, bool) {
	switch ex := e.(type) {
	case *ast.IdentExpr:
		return ex.Name, true
	case *ast.FieldAccessExpr:
		parent, ok := callName(ex.Parent)
		if !ok {
			return "", false
		}
		return parent + "." + ex.Field, true
	default:
		return "", false
	}
}
