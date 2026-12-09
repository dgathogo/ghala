package parser

import (
	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

// parseTypeAnnotation parses a `<type>` annotation attached to a binding or a
// function parameter.
func (p *Parser) parseTypeAnnotation() (*ast.TypeAnnotation, error) {
	pos := p.cur().Pos
	if p.cur().Type != token.TokenLt {
		return nil, &ParseError{Pos: pos, Msg: "expected '<' to start a type annotation"}
	}
	p.advance() // consume '<'

	typ, err := p.parseTypeExpr()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenGt {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '>' to close a type annotation"}
	}
	p.advance() // consume '>'
	return &ast.TypeAnnotation{Type: typ, Position: pos}, nil
}

// parseTypeExpr parses a type expression: a named type, an array type `[T]`, a
// tuple type `{a = T, U}`, or a function type `func T -> U`.
func (p *Parser) parseTypeExpr() (ast.TypeExpr, error) {
	p.depth++
	if p.depth > p.maxASTDepth() {
		p.depth--
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "maximum type nesting depth exceeded"}
	}
	defer func() { p.depth-- }()

	switch p.cur().Type {
	case token.TokenLBrack:
		return p.parseArrayType()
	case token.TokenLBrace:
		return p.parseTupleType()
	case token.TokenKeyword:
		if p.cur().Literal == "func" {
			return p.parseFuncType()
		}
	}
	if !isIdentLike(p.cur()) {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected a type name"}
	}
	tok := p.advance()
	return &ast.NamedType{
		Name:     tok.Literal,
		Quoted:   tok.Type == token.TokenQuotedIdent,
		Position: tok.Pos,
	}, nil
}

// parseArrayType parses an array type `[T]`.
func (p *Parser) parseArrayType() (ast.TypeExpr, error) {
	pos := p.advance().Pos // consume '['
	elem, err := p.parseTypeExpr()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenRBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ']' to close an array type"}
	}
	p.advance() // consume ']'
	return &ast.ArrayType{Elem: elem, Position: pos}, nil
}

// parseTupleType parses a tuple type `{a = T, U}`. Fields may be named
// (`a = T`) or positional (`T`).
func (p *Parser) parseTupleType() (ast.TypeExpr, error) {
	pos := p.advance().Pos // consume '{'
	var fields []ast.TypeField
	for p.cur().Type != token.TokenRBrace {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '{' in tuple type"}
		}

		var (
			name   string
			quoted bool
		)
		if isIdentLike(p.cur()) && p.peek().Type == token.TokenAssign {
			tok := p.advance()
			name = tok.Literal
			quoted = tok.Type == token.TokenQuotedIdent
			p.advance() // consume '='
		}
		typ, err := p.parseTypeExpr()
		if err != nil {
			return nil, err
		}
		fields = append(fields, ast.TypeField{Name: name, Quoted: quoted, Type: typ})

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type != token.TokenRBrace {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in tuple type"}
		}
	}
	p.advance() // consume '}'
	if len(fields) == 0 {
		return nil, &ParseError{Pos: pos, Msg: "struct type requires at least one field"}
	}
	return &ast.TupleType{Fields: fields, Position: pos}, nil
}

// parseFuncType parses a function type `func T -> U`.
func (p *Parser) parseFuncType() (ast.TypeExpr, error) {
	pos := p.advance().Pos // consume 'func'
	param, err := p.parseTypeExpr()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenArrow {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '->' in function type"}
	}
	p.advance() // consume '->'
	ret, err := p.parseTypeExpr()
	if err != nil {
		return nil, err
	}
	return &ast.FuncType{Param: param, Ret: ret, Position: pos}, nil
}
