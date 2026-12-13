package parser

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/lexer"
	"ghala.dev/internal/prql/token"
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
	precPipe                      // | (expression-level pipe)
	precFuncApply                 // whitespace function application
	precOr                        // ||
	precAnd                       // &&
	precCoalesce                  // ??
	precCompare                   // == != < <= > >= ~= ~
	precAdditive                  // + -
	precMultiplicative            // * / // %
	precPow                       // ** (right-associative)
	precRange                     // ..
	precUnary                     // - + ! ==
	precMember                    // .
)

const (
	// MaxQueryBytes is the default query/script input size cap (1 MiB).
	MaxQueryBytes = lexer.MaxQueryBytes
	// MaxASTDepth is the maximum expression, parenthesized group, and type
	// nesting depth permitted by the parser.
	MaxASTDepth = 128
)

// Parser parses PRQL tokens into AST nodes.
type Parser struct {
	tokens       []token.Token
	pos          int
	depth        int
	parenDepth   int
	maxDepth     int
	source       string         // original input, for capturing source spans
	params       map[string]int // named parameter -> positional index
	nextParam    int
	numericParam bool // a numeric id ($1) has been seen
	namedParam   bool // a named id ($id) has been seen
}

func NewParser(tokens []token.Token) *Parser {
	return &Parser{tokens: tokens, pos: 0, maxDepth: MaxASTDepth}
}

// NewParserWithLimit builds a Parser enforcing maxDepth instead of the default
// MaxASTDepth (values <= 0 default to MaxASTDepth).
func NewParserWithLimit(tokens []token.Token, maxDepth int) *Parser {
	if maxDepth <= 0 {
		maxDepth = MaxASTDepth
	}
	return &Parser{tokens: tokens, pos: 0, maxDepth: maxDepth}
}

// newParser builds a parser that retains the source text, so constructs that
// store their source verbatim (a column CHECK or expression index predicate) can slice it.
func newParser(tokens []token.Token, source string) *Parser {
	return &Parser{tokens: tokens, pos: 0, maxDepth: MaxASTDepth, source: source}
}

func (p *Parser) maxASTDepth() int {
	if p.maxDepth > 0 {
		return p.maxDepth
	}
	return MaxASTDepth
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
		token.TokenBlob, token.TokenQuotedIdent, token.TokenParam, token.TokenFString,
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
	defer releaseTokens(bufp)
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
	if p.depth > p.maxASTDepth() {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "maximum expression nesting depth exceeded"}
	}
	if p.parenDepth > 0 {
		p.skipNewlines()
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

	return p.parseInfixLoop(left, precedence)
}

func (p *Parser) parseInfixLoop(left ast.Expr, precedence int) (ast.Expr, error) {
	dotDepth := 0
	return p.parseInfixLoopDepth(left, precedence, &dotDepth)
}

func (p *Parser) parseInfixLoopDepth(
	left ast.Expr,
	precedence int,
	dotDepth *int,
) (ast.Expr, error) {
	for p.cur().Type != token.TokenEOF {
		tok := p.cur()
		if tok.Type == token.TokenNewline {
			if p.parenDepth == 0 {
				break
			}
			next, n := p.peekPastNewlines()
			if !isInfixContinuation(next) || precedence >= p.precedenceOf(next) {
				break
			}
			p.pos += n
			tok = p.cur()
		}
		if precedence >= p.precedenceOf(tok) {
			break
		}
		if tok.Type == token.TokenDot {
			*dotDepth++
			if p.depth+*dotDepth > p.maxASTDepth() {
				return nil, &ParseError{
					Pos: tok.Pos,
					Msg: "maximum expression nesting depth exceeded",
				}
			}
		} else {
			*dotDepth = 0
		}
		var err error
		left, err = p.parseInfix(left)
		if err != nil {
			return nil, err
		}
	}
	return left, nil
}

func (p *Parser) peekPastNewlines() (token.Token, int) {
	n := 0
	for p.pos+n < len(p.tokens) && p.tokens[p.pos+n].Type == token.TokenNewline {
		n++
	}
	if p.pos+n >= len(p.tokens) {
		return token.Token{Type: token.TokenEOF}, n
	}
	return p.tokens[p.pos+n], n
}

func (p *Parser) skipNewlines() bool {
	skipped := false
	for p.cur().Type == token.TokenNewline {
		p.advance()
		skipped = true
	}
	return skipped
}

func isInfixContinuation(tok token.Token) bool {
	switch tok.Type {
	case token.TokenOr, token.TokenAnd, token.TokenCoalesce,
		token.TokenEq, token.TokenNeq, token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte,
		token.TokenRegex, token.TokenTilde,
		token.TokenPlus, token.TokenMinus, token.TokenStar, token.TokenSlash, token.TokenIntDiv, token.TokenPercent,
		token.TokenPow, token.TokenDot:
		return true
	}
	return false
}

func (p *Parser) parsePrefix() (ast.Expr, error) {
	tok := p.cur()

	switch tok.Type {
	case token.TokenNumber, token.TokenString, token.TokenDate, token.TokenBlob:
		p.advance()
		return &ast.LiteralExpr{Type: tok.Type, Value: tok.Literal, Position: tok.Pos}, nil

	case token.TokenQuotedIdent:
		p.advance()
		return &ast.IdentExpr{Name: tok.Literal, Quoted: true, Position: tok.Pos}, nil

	case token.TokenLBrack:
		return p.parseArrayLiteral()

	case token.TokenLBrace:
		return p.parseTupleLiteral()

	case token.TokenRange:
		return p.parseRangePrefix()

	case token.TokenFString:
		p.advance()
		parts, err := p.parseFStringParts(tok.Literal, tok.Pos, "f-string")
		if err != nil {
			return nil, err
		}
		return &ast.FStringExpr{Parts: parts, Position: tok.Pos}, nil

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
		return p.parseParenExpr()

	default:
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unexpected token %q", tok.Literal)}
	}
}

func (p *Parser) parseParenExpr() (ast.Expr, error) {
	sub, _, _, err := p.parseParenBody("expected closing parenthesis ')'")
	return sub, err
}

// parseParenBody parses a parenthesized expression or multi-line pipeline,
// returning the parsed expression along with the byte offsets of its first
// non-newline token and closing ')'.
func (p *Parser) parseParenBody(closeMsg string) (ast.Expr, int, int, error) {
	openPos := p.advance().Pos // consume '('
	p.parenDepth++
	defer func() { p.parenDepth-- }()
	p.skipNewlines()
	if p.cur().Type == token.TokenRParen {
		return nil, 0, 0, &ParseError{Pos: p.cur().Pos, Msg: "empty parenthesized expression"}
	}
	start := int(p.cur().Pos.Offset)
	sub, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, 0, 0, err
	}
	dotDepth := 0
	for {
		hasNL := p.skipNewlines()
		if p.cur().Type == token.TokenRParen {
			break
		}
		if p.cur().Type == token.TokenPipe {
			dotDepth = 0
			pipePos := p.advance().Pos
			p.skipNewlines()
			rhs, err := p.ParseExpression(precPipe)
			if err != nil {
				return nil, 0, 0, err
			}
			sub, err = applyPipe(sub, rhs, pipePos)
			if err != nil {
				return nil, 0, 0, err
			}
			continue
		}
		if !hasNL {
			break
		}
		if isInfixContinuation(p.cur()) {
			sub, err = p.parseInfixLoopDepth(sub, precLowest, &dotDepth)
			if err != nil {
				return nil, 0, 0, err
			}
			continue
		}
		if startsExpr(p.cur()) {
			dotDepth = 0
			nlPos := p.cur().Pos
			rhs, err := p.ParseExpression(precPipe)
			if err != nil {
				return nil, 0, 0, err
			}
			sub, err = applyPipe(sub, rhs, nlPos)
			if err != nil {
				return nil, 0, 0, err
			}
			continue
		}
		break
	}
	if p.cur().Type != token.TokenRParen {
		if p.cur().Type == token.TokenAssign {
			return nil, 0, 0, &ParseError{
				Pos: p.cur().Pos,
				Msg: "unexpected '=' inside '(...)' (use '==' for equality or '{ ... }' for a tuple)",
			}
		}
		return nil, 0, 0, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("%s (opening '(' at %s)", closeMsg, openPos),
		}
	}
	end := int(p.cur().Pos.Offset)
	p.advance() // consume ')'
	return sub, start, end, nil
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
		return &ast.FieldAccessExpr{
			Parent:   left,
			Field:    identTok.Literal,
			Quoted:   identTok.Type == token.TokenQuotedIdent,
			Position: tok.Pos,
		}, nil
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
		name, segs, ok := callName(left)
		if !ok {
			return nil, &ParseError{
				Pos: tok.Pos,
				Msg: fmt.Sprintf("unexpected token %q", tok.Literal),
			}
		}
		return p.parseCall(name, segs, left.Pos())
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
		if call.Func == "into" {
			return nil, &ParseError{Pos: pos, Msg: "'into' is not supported in PRQL v1.0"}
		}
		call.Args = append(call.Args, ast.CallArg{Value: left})
		return call, nil
	}
	name, segs, ok := callName(right)
	if !ok {
		return nil, &ParseError{Pos: pos, Msg: "the right side of a pipe must be a function call"}
	}
	if name == "into" && len(segs) == 1 && !segs[0].Quoted {
		return nil, &ParseError{Pos: pos, Msg: "'into' is not supported in PRQL v1.0"}
	}
	return &ast.CallExpr{
		Func:         name,
		FuncSegments: segs,
		Args:         []ast.CallArg{{Value: left}},
		Position:     pos,
	}, nil
}

// parseCall parses the whitespace-separated argument list of a function call.
// Arguments are parsed at precFuncApply, so a nested call must be parenthesized
// (`f (g x)`, not `f g x`). A named argument is `name:value`; a positional
// argument may carry an alias (`name = value`), as in `from e = employees`.
func (p *Parser) parseCall(name string, segs []ast.Ident, pos token.Pos) (ast.Expr, error) {
	var args []ast.CallArg
	for startsExpr(p.cur()) {
		if p.cur().Type == token.TokenIdentifier && p.cur().Literal == "into" && len(args) > 0 {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "'into' is not supported in PRQL v1.0"}
		}
		if (p.cur().Type == token.TokenIdentifier || p.cur().Type == token.TokenQuotedIdent) &&
			p.peek().Type == token.TokenColon {
			tok := p.advance()
			p.advance() // consume ':'
			val, err := p.ParseExpression(precFuncApply)
			if err != nil {
				return nil, err
			}
			args = append(args, ast.CallArg{
				Name:       tok.Literal,
				NameQuoted: tok.Type == token.TokenQuotedIdent,
				Value:      val,
			})
			continue
		}
		if aliasSegs, alias, ok := p.tryDottedAssign(); ok {
			val, err := p.ParseExpression(precFuncApply)
			if err != nil {
				return nil, err
			}
			aliasQuoted := len(aliasSegs) == 1 && aliasSegs[0].Quoted
			args = append(args, ast.CallArg{
				Alias:         alias,
				AliasQuoted:   aliasQuoted,
				AliasSegments: aliasSegs,
				Value:         val,
			})
			continue
		}
		val, err := p.ParseExpression(precFuncApply)
		if err != nil {
			return nil, err
		}
		args = append(args, ast.CallArg{Value: val})
	}
	return &ast.CallExpr{Func: name, FuncSegments: segs, Args: args, Position: pos}, nil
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
	if segs, name, ok := p.tryDottedAssign(); ok {
		val, err := p.ParseExpression(precPipe)
		if err != nil {
			return ast.TupleField{}, err
		}
		nameQuoted := len(segs) == 1 && segs[0].Quoted
		return ast.TupleField{
			Name:       name,
			NameQuoted: nameQuoted,
			Segments:   segs,
			Value:      val,
		}, nil
	}
	val, err := p.ParseExpression(precPipe)
	if err != nil {
		return ast.TupleField{}, err
	}
	return ast.TupleField{Value: val}, nil
}

// tryDottedAssign parses a (possibly dotted) name followed by `=`, consuming
// both, and returns its segments and joined name. It restores the position and
// reports false when the tokens do not form `name =`, so callers can fall back
// to parsing an expression. The name is only built once the `=` is seen, so the
// common non-assignment path allocates nothing.
func (p *Parser) tryDottedAssign() ([]ast.Ident, string, bool) {
	if !isIdentLike(p.cur()) {
		return nil, "", false
	}
	save := p.pos
	p.advance()
	segCount := 1
	for p.cur().Type == token.TokenDot {
		p.advance()
		if !isIdentLike(p.cur()) {
			p.pos = save
			return nil, "", false
		}
		p.advance()
		segCount++
	}
	if p.cur().Type != token.TokenAssign {
		p.pos = save
		return nil, "", false
	}
	p.advance() // consume '='

	segs := make([]ast.Ident, 0, segCount)
	var b strings.Builder
	for i := save; i < p.pos-1; i++ {
		tok := p.tokens[i]
		if tok.Type == token.TokenDot {
			b.WriteByte('.')
			continue
		}
		segs = append(segs, ast.Ident{
			Name:   tok.Literal,
			Quoted: tok.Type == token.TokenQuotedIdent,
		})
		b.WriteString(tok.Literal)
	}
	return segs, b.String(), true
}

// parseIdent consumes an identifier-like token, returning its name and quoting
// provenance, or reporting msg when the current token is not identifier-like.
func (p *Parser) parseIdent(msg string) (ast.Ident, error) {
	if !isIdentLike(p.cur()) {
		return ast.Ident{}, &ParseError{Pos: p.cur().Pos, Msg: msg}
	}
	tok := p.advance()
	return ast.Ident{Name: tok.Literal, Quoted: tok.Type == token.TokenQuotedIdent}, nil
}

// parseIdentName consumes an identifier-like token (a plain identifier, a
// keyword used as a name, or a backtick-quoted identifier), reporting msg when
// the current token is not one.
func (p *Parser) parseIdentName(msg string) (string, error) {
	id, err := p.parseIdent(msg)
	return id.Name, err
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
		case token.TokenNewline, token.TokenSemicolon, token.TokenPipe,
			token.TokenComma, token.TokenFatArrow, token.TokenEOF:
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
		if p.cur().Type == token.TokenEOF || p.cur().Type == token.TokenNewline ||
			p.cur().Type == token.TokenSemicolon {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '->' in function definition"}
		}
		if !isIdentLike(p.cur()) {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected a parameter name in function definition",
			}
		}
		tok := p.advance()
		name := tok.Literal
		quoted := tok.Type == token.TokenQuotedIdent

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
		params = append(params, ast.FuncParam{
			Name:       name,
			Quoted:     quoted,
			Annotation: ann,
			Default:    def,
		})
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

// parseFStringParts splits an f-string body into literal text and
// interpolated expressions. `{{` and `}}` are literal braces; `{expr}`
// interpolates either a plain identifier (fast path) or an expression parsed
// under the enclosing parser's depth and parameter state.
func (p *Parser) parseFStringParts(body string, pos token.Pos, kind string) ([]ast.FStringPart, error) {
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
			endIdx, ok := scanFStringInterpolationEnd(body, i+1)
			if !ok {
				return nil, &ParseError{Pos: pos, Msg: "unterminated interpolation in " + kind}
			}
			inner := body[i+1 : endIdx]
			if strings.TrimSpace(inner) == "" {
				return nil, &ParseError{Pos: pos, Msg: "empty interpolation in " + kind}
			}
			flush()
			if isPlainIdent(inner) {
				parts = append(parts, ast.FStringPart{Expr: &ast.IdentExpr{Name: inner, Position: pos}})
			} else {
				expr, err := p.parseInterpolatedExpr(inner, pos)
				if err != nil {
					return nil, err
				}
				parts = append(parts, ast.FStringPart{Expr: expr})
			}
			i = endIdx + 1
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

func (p *Parser) parseInterpolatedExpr(inner string, pos token.Pos) (ast.Expr, error) {
	if p.depth+1 > p.maxASTDepth() {
		return nil, &ParseError{Pos: pos, Msg: "maximum expression nesting depth exceeded"}
	}
	tokens, bufp, err := acquireTokens(inner)
	if err != nil {
		return nil, err
	}
	defer releaseTokens(bufp)
	if len(tokens) == 0 {
		return nil, &ParseError{Pos: pos, Msg: "empty interpolation in f-string"}
	}
	child := &Parser{
		tokens:       tokens,
		depth:        p.depth,
		parenDepth:   1,
		maxDepth:     p.maxASTDepth(),
		source:       inner,
		params:       p.params,
		nextParam:    p.nextParam,
		numericParam: p.numericParam,
		namedParam:   p.namedParam,
	}
	expr, err := child.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	child.skipNewlines()
	if child.cur().Type != token.TokenEOF {
		return nil, &ParseError{
			Pos: child.cur().Pos,
			Msg: fmt.Sprintf("unexpected extra token %q in f-string interpolation", child.cur().Literal),
		}
	}
	p.params = child.params
	p.nextParam = child.nextParam
	p.numericParam = child.numericParam
	p.namedParam = child.namedParam
	return expr, nil
}

func scanFStringInterpolationEnd(body string, start int) (int, bool) {
	depth := 1
	for i := start; i < len(body); {
		switch body[i] {
		case '{':
			depth++
			i++
		case '}':
			depth--
			if depth == 0 {
				return i, true
			}
			i++
		case '#':
			nl := strings.IndexByte(body[i:], '\n')
			if nl < 0 {
				return 0, false
			}
			i += nl + 1
		case '`':
			i++
			for i < len(body) && body[i] != '`' {
				i++
			}
			if i >= len(body) {
				return 0, false
			}
			i++
		case '\'', '"':
			raw := isRawInterpPrefix(body, i)
			next, ok := skipInterpString(body, i, body[i], raw)
			if !ok {
				return 0, false
			}
			i = next
		default:
			_, w := utf8.DecodeRuneInString(body[i:])
			i += w
		}
	}
	return 0, false
}

func isRawInterpPrefix(s string, quoteIdx int) bool {
	if quoteIdx == 0 || s[quoteIdx-1] != 'r' {
		return false
	}
	if quoteIdx == 1 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:quoteIdx-1])
	return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func skipInterpString(s string, start int, q byte, raw bool) (int, bool) {
	delim := 0
	for start+delim < len(s) && s[start+delim] == q {
		delim++
	}
	if delim%2 == 0 {
		delim = 1
	}
	i := start + delim
	for i < len(s) {
		c := s[i]
		if raw && (c == '\n' || c == '\r') {
			return 0, false
		}
		if c == q {
			run := 0
			for i+run < len(s) && s[i+run] == q && run < delim {
				run++
			}
			if run == delim {
				return i + delim, true
			}
		}
		if !raw && c == '\\' {
			i++
			if i >= len(s) {
				return 0, false
			}
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
			continue
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return 0, false
}

// isPlainIdent reports whether s is a plain identifier suitable for the fast
// path of f-string interpolation parsing (excluding literal/row keywords).
func isPlainIdent(s string) bool {
	switch strings.ToLower(s) {
	case "", "true", "false", "null", "this", "that":
		return false
	}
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
	return true
}

// callName returns the dotted name and segments of a function-call head,
// which may be a bare identifier or a module-qualified name such as `math.round`.
func callName(e ast.Expr) (string, []ast.Ident, bool) {
	if id, ok := e.(*ast.IdentExpr); ok {
		return id.Name, []ast.Ident{{Name: id.Name, Quoted: id.Quoted}}, true
	}
	count := 0
	cur := e
	for {
		switch ex := cur.(type) {
		case *ast.FieldAccessExpr:
			count++
			cur = ex.Parent
		case *ast.IdentExpr:
			count++
			segs := make([]ast.Ident, count)
			cur = e
			for i := count - 1; i > 0; i-- {
				fa := cur.(*ast.FieldAccessExpr)
				segs[i] = ast.Ident{Name: fa.Field, Quoted: fa.Quoted}
				cur = fa.Parent
			}
			segs[0] = ast.Ident{Name: ex.Name, Quoted: ex.Quoted}

			totalLen := count - 1
			for _, seg := range segs {
				totalLen += len(seg.Name)
			}
			var b strings.Builder
			b.Grow(totalLen)
			for i, seg := range segs {
				if i > 0 {
					b.WriteByte('.')
				}
				b.WriteString(seg.Name)
			}
			return b.String(), segs, true
		default:
			return "", nil, false
		}
	}
}
