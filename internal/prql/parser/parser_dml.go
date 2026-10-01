package parser

import (
	"fmt"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/lexer"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// ParseDML parses an insert, update, or delete statement string.
func ParseDML(input string) (ast.Statement, error) {
	tokens, err := lexer.TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	return p.ParseDML()
}

// ParseStatement is the top-level parser for any PRQL statement (Pipeline, DDL, DML).
func ParseStatement(input string) (ast.Statement, error) {
	tokens, err := lexer.TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	return p.ParseStatement()
}

// ParseStatements parses one or more PRQL statements from the input string.
// An input whose tokens are all separators (pipes/newlines/comments) yields a
// nil error with zero statements; any non-separator token is either parsed
// into a statement or reported as an error — tokens are never silently dropped.
func ParseStatements(input string) ([]ast.Statement, error) {
	tokens, err := lexer.TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	var stmts []ast.Statement
	for {
		p.skipSeparators()
		if p.cur().Type == token.TokenEOF {
			break
		}
		stmt, err := p.ParseStatement()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, stmt)
	}
	return stmts, nil
}

// unimplementedKeyword returns a targeted error message for a PRQL keyword that
// ZenithDB recognizes but does not implement, or "" if the keyword is not one of
// them. Recognizing the keyword yields a precise "not implemented" error instead
// of a generic syntax error.
func unimplementedKeyword(kw string) string {
	switch kw {
	case "let", "func", "module", "import", "internal":
		return fmt.Sprintf("%q declarations are not implemented", kw)
	case "into":
		return "`into` is not implemented"
	case "case":
		return "`case` expressions are not implemented"
	case "group", "aggregate", "window", "append", "remove", "intersect", "loop":
		return fmt.Sprintf("the %q transform is not implemented", kw)
	}
	return ""
}

// ParseStatement parses any top-level statement based on the leading keyword.
func (p *Parser) ParseStatement() (ast.Statement, error) {
	p.resetParams()
	p.skipSeparators()
	p.skipPrqlHeader()
	p.skipSeparators()
	if p.cur().Type == token.TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty statement"}
	}

	tok := p.cur()
	if tok.Type != token.TokenKeyword {
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("expected statement keyword, got %q", tok.Literal),
		}
	}

	switch tok.Literal {
	case "create", "drop":
		return p.ParseDDL()
	case "insert":
		return p.parseInsert()
	case "from":
		return p.parseFromStatement()
	case "checkpoint":
		return p.parseCheckpoint(), nil
	case "flush":
		return p.parseFlush(), nil
	case "begin":
		return p.parseBegin(), nil
	case "commit":
		return p.parseCommit(), nil
	case "rollback":
		return p.parseRollback(), nil
	default:
		if msg := unimplementedKeyword(tok.Literal); msg != "" {
			return nil, &ParseError{Pos: tok.Pos, Msg: msg}
		}
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("unrecognized statement keyword %q", tok.Literal),
		}
	}
}

// ParseDML parses an insert, update, or delete statement.
func (p *Parser) ParseDML() (ast.Statement, error) {
	p.resetParams()
	p.skipSeparators()
	if p.cur().Type == token.TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty DML statement"}
	}

	tok := p.cur()
	if tok.Type != token.TokenKeyword {
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("expected 'insert' or 'from', got %q", tok.Literal),
		}
	}

	switch tok.Literal {
	case "insert":
		return p.parseInsert()
	case "from":
		return p.parseFromStatement()
	default:
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("expected 'insert' or 'from' for DML, got %q", tok.Literal),
		}
	}
}

func (p *Parser) parseInsert() (*ast.InsertStmt, error) {
	startPos := p.advance().Pos // consume 'insert'

	table, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	if p.cur().Type != token.TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after table name in insert"}
	}
	p.advance() // consume '['

	var rows []ast.RowValue
	for {
		if p.cur().Type == token.TokenRBrack {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '[' in insert statement"}
		}

		row, err := p.parseRowValue()
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrack {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in insert row list"}
	}

	return &ast.InsertStmt{
		Table:    table,
		Rows:     rows,
		Position: startPos,
	}, nil
}

func (p *Parser) parseRowValue() (ast.RowValue, error) {
	if p.cur().Type != token.TokenLBrace {
		return ast.RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' to start row value"}
	}
	p.advance() // consume '{'

	fields := make(map[string]ast.Expr)
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return ast.RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in row value"}
		}

		fieldName, err := p.parseDottedIdentifier()
		if err != nil {
			return ast.RowValue{}, err
		}

		if p.cur().Type != token.TokenColon && p.cur().Type != token.TokenAssign {
			return ast.RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "expected ':' or '=' after field name"}
		}
		p.advance() // consume ':' or '='

		val, err := p.ParseExpression(precLowest)
		if err != nil {
			return ast.RowValue{}, err
		}
		fields[fieldName] = val

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		return ast.RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in row value"}
	}

	return ast.RowValue{Fields: fields}, nil
}

func (p *Parser) parseFromStatement() (ast.Statement, error) {
	startTok := p.cur()
	p.advance() // consume 'from'

	pipe := ast.PipelineStmt{Position: startTok.Pos}
	if err := p.parsePipelineSource(&pipe); err != nil {
		return nil, err
	}

	for {
		hasSep := p.skipSeparators()
		if p.cur().Type == token.TokenEOF {
			break
		}
		if !hasSep {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("expected '|' or newline before %q", p.cur().Literal),
			}
		}

		if p.cur().Type == token.TokenKeyword && p.cur().Literal == "update" {
			updatePos := p.advance().Pos // consume 'update'
			assignments, err := p.parseUpdateAssignments()
			if err != nil {
				return nil, err
			}
			p.skipSeparators()
			if p.cur().Type != token.TokenEOF {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: fmt.Sprintf("unexpected token %q after update", p.cur().Literal),
				}
			}
			return &ast.UpdateStmt{
				Source:      pipe,
				Assignments: assignments,
				Position:    updatePos,
			}, nil
		}

		if p.cur().Type == token.TokenKeyword && p.cur().Literal == "delete" {
			deletePos := p.advance().Pos // consume 'delete'
			p.skipSeparators()
			if p.cur().Type != token.TokenEOF {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: fmt.Sprintf("unexpected token %q after delete", p.cur().Literal),
				}
			}
			return &ast.DeleteStmt{
				Source:   pipe,
				Position: deletePos,
			}, nil
		}

		transform, err := p.parseTransform()
		if err != nil {
			return nil, err
		}
		pipe.Transforms = append(pipe.Transforms, transform)
	}

	return &pipe, nil
}

func (p *Parser) parseUpdateAssignments() ([]ast.Assignment, error) {
	var assignments []ast.Assignment

	if p.cur().Type == token.TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			if p.cur().Type == token.TokenEOF {
				return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in update statement"}
			}

			assign, err := p.parseUpdateAssignment()
			if err != nil {
				return nil, err
			}
			assignments = append(assignments, assign)

			if p.cur().Type == token.TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in update assignments"}
		}
	} else {
		assign, err := p.parseUpdateAssignment()
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, assign)
	}

	if len(assignments) == 0 {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "update requires at least one assignment"}
	}

	return assignments, nil
}

func (p *Parser) parseUpdateAssignment() (ast.Assignment, error) {
	name, err := p.parseDottedIdentifier()
	if err != nil {
		return ast.Assignment{}, err
	}

	if p.cur().Type != token.TokenColon && p.cur().Type != token.TokenAssign {
		return ast.Assignment{}, &ParseError{Pos: p.cur().Pos, Msg: "expected ':' or '=' after field name in update"}
	}
	p.advance() // consume ':' or '='

	val, err := p.ParseExpression(precLowest)
	if err != nil {
		return ast.Assignment{}, err
	}

	return ast.Assignment{Name: name, Value: val}, nil
}

func (p *Parser) parseCheckpoint() *ast.CheckpointStmt {
	pos := p.advance().Pos // consume 'checkpoint'
	return &ast.CheckpointStmt{Position: pos}
}

func (p *Parser) parseFlush() *ast.FlushStmt {
	pos := p.advance().Pos // consume 'flush'
	target := ""
	if p.cur().Type == token.TokenKeyword || p.cur().Type == token.TokenIdentifier {
		target = p.advance().Literal
	}
	return &ast.FlushStmt{Target: target, Position: pos}
}

func (p *Parser) parseBegin() *ast.BeginStmt {
	pos := p.advance().Pos // consume 'begin'
	return &ast.BeginStmt{Position: pos}
}

func (p *Parser) parseCommit() *ast.CommitStmt {
	pos := p.advance().Pos // consume 'commit'
	return &ast.CommitStmt{Position: pos}
}

func (p *Parser) parseRollback() *ast.RollbackStmt {
	pos := p.advance().Pos // consume 'rollback'
	return &ast.RollbackStmt{Position: pos}
}
