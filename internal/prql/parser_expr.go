package prql

import (
	"fmt"
	"strconv"
)

// ParseError records the position and description of a syntax error.
type ParseError struct {
	Pos Pos
	Msg string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("syntax error at line %d, column %d: %s", e.Pos.Line, e.Pos.Column, e.Msg)
}

const (
	precLowest int = iota
	precOr
	precAnd
	precEquality
	precRelational
	precAdditive
	precMultiplicative
	precUnary
	precCall
	precMember
)

const maxExprDepth = 500

// Parser parses PRQL tokens into AST nodes.
type Parser struct {
	tokens []Token
	pos    int
	depth  int
}

// NewParser creates a Parser over the provided token slice.
func NewParser(tokens []Token) *Parser {
	return &Parser{tokens: tokens, pos: 0}
}

func (p *Parser) cur() Token {
	if p.pos >= len(p.tokens) {
		lastPos := Pos{Line: 1, Column: 1}
		if len(p.tokens) > 0 {
			lastPos = p.tokens[len(p.tokens)-1].Pos
		}
		return Token{Type: TokenEOF, Literal: "", Pos: lastPos}
	}
	return p.tokens[p.pos]
}

func (p *Parser) advance() Token {
	tok := p.cur()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *Parser) curPrecedence() int {
	return p.precedenceOf(p.cur())
}

func (p *Parser) precedenceOf(tok Token) int {
	if tok.Type == TokenOr || (tok.Type == TokenKeyword && tok.Literal == "or") {
		return precOr
	}
	if tok.Type == TokenAnd || (tok.Type == TokenKeyword && tok.Literal == "and") {
		return precAnd
	}
	if tok.Type == TokenKeyword && tok.Literal == "is" {
		return precRelational
	}
	switch tok.Type {
	case TokenEq, TokenNeq:
		return precEquality
	case TokenLt, TokenLte, TokenGt, TokenGte:
		return precRelational
	case TokenPlus, TokenMinus:
		return precAdditive
	case TokenStar, TokenSlash, TokenPercent:
		return precMultiplicative
	case TokenLParen:
		return precCall
	case TokenDot:
		return precMember
	default:
		return precLowest
	}
}

// ParseExpr parses a PRQL expression string into an Expr AST node.
func ParseExpr(input string) (Expr, error) {
	tokens, err := TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, &ParseError{Pos: Pos{Line: 1, Column: 1}, Msg: "empty expression"}
	}
	p := NewParser(tokens)
	expr, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	if p.cur().Type != TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: fmt.Sprintf("unexpected extra token %q", p.cur().Literal)}
	}
	return expr, nil
}

// ParseExpression parses an expression using Pratt top-down operator precedence.
func (p *Parser) ParseExpression(precedence int) (Expr, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxExprDepth {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "maximum expression nesting depth exceeded"}
	}

	tok := p.cur()
	if tok.Type == TokenEOF {
		return nil, &ParseError{Pos: tok.Pos, Msg: "unexpected end of expression"}
	}

	left, err := p.parsePrefix()
	if err != nil {
		return nil, err
	}

	for p.cur().Type != TokenEOF && precedence < p.curPrecedence() {
		left, err = p.parseInfix(left)
		if err != nil {
			return nil, err
		}
	}

	return left, nil
}

func (p *Parser) parsePrefix() (Expr, error) {
	tok := p.cur()

	switch tok.Type {
	case TokenNumber, TokenString, TokenDate, TokenBlob:
		p.advance()
		return &LiteralExpr{Type: tok.Type, Value: tok.Literal, Position: tok.Pos}, nil

	case TokenParam:
		p.advance()
		index := 1
		if len(tok.Literal) > 1 {
			if idx, err := strconv.Atoi(tok.Literal[1:]); err == nil {
				index = idx
			}
		}
		return &ParamExpr{Index: index, Position: tok.Pos}, nil

	case TokenIdentifier:
		p.advance()
		return &IdentExpr{Name: tok.Literal, Position: tok.Pos}, nil

	case TokenKeyword:
		if tok.Literal == "true" || tok.Literal == "false" || tok.Literal == "null" {
			p.advance()
			return &LiteralExpr{Type: TokenKeyword, Value: tok.Literal, Position: tok.Pos}, nil
		}
		if tok.Literal == "not" {
			p.advance()
			sub, err := p.ParseExpression(precUnary)
			if err != nil {
				return nil, err
			}
			return &UnaryExpr{Op: TokenNot, Expr: sub, Position: tok.Pos}, nil
		}
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unexpected keyword %q in expression", tok.Literal)}

	case TokenMinus, TokenNot:
		p.advance()
		sub, err := p.ParseExpression(precUnary)
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: tok.Type, Expr: sub, Position: tok.Pos}, nil

	case TokenLParen:
		p.advance()
		sub, err := p.ParseExpression(precLowest)
		if err != nil {
			return nil, err
		}
		if p.cur().Type != TokenRParen {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected closing parenthesis ')'"}
		}
		p.advance()
		return sub, nil

	default:
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unexpected token %q", tok.Literal)}
	}
}

func (p *Parser) parseInfix(left Expr) (Expr, error) {
	tok := p.cur()

	switch tok.Type {
	case TokenDot:
		p.advance()
		if p.cur().Type != TokenIdentifier {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		identTok := p.advance()
		return &FieldAccessExpr{Parent: left, Field: identTok.Literal, Position: tok.Pos}, nil

	case TokenLParen:
		ident, ok := left.(*IdentExpr)
		if !ok {
			return nil, &ParseError{Pos: tok.Pos, Msg: "expected function identifier before '('"}
		}
		p.advance()
		args, err := p.parseCallArgs()
		if err != nil {
			return nil, err
		}
		return &CallExpr{Func: ident.Name, Args: args, Position: ident.Pos()}, nil

	case TokenKeyword:
		if tok.Literal == "is" {
			isPos := p.advance().Pos // consume 'is'
			not := false
			if p.cur().Type == TokenKeyword && p.cur().Literal == "not" {
				p.advance() // consume 'not'
				not = true
			}
			if p.cur().Type != TokenKeyword || p.cur().Literal != "null" {
				return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'null' after 'is'"}
			}
			p.advance() // consume 'null'
			return &IsNullExpr{Expr: left, Not: not, Position: isPos}, nil
		}
		fallthrough

	default:
		// Binary operators
		opTok := p.advance()
		opType := opTok.Type
		switch opTok.Literal {
		case "or":
			opType = TokenOr
		case "and":
			opType = TokenAnd
		}
		prec := p.precedenceOf(opTok)
		right, err := p.ParseExpression(prec)
		if err != nil {
			return nil, err
		}
		return &BinaryExpr{Left: left, Op: opType, Right: right, Position: opTok.Pos}, nil
	}
}

func (p *Parser) parseCallArgs() ([]Expr, error) {
	var args []Expr
	if p.cur().Type == TokenRParen {
		p.advance()
		return args, nil
	}

	for {
		arg, err := p.ParseExpression(precLowest)
		if err != nil {
			return nil, err
		}
		args = append(args, arg)

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRParen {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ')' in function argument list"}
	}
	return args, nil
}
