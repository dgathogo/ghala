package parser

import (
	"fmt"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

// parseLet parses a `let` variable declaration: `let name = expr`, optionally
// annotated (`let name <t> = expr`). The value may be a function definition.
func (p *Parser) parseLet() (*ast.LetStmt, error) {
	pos := p.advance().Pos // consume 'let'

	id, err := p.parseIdent("expected a name after 'let'")
	if err != nil {
		return nil, err
	}

	var ann *ast.TypeAnnotation
	if p.cur().Type == token.TokenLt {
		ann, err = p.parseTypeAnnotation()
		if err != nil {
			return nil, err
		}
	}

	if p.cur().Type != token.TokenAssign {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '=' in let declaration"}
	}
	p.advance() // consume '='

	val, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after let declaration", p.cur().Literal),
		}
	}
	return &ast.LetStmt{
		Name:       id.Name,
		Quoted:     id.Quoted,
		Annotation: ann,
		Value:      val,
		Position:   pos,
	}, nil
}
