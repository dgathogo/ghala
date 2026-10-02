package parser

import (
	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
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

// parseTypeExpr parses a type expression. It currently handles named types;
// array, tuple, and function types are added with the rest of the type grammar.
func (p *Parser) parseTypeExpr() (ast.TypeExpr, error) {
	if !isIdentLike(p.cur()) {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected a type name"}
	}
	tok := p.advance()
	return &ast.NamedType{Name: tok.Literal, Position: tok.Pos}, nil
}
