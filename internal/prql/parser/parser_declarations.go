package parser

import (
	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// parseLet parses a `let` variable declaration: `let name = expr`, optionally
// annotated (`let name <t> = expr`). The value may be a function definition.
func (p *Parser) parseLet() (*ast.LetStmt, error) {
	pos := p.advance().Pos // consume 'let'

	name, err := p.parseIdentName("expected a name after 'let'")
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
	return &ast.LetStmt{Name: name, Annotation: ann, Value: val, Position: pos}, nil
}

// parseModule parses a `module` declaration: `module name` (a file reference) or
// `module name { decls }` (an inline namespace).
func (p *Parser) parseModule() (*ast.ModuleStmt, error) {
	p.depth++
	if p.depth > maxExprDepth {
		p.depth--
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "maximum module nesting depth exceeded"}
	}
	defer func() { p.depth-- }()

	pos := p.advance().Pos // consume 'module'

	name, err := p.parseIdentName("expected a module name")
	if err != nil {
		return nil, err
	}
	stmt := &ast.ModuleStmt{Name: name, Position: pos}

	if p.cur().Type != token.TokenLBrace {
		return stmt, nil
	}
	p.advance() // consume '{'

	for {
		p.skipSeparators()
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '{' in module declaration"}
		}
		decl, err := p.ParseStatement()
		if err != nil {
			return nil, err
		}
		stmt.Decls = append(stmt.Decls, decl)
	}
	return stmt, nil
}

// parseImport parses an `import` declaration: `import path` or
// `import path as alias`.
func (p *Parser) parseImport() (*ast.ImportStmt, error) {
	pos := p.advance().Pos // consume 'import'

	path, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}
	stmt := &ast.ImportStmt{Path: path, Position: pos}

	if isIdentLike(p.cur()) && p.cur().Literal == "as" {
		p.advance() // consume 'as'
		alias, err := p.parseIdentName("expected an alias after 'as'")
		if err != nil {
			return nil, err
		}
		stmt.Alias = alias
	}
	return stmt, nil
}

// parseInternal parses an `internal` declaration: `internal name = expr`.
func (p *Parser) parseInternal() (*ast.InternalStmt, error) {
	pos := p.advance().Pos // consume 'internal'

	name, err := p.parseIdentName("expected a name after 'internal'")
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenAssign {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '=' in internal declaration"}
	}
	p.advance() // consume '='

	val, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	return &ast.InternalStmt{Name: name, Value: val, Position: pos}, nil
}
