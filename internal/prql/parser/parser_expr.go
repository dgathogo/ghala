package parser

import (
	"fmt"
	"strconv"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/lexer"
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

// Precedence levels, loosest first. Function application binds loosest of all
// (PRQL's operator table puts it below `||`), so `sum a + b` is `sum (a + b)`
// and a nested call must be parenthesized: `f (g x)`, not `f g x`.
const (
	precLowest    int = iota // entry sentinel: parse a full expression
	precFuncApply            // whitespace function application
	precOr
	precAnd
	precEquality
	precRelational
	precAdditive
	precMultiplicative
	precUnary
	precMember
)

const maxExprDepth = 500

// Parser parses PRQL tokens into AST nodes.
type Parser struct {
	tokens []token.Token
	pos    int
	depth  int
}

// NewParser creates a Parser over the provided token slice.
func NewParser(tokens []token.Token) *Parser {
	return &Parser{tokens: tokens, pos: 0}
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
	if tok.Type == token.TokenOr || (tok.Type == token.TokenKeyword && tok.Literal == "or") {
		return precOr
	}
	if tok.Type == token.TokenAnd || (tok.Type == token.TokenKeyword && tok.Literal == "and") {
		return precAnd
	}
	if tok.Type == token.TokenKeyword && tok.Literal == "is" {
		return precRelational
	}
	switch tok.Type {
	case token.TokenEq, token.TokenNeq:
		return precEquality
	case token.TokenLt, token.TokenLte, token.TokenGt, token.TokenGte:
		return precRelational
	case token.TokenPlus, token.TokenMinus:
		return precAdditive
	case token.TokenStar, token.TokenSlash, token.TokenPercent:
		return precMultiplicative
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
		token.TokenBlob, token.TokenParam, token.TokenLParen, token.TokenNot:
		return true
	case token.TokenKeyword:
		switch tok.Literal {
		case "true", "false", "null", "not", "this", "that":
			return true
		}
	}
	return false
}

// ParseExpr parses a PRQL expression string into an ast.Expr AST node.
func ParseExpr(input string) (ast.Expr, error) {
	tokens, err := lexer.TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, &ParseError{Pos: token.Pos{Line: 1, Column: 1}, Msg: "empty expression"}
	}
	p := NewParser(tokens)
	expr, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: fmt.Sprintf("unexpected extra token %q", p.cur().Literal)}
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
	case token.TokenNumber, token.TokenString, token.TokenDate, token.TokenBlob:
		p.advance()
		return &ast.LiteralExpr{Type: tok.Type, Value: tok.Literal, Position: tok.Pos}, nil

	case token.TokenParam:
		p.advance()
		index := 1
		if len(tok.Literal) > 1 {
			if idx, err := strconv.Atoi(tok.Literal[1:]); err == nil {
				index = idx
			}
		}
		return &ast.ParamExpr{Index: index, Position: tok.Pos}, nil

	case token.TokenIdentifier:
		p.advance()
		return &ast.IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil

	case token.TokenKeyword:
		if tok.Literal == "true" || tok.Literal == "false" || tok.Literal == "null" {
			p.advance()
			return &ast.LiteralExpr{Type: token.TokenKeyword, Value: tok.Literal, Position: tok.Pos}, nil
		}
		if tok.Literal == "not" {
			p.advance()
			sub, err := p.ParseExpression(precUnary)
			if err != nil {
				return nil, err
			}
			return &ast.UnaryExpr{Op: token.TokenNot, Expr: sub, Position: tok.Pos}, nil
		}
		if tok.Literal == "this" || tok.Literal == "that" {
			p.advance()
			return &ast.IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil
		}
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unexpected keyword %q in expression", tok.Literal)}

	case token.TokenMinus, token.TokenNot:
		p.advance()
		sub, err := p.ParseExpression(precUnary)
		if err != nil {
			return nil, err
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

	switch tok.Type {
	case token.TokenDot:
		p.advance()
		if p.cur().Type != token.TokenIdentifier {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		identTok := p.advance()
		return &ast.FieldAccessExpr{Parent: left, Field: identTok.Literal, Position: tok.Pos}, nil

	case token.TokenKeyword:
		if tok.Literal == "is" {
			isPos := p.advance().Pos // consume 'is'
			not := false
			if p.cur().Type == token.TokenKeyword && p.cur().Literal == "not" {
				p.advance() // consume 'not'
				not = true
			}
			if p.cur().Type != token.TokenKeyword || p.cur().Literal != "null" {
				return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'null' after 'is'"}
			}
			p.advance() // consume 'null'
			return &ast.IsNullExpr{Expr: left, Not: not, Position: isPos}, nil
		}
	}

	// Whitespace function application: a (possibly module-qualified) name
	// followed by an expression.
	if startsExpr(tok) {
		name, ok := callName(left)
		if !ok {
			return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unexpected token %q", tok.Literal)}
		}
		return p.parseCall(name, left.Pos())
	}

	// Binary operators
	opTok := p.advance()
	opType := opTok.Type
	switch opTok.Literal {
	case "or":
		opType = token.TokenOr
	case "and":
		opType = token.TokenAnd
	}
	prec := p.precedenceOf(opTok)
	right, err := p.ParseExpression(prec)
	if err != nil {
		return nil, err
	}
	return &ast.BinaryExpr{Left: left, Op: opType, Right: right, Position: opTok.Pos}, nil
}

// parseCall parses the whitespace-separated argument list of a function call.
// Arguments are parsed at precFuncApply, so a nested call must be parenthesized
// (`f (g x)`, not `f g x`). A named argument is `name:value`.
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
		val, err := p.ParseExpression(precFuncApply)
		if err != nil {
			return nil, err
		}
		args = append(args, ast.CallArg{Value: val})
	}
	return &ast.CallExpr{Func: name, Args: args, Position: pos}, nil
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
