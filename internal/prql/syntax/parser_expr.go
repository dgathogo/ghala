package syntax

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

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

// Precedence levels, loosest first, matching PRQL's operator table (defined in package token).
// Function application binds loosest of all, so `sum a + b` is `sum (a + b)` and a nested
// call must be parenthesized: `f (g x)`, not `f g x`. An expression-level pipe
// (`x | in coll`) binds looser still, so it is only reachable where a full
// expression is expected (inside parentheses or a transform argument). All
// comparisons share one level, `**` is right-associative, and `..` binds tighter
// than `**` but looser than unary.

const (
	// MaxASTDepth is the maximum expression, parenthesized group, and type
	// nesting depth permitted by the parser.
	MaxASTDepth = 128

	maxFStringDepth     = 16
	maxTotalInterpBytes = 2 * MaxQueryBytes
)

// Parser parses PRQL tokens into AST nodes.
type Parser struct {
	tokens       []token.Token
	pos          int
	depth        int
	parenDepth   int
	fstringDepth int
	interpBytes  *int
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
		return token.PrecPipe
	case token.TokenOr:
		return token.PrecOr
	case token.TokenAnd:
		return token.PrecAnd
	case token.TokenCoalesce:
		return token.PrecCoalesce
	case token.TokenEq,
		token.TokenNeq,
		token.TokenLt,
		token.TokenLte,
		token.TokenGt,
		token.TokenGte,
		token.TokenRegex,
		token.TokenTilde:
		return token.PrecCompare
	case token.TokenPlus, token.TokenMinus:
		return token.PrecAdditive
	case token.TokenStar, token.TokenSlash, token.TokenIntDiv, token.TokenPercent:
		return token.PrecMultiplicative
	case token.TokenPow:
		return token.PrecPow
	case token.TokenRange:
		return token.PrecRange
	case token.TokenDot:
		return token.PrecMember
	}
	if startsExpr(tok) {
		return token.PrecFuncApply
	}
	return token.PrecLowest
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
// ids (`$3`) are positional: the index is the number, matching PRQL's note that
// most engines only support numeric positional ids. Named ids (`$id`) are
// assigned indices by first appearance. Mixing the two kinds is rejected.
func (p *Parser) paramIndex(name string) (int, error) {
	if isAllDigits(name) {
		if p.namedParam {
			return 0, errors.New("cannot mix numeric and named parameters")
		}
		p.numericParam = true
		n, err := strconv.Atoi(name)
		if err != nil || n < 1 || n > MaxParamIndex {
			return 0, fmt.Errorf("invalid parameter id %q (must be in 1..%d)", name, MaxParamIndex)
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
	if p.nextParam >= MaxParamIndex {
		return 0, fmt.Errorf("too many parameters (maximum %d)", MaxParamIndex)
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
func ParseExpr(input string) (Expr, error) {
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
	expr, err := p.ParseExpression(token.PrecLowest)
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
func (p *Parser) ParseExpression(precedence int) (Expr, error) {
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
	if precedence <= token.PrecArrow && p.lambdaAhead() {
		return p.parseLambda()
	}

	left, err := p.parsePrefix()
	if err != nil {
		return nil, err
	}

	return p.parseInfixLoop(left, precedence)
}

func (p *Parser) parseInfixLoop(left Expr, precedence int) (Expr, error) {
	dotDepth := 0
	return p.parseInfixLoopDepth(left, precedence, &dotDepth)
}

func (p *Parser) parseInfixLoopDepth(
	left Expr,
	precedence int,
	dotDepth *int,
) (Expr, error) {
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

func (p *Parser) parsePrefix() (Expr, error) {
	tok := p.cur()

	switch tok.Type {
	case token.TokenNumber, token.TokenString, token.TokenDate, token.TokenBlob:
		p.advance()
		return &LiteralExpr{Type: tok.Type, Value: tok.Literal, Position: tok.Pos}, nil

	case token.TokenQuotedIdent:
		p.advance()
		return &IdentExpr{Name: tok.Literal, Quoted: true, Position: tok.Pos}, nil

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
		return &FStringExpr{Parts: parts, Position: tok.Pos}, nil

	case token.TokenParam:
		p.advance()
		idx, err := p.paramIndex(tok.Literal)
		if err != nil {
			return nil, &ParseError{Pos: tok.Pos, Msg: err.Error()}
		}
		return &ParamExpr{Name: tok.Literal, Index: idx, Position: tok.Pos}, nil

	case token.TokenIdentifier:
		p.advance()
		return &IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil

	case token.TokenKeyword:
		if tok.Literal == "true" || tok.Literal == "false" || tok.Literal == "null" {
			p.advance()
			return &LiteralExpr{
				Type:     token.TokenKeyword,
				Value:    tok.Literal,
				Position: tok.Pos,
			}, nil
		}
		if tok.Literal == "this" || tok.Literal == "that" {
			p.advance()
			return &IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil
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
		sub, err := p.ParseExpression(token.PrecUnary)
		if err != nil {
			return nil, err
		}
		if tok.Type == token.TokenPlus {
			return sub, nil
		}
		return &UnaryExpr{Op: tok.Type, Expr: sub, Position: tok.Pos}, nil

	case token.TokenLParen:
		return p.parseParenExpr()

	default:
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unexpected token %q", tok.Literal)}
	}
}

func (p *Parser) parseParenExpr() (Expr, error) {
	sub, _, _, err := p.parseParenBody("expected closing parenthesis ')'")
	return sub, err
}

// parseParenBody parses a parenthesized expression or multi-line pipeline,
// returning the parsed expression along with the byte offsets of its first
// non-newline token and closing ')'.
func (p *Parser) parseParenBody(closeMsg string) (Expr, int, int, error) {
	openPos := p.advance().Pos // consume '('
	p.parenDepth++
	defer func() { p.parenDepth-- }()
	p.skipNewlines()
	if p.cur().Type == token.TokenRParen {
		return nil, 0, 0, &ParseError{Pos: p.cur().Pos, Msg: "empty parenthesized expression"}
	}
	start := int(p.cur().Pos.Offset)
	sub, err := p.ParseExpression(token.PrecLowest)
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
			rhs, err := p.ParseExpression(token.PrecPipe)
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
			sub, err = p.parseInfixLoopDepth(sub, token.PrecLowest, &dotDepth)
			if err != nil {
				return nil, 0, 0, err
			}
			continue
		}
		if startsExpr(p.cur()) {
			dotDepth = 0
			nlPos := p.cur().Pos
			rhs, err := p.ParseExpression(token.PrecPipe)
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

func (p *Parser) parseInfix(left Expr) (Expr, error) {
	tok := p.cur()

	if tok.Type == token.TokenDot {
		p.advance()
		// `rel.*` is a wildcard field path, used by `select !{rel.*}`.
		if p.cur().Type == token.TokenStar {
			starTok := p.advance()
			return &FieldAccessExpr{Parent: left, Field: "*", Position: starTok.Pos}, nil
		}
		if !isIdentLike(p.cur()) {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		identTok := p.advance()
		return &FieldAccessExpr{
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
		rhs, err := p.ParseExpression(token.PrecPipe)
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
			return &RangeExpr{Start: left, Position: tok.Pos}, nil
		}
		end, err := p.ParseExpression(token.PrecRange)
		if err != nil {
			return nil, err
		}
		return &RangeExpr{Start: left, End: end, Position: tok.Pos}, nil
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
	return &BinaryExpr{Left: left, Op: opTok.Type, Right: right, Position: opTok.Pos}, nil
}

// parseRangePrefix parses an open-start range `..end`, or a range with no end
// bound when whitespace follows the `..` or no expression follows (`..`).
func (p *Parser) parseRangePrefix() (Expr, error) {
	pos := p.advance().Pos // consume '..'
	if p.spaceAfter() || !startsExpr(p.cur()) {
		return &RangeExpr{Position: pos}, nil
	}
	end, err := p.ParseExpression(token.PrecRange)
	if err != nil {
		return nil, err
	}
	return &RangeExpr{End: end, Position: pos}, nil
}

// applyPipe rewrites `left | right` into a function call, appending left as the
// last argument of right (PRQL's pipeline semantics). right must be a function
// call or a bare function name.
func applyPipe(left, right Expr, pos token.Pos) (Expr, error) {
	if call, ok := right.(*CallExpr); ok {
		call.Args = append(call.Args, CallArg{Value: left})
		return call, nil
	}
	name, segs, ok := callName(right)
	if !ok {
		return nil, &ParseError{Pos: pos, Msg: "the right side of a pipe must be a function call"}
	}
	return &CallExpr{
		Func:         name,
		FuncSegments: segs,
		Args:         []CallArg{{Value: left}},
		Position:     pos,
	}, nil
}

// parseCall parses the whitespace-separated argument list of a function call.
// Arguments are parsed at token.PrecFuncApply, so a nested call must be parenthesized
// (`f (g x)`, not `f g x`). A named argument is `name:value`; a positional
// argument may carry an alias (`name = value`), as in `from e = employees`.
func (p *Parser) parseCall(name string, segs []Ident, pos token.Pos) (Expr, error) {
	var args []CallArg
	for startsExpr(p.cur()) {
		if (p.cur().Type == token.TokenIdentifier || p.cur().Type == token.TokenQuotedIdent) &&
			p.peek().Type == token.TokenColon {
			tok := p.advance()
			p.advance() // consume ':'
			val, err := p.ParseExpression(token.PrecFuncApply)
			if err != nil {
				return nil, err
			}
			args = append(args, CallArg{
				Name:       tok.Literal,
				NameQuoted: tok.Type == token.TokenQuotedIdent,
				Value:      val,
			})
			continue
		}
		if aliasSegs, alias, ok := p.tryDottedAssign(); ok {
			val, err := p.ParseExpression(token.PrecFuncApply)
			if err != nil {
				return nil, err
			}
			aliasQuoted := len(aliasSegs) == 1 && aliasSegs[0].Quoted
			args = append(args, CallArg{
				Alias:         alias,
				AliasQuoted:   aliasQuoted,
				AliasSegments: aliasSegs,
				Value:         val,
			})
			continue
		}
		val, err := p.ParseExpression(token.PrecFuncApply)
		if err != nil {
			return nil, err
		}
		args = append(args, CallArg{Value: val})
	}
	return &CallExpr{Func: name, FuncSegments: segs, Args: args, Position: pos}, nil
}

// parseArrayLiteral parses an array literal `[a, b, c]`.
func (p *Parser) parseArrayLiteral() (Expr, error) {
	pos := p.advance().Pos // consume '['
	var items []Expr
	for p.cur().Type != token.TokenRBrack {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '[' in array literal"}
		}
		item, err := p.ParseExpression(token.PrecPipe)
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
	return &ArrayExpr{Items: items, Position: pos}, nil
}

// parseTupleLiteral parses a tuple literal `{a = 1, b}`.
func (p *Parser) parseTupleLiteral() (Expr, error) {
	pos := p.advance().Pos // consume '{'
	var fields []TupleField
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
	return &TupleExpr{Fields: fields, Position: pos}, nil
}

// parseTupleField parses one tuple item: `name = expr` (named, possibly dotted)
// or a bare expression (positional).
func (p *Parser) parseTupleField() (TupleField, error) {
	if segs, name, ok := p.tryDottedAssign(); ok {
		val, err := p.ParseExpression(token.PrecPipe)
		if err != nil {
			return TupleField{}, err
		}
		nameQuoted := len(segs) == 1 && segs[0].Quoted
		return TupleField{
			Name:       name,
			NameQuoted: nameQuoted,
			Segments:   segs,
			Value:      val,
		}, nil
	}
	val, err := p.ParseExpression(token.PrecPipe)
	if err != nil {
		return TupleField{}, err
	}
	return TupleField{Value: val}, nil
}

// tryDottedAssign parses a (possibly dotted) name followed by `=`, consuming
// both, and returns its segments and joined name. It restores the position and
// reports false when the tokens do not form `name =`, so callers can fall back
// to parsing an expression. The name is only built once the `=` is seen, so the
// common non-assignment path allocates nothing.
func (p *Parser) tryDottedAssign() ([]Ident, string, bool) {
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

	segs := make([]Ident, 0, segCount)
	var b strings.Builder
	for i := save; i < p.pos-1; i++ {
		tok := p.tokens[i]
		if tok.Type == token.TokenDot {
			b.WriteByte('.')
			continue
		}
		segs = append(segs, Ident{
			Name:   tok.Literal,
			Quoted: tok.Type == token.TokenQuotedIdent,
		})
		b.WriteString(tok.Literal)
	}
	return segs, b.String(), true
}

// parseIdent consumes an identifier-like token, returning its name and quoting
// provenance, or reporting msg when the current token is not identifier-like.
func (p *Parser) parseIdent(msg string) (Ident, error) {
	if !isIdentLike(p.cur()) {
		return Ident{}, &ParseError{Pos: p.cur().Pos, Msg: msg}
	}
	tok := p.advance()
	return Ident{Name: tok.Literal, Quoted: tok.Type == token.TokenQuotedIdent}, nil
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
func (p *Parser) parseLambda() (Expr, error) {
	pos := p.cur().Pos
	params, err := p.parseFuncParams()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenArrow {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '->' in function definition"}
	}
	p.advance() // consume '->'
	body, err := p.ParseExpression(token.PrecLowest)
	if err != nil {
		return nil, err
	}
	return &FuncExpr{Params: params, Body: body, Position: pos}, nil
}

// parseFuncExpr parses the explicit `func params -> body` form.
func (p *Parser) parseFuncExpr() (Expr, error) {
	pos := p.advance().Pos // consume 'func'
	params, err := p.parseFuncParams()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenArrow {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '->' in function definition"}
	}
	p.advance() // consume '->'
	body, err := p.ParseExpression(token.PrecLowest)
	if err != nil {
		return nil, err
	}
	return &FuncExpr{Params: params, Body: body, Position: pos}, nil
}

// parseFuncParams parses a function's parameter list up to the `->`. Each
// parameter is a name, an optional `<type>` annotation, and an optional
// `:default` value.
func (p *Parser) parseFuncParams() ([]FuncParam, error) {
	var params []FuncParam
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

		var ann *TypeAnnotation
		if p.cur().Type == token.TokenLt {
			var err error
			ann, err = p.parseTypeAnnotation()
			if err != nil {
				return nil, err
			}
		}

		var def Expr
		if p.cur().Type == token.TokenColon {
			p.advance() // consume ':'
			var err error
			def, err = p.ParseExpression(token.PrecFuncApply)
			if err != nil {
				return nil, err
			}
		}
		params = append(params, FuncParam{
			Name:       name,
			Quoted:     quoted,
			Annotation: ann,
			Default:    def,
		})
	}
	return params, nil
}

// parseCaseExpr parses `case [ cond => value, ... ]`.
func (p *Parser) parseCaseExpr() (Expr, error) {
	pos := p.advance().Pos // consume 'case'
	if p.cur().Type != token.TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after 'case'"}
	}
	p.advance() // consume '['

	var branches []CaseBranch
	for p.cur().Type != token.TokenRBrack {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '[' in case expression"}
		}
		cond, err := p.ParseExpression(token.PrecLowest)
		if err != nil {
			return nil, err
		}
		if p.cur().Type != token.TokenFatArrow {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '=>' in case branch"}
		}
		p.advance() // consume '=>'
		val, err := p.ParseExpression(token.PrecLowest)
		if err != nil {
			return nil, err
		}
		branches = append(branches, CaseBranch{Condition: cond, Value: val})

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type != token.TokenRBrack {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in case expression"}
		}
	}
	p.advance() // consume ']'
	return &CaseExpr{Branches: branches, Position: pos}, nil
}

// parseFStringParts splits an f-string body into literal text and
// interpolated expressions. `{{` and `}}` are literal braces; `{expr}`
// interpolates either a plain identifier (fast path) or an expression parsed
// under the enclosing parser's depth and parameter state.
func (p *Parser) parseFStringParts(body string, pos token.Pos, kind string) ([]FStringPart, error) {
	var parts []FStringPart
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			parts = append(parts, FStringPart{Text: text.String()})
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
			if IsPlainInterpIdent(inner) {
				parts = append(parts, FStringPart{Expr: &IdentExpr{Name: strings.ToLower(inner), Position: pos}})
			} else {
				expr, err := p.parseInterpolatedExpr(inner, pos)
				if err != nil {
					return nil, err
				}
				parts = append(parts, FStringPart{Expr: expr})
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

// CollectParamTokens scans input (including f-string interpolation spans) and
// returns the set of named parameter identifiers, whether any numeric
// positional parameter token ($1, $2, ...) appears, and any tokenization error.
func CollectParamTokens(input string) (map[string]bool, bool, error) {
	var named map[string]bool
	var hasPos bool
	var interpBytes int
	if err := collectParamTokensRec(input, 0, &interpBytes, &named, &hasPos); err != nil {
		return nil, false, err
	}
	return named, hasPos, nil
}

func collectParamTokensRec(
	input string,
	depth int,
	interpBytes *int,
	named *map[string]bool,
	hasPos *bool,
) error {
	if depth > maxFStringDepth {
		return errors.New("maximum f-string nesting depth exceeded")
	}
	toks, err := TokenizeAllWithLimit(input, len(input)+1)
	if err != nil {
		return err
	}
	for _, tok := range toks {
		switch tok.Type {
		case token.TokenParam:
			lit := tok.Literal
			if lit == "" {
				continue
			}
			if isAllDigits(lit) {
				*hasPos = true
				continue
			}
			if *named == nil {
				*named = make(map[string]bool)
			}
			(*named)[lit] = true
		case token.TokenFString:
			body := tok.Literal
			for i := 0; i < len(body); {
				if body[i] != '{' {
					i++
					continue
				}
				if i+1 < len(body) && body[i+1] == '{' {
					i += 2
					continue
				}
				endIdx, ok := scanFStringInterpolationEnd(body, i+1)
				if !ok {
					break
				}
				inner := body[i+1 : endIdx]
				if IsPlainInterpIdent(inner) {
					i = endIdx + 1
					continue
				}
				if *interpBytes+len(inner) > maxTotalInterpBytes {
					return errors.New("maximum cumulative f-string interpolation size exceeded")
				}
				*interpBytes += len(inner)
				if err := collectParamTokensRec(inner, depth+1, interpBytes, named, hasPos); err != nil {
					return err
				}
				i = endIdx + 1
			}
		}
	}
	return nil
}

func (p *Parser) parseInterpolatedExpr(inner string, pos token.Pos) (Expr, error) {
	if p.depth+1 > p.maxASTDepth() {
		return nil, &ParseError{Pos: pos, Msg: "maximum expression nesting depth exceeded"}
	}
	if p.fstringDepth+1 > maxFStringDepth {
		return nil, &ParseError{Pos: pos, Msg: "maximum f-string nesting depth exceeded"}
	}
	if p.interpBytes == nil {
		var n int
		p.interpBytes = &n
	}
	if *p.interpBytes+len(inner) > maxTotalInterpBytes {
		return nil, &ParseError{Pos: pos, Msg: "maximum cumulative f-string interpolation size exceeded"}
	}
	*p.interpBytes += len(inner)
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
		fstringDepth: p.fstringDepth + 1,
		interpBytes:  p.interpBytes,
		maxDepth:     p.maxASTDepth(),
		source:       inner,
		params:       p.params,
		nextParam:    p.nextParam,
		numericParam: p.numericParam,
		namedParam:   p.namedParam,
	}
	expr, err := child.ParseExpression(token.PrecLowest)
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
			raw := IsRawStringPrefix(body, i)
			next, ok := SkipQuotedString(body, i, body[i], raw)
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

// IsRawStringPrefix reports whether s[quoteIdx] is immediately preceded by a
// standalone `r` raw-string prefix rather than the trailing `r` of an identifier.
func IsRawStringPrefix[T ~string | ~[]byte](s T, quoteIdx int) bool {
	return isLiteralPrefix(s, quoteIdx, 'r')
}

// IsFStringPrefix reports whether s[quoteIdx] is immediately preceded by a
// standalone `f` f-string prefix rather than the trailing `f` of an identifier.
func IsFStringPrefix[T ~string | ~[]byte](s T, quoteIdx int) bool {
	return isLiteralPrefix(s, quoteIdx, 'f')
}

func isLiteralPrefix[T ~string | ~[]byte](s T, quoteIdx int, prefix byte) bool {
	if quoteIdx == 0 || s[quoteIdx-1] != prefix {
		return false
	}
	if quoteIdx == 1 {
		return true
	}
	prevPos := quoteIdx - 1
	bs := 0
	for p := prevPos - 1; p >= 0 && s[p] == '\\'; p-- {
		bs++
	}
	if bs%2 == 1 {
		return false
	}
	start := max(0, prevPos-utf8.UTFMax)
	r, _ := utf8.DecodeLastRuneInString(string(s[start:prevPos]))
	return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

// SkipQuotedString advances past a single/multi-quote raw or escaped string literal
// starting at start (on opening quote q) inside an interpolated or raw string scan.
func SkipQuotedString(s string, start int, q byte, raw bool) (int, bool) {
	return skipQuotedStringMode(s, start, q, raw, IsFStringPrefix(s, start), 0)
}

func skipQuotedStringMode(s string, start int, q byte, raw, isFString bool, nestDepth int) (int, bool) {
	if nestDepth > maxFStringDepth {
		return 0, false
	}
	delim := 0
	for start+delim < len(s) && s[start+delim] == q {
		delim++
	}
	if delim%2 == 0 {
		delim = 1
	}
	i := start + delim
	depth := 0
	for i < len(s) {
		c := s[i]
		if !isFString || depth == 0 {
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
				i += run
				continue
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
			if isFString && (c == '{' || c == '}') {
				if i+1 < len(s) && s[i+1] == c {
					i += 2
				} else {
					if c == '{' {
						depth = 1
					}
					i++
				}
				continue
			}
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
			continue
		}

		// Inside `{...}` interpolation of a nested f-string.
		switch c {
		case '{':
			depth++
			i++
		case '}':
			depth--
			i++
		case '#':
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				return 0, false
			}
			i += nl + 1
		case '`':
			end := strings.IndexByte(s[i+1:], '`')
			if end < 0 {
				return 0, false
			}
			i += end + 2
		case '\'', '"':
			next, ok := skipQuotedStringMode(
				s, i, c, IsRawStringPrefix(s, i), IsFStringPrefix(s, i), nestDepth+1,
			)
			if !ok {
				return 0, false
			}
			i = next
		case '\\':
			escStart := i
			dec, nextI, err := DecodeEscape(s, i)
			if err != nil {
				return 0, false
			}
			i = nextI
			switch dec {
			case "{":
				depth++
			case "}":
				depth--
			case "#":
				nl := strings.IndexByte(s[i:], '\n')
				if nl < 0 {
					return 0, false
				}
				i += nl + 1
			case "`":
				next, ok := skipOuterEscapedBacktickVerbatim(s, i)
				if !ok {
					return 0, false
				}
				i = next
			case `"`, `'`:
				nestedF := IsFStringPrefix(s, escStart)
				nestedRaw := IsRawStringPrefix(s, escStart)
				next, ok := skipOuterEscapedNestedVerbatim(
					s, i, dec[0], nestedF, nestedRaw, false, nestDepth+1,
				)
				if !ok {
					return 0, false
				}
				i = next
			}
		default:
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
		}
	}
	return 0, false
}

func skipOuterEscapedBacktickVerbatim(s string, start int) (int, bool) {
	for i := start; i < len(s); {
		if s[i] == '`' {
			return i + 1, true
		}
		if s[i] == '\\' {
			_, nextI, err := DecodeEscape(s, i)
			if err != nil {
				return 0, false
			}
			i = nextI
			continue
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return 0, false
}

func consumeIfSecondBraceStr(s string, pos int, br byte) (int, bool) {
	if pos >= len(s) {
		return pos, false
	}
	if s[pos] == br {
		return pos + 1, true
	}
	if s[pos] == '\\' {
		dec, nextI, err := DecodeEscape(s, pos)
		if err == nil && len(dec) == 1 && dec[0] == br {
			return nextI, true
		}
	}
	return pos, false
}

func skipOuterEscapedNestedVerbatim(
	s string,
	start int,
	nestedQ byte,
	isFString, isRaw, requireInnerEsc bool,
	nestDepth int,
) (int, bool) {
	if nestDepth > maxFStringDepth {
		return 0, false
	}
	i := start
	innerEsc := false
	depth := 0
	for i < len(s) {
		if !isFString || depth == 0 {
			if s[i] == '\\' {
				dec, nextI, err := DecodeEscape(s, i)
				if err != nil {
					return 0, false
				}
				i = nextI
				if len(dec) == 1 && dec[0] == nestedQ && (isRaw || innerEsc == requireInnerEsc) {
					return i, true
				}
				if isFString && !innerEsc && (dec == "{" || dec == "}") {
					var doubled bool
					i, doubled = consumeIfSecondBraceStr(s, i, dec[0])
					if !doubled && dec == "{" {
						depth = 1
					}
					innerEsc = false
					continue
				}
				innerEsc = !isRaw && !innerEsc && dec == `\`
				continue
			}
			if !requireInnerEsc && !innerEsc && s[i] == nestedQ {
				return i + 1, true
			}
			if isFString && !innerEsc && (s[i] == '{' || s[i] == '}') {
				br := s[i]
				var doubled bool
				i, doubled = consumeIfSecondBraceStr(s, i+1, br)
				if !doubled && br == '{' {
					depth = 1
				}
				continue
			}
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
			innerEsc = false
			continue
		}

		switch s[i] {
		case '{':
			depth++
			i++
			innerEsc = false
		case '}':
			depth--
			i++
			innerEsc = false
		case '#':
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				return 0, false
			}
			i += nl + 1
			innerEsc = false
		case '`':
			next, ok := skipOuterEscapedBacktickVerbatim(s, i+1)
			if !ok {
				return 0, false
			}
			i = next
			innerEsc = false
		case '\'', '"':
			if !innerEsc {
				nestedF := IsFStringPrefix(s, i)
				nestedRaw := IsRawStringPrefix(s, i)
				next, ok := skipOuterEscapedNestedVerbatim(
					s, i+1, s[i], nestedF, nestedRaw, false, nestDepth+1,
				)
				if !ok {
					return 0, false
				}
				i = next
				innerEsc = false
				continue
			}
			i++
			innerEsc = false
		case '\\':
			escStart := i
			dec, nextI, err := DecodeEscape(s, i)
			if err != nil {
				return 0, false
			}
			i = nextI
			if !innerEsc {
				switch dec {
				case "{":
					depth++
					innerEsc = false
					continue
				case "}":
					depth--
					innerEsc = false
					continue
				case "#":
					nl := strings.IndexByte(s[i:], '\n')
					if nl < 0 {
						return 0, false
					}
					i += nl + 1
					innerEsc = false
					continue
				case "`":
					next, ok := skipOuterEscapedBacktickVerbatim(s, i)
					if !ok {
						return 0, false
					}
					i = next
					innerEsc = false
					continue
				case `"`, `'`:
					nestedF := IsFStringPrefix(s, escStart)
					nestedRaw := IsRawStringPrefix(s, escStart)
					next, ok := skipOuterEscapedNestedVerbatim(
						s, i, dec[0], nestedF, nestedRaw, false, nestDepth+1,
					)
					if !ok {
						return 0, false
					}
					i = next
					innerEsc = false
					continue
				}
			} else if dec == `"` || dec == "'" {
				next, ok := skipOuterEscapedNestedVerbatim(
					s, i, dec[0], false, false, true, nestDepth+1,
				)
				if !ok {
					return 0, false
				}
				i = next
				innerEsc = false
				continue
			}
			innerEsc = !innerEsc && dec == `\`
		default:
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
			innerEsc = false
		}
	}
	return 0, false
}

// IsPlainInterpIdent reports whether s is a bare non-keyword identifier
// eligible for plain column/identifier handling inside f-string interpolation.
func IsPlainInterpIdent(s string) bool {
	if len(s) == 0 || len(s) > MaxIdentBytes {
		return false
	}
	lower := strings.ToLower(s)
	if len(lower) > MaxIdentBytes {
		return false
	}
	if token.LookupKeyword(lower) != token.TokenIdentifier {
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
func callName(e Expr) (string, []Ident, bool) {
	if id, ok := e.(*IdentExpr); ok {
		return id.Name, []Ident{{Name: id.Name, Quoted: id.Quoted}}, true
	}
	count := 0
	cur := e
	for {
		switch ex := cur.(type) {
		case *FieldAccessExpr:
			count++
			cur = ex.Parent
		case *IdentExpr:
			count++
			segs := make([]Ident, count)
			cur = e
			for i := count - 1; i > 0; i-- {
				fa := cur.(*FieldAccessExpr)
				segs[i] = Ident{Name: fa.Field, Quoted: fa.Quoted}
				cur = fa.Parent
			}
			segs[0] = Ident{Name: ex.Name, Quoted: ex.Quoted}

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
