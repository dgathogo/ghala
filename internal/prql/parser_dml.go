package prql

import "fmt"

// ParseDML parses an insert, update, or delete statement string.
func ParseDML(input string) (Statement, error) {
	tokens, err := TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	return p.ParseDML()
}

// ParseStatement is the top-level parser for any PRQL statement (Pipeline, DDL, DML).
func ParseStatement(input string) (Statement, error) {
	tokens, err := TokenizeAll(input)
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
func ParseStatements(input string) ([]Statement, error) {
	tokens, err := TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	var stmts []Statement
	for {
		p.skipSeparators()
		if p.cur().Type == TokenEOF {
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

// ParseStatement parses any top-level statement based on the leading keyword.
func (p *Parser) ParseStatement() (Statement, error) {
	p.skipSeparators()
	if p.cur().Type == TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty statement"}
	}

	tok := p.cur()
	if tok.Type != TokenKeyword {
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
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("unrecognized statement keyword %q", tok.Literal),
		}
	}
}

// ParseDML parses an insert, update, or delete statement.
func (p *Parser) ParseDML() (Statement, error) {
	p.skipSeparators()
	if p.cur().Type == TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty DML statement"}
	}

	tok := p.cur()
	if tok.Type != TokenKeyword {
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

func (p *Parser) parseInsert() (*InsertStmt, error) {
	startPos := p.advance().Pos // consume 'insert'

	table, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	if p.cur().Type != TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after table name in insert"}
	}
	p.advance() // consume '['

	var rows []RowValue
	for {
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		if p.cur().Type == TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '[' in insert statement"}
		}

		row, err := p.parseRowValue()
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in insert row list"}
	}

	return &InsertStmt{
		Table:    table,
		Rows:     rows,
		Position: startPos,
	}, nil
}

func (p *Parser) parseRowValue() (RowValue, error) {
	if p.cur().Type != TokenLBrace {
		return RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' to start row value"}
	}
	p.advance() // consume '{'

	fields := make(map[string]Expr)
	for {
		if p.cur().Type == TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == TokenEOF {
			return RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in row value"}
		}

		fieldName, err := p.parseDottedIdentifier()
		if err != nil {
			return RowValue{}, err
		}

		if p.cur().Type != TokenColon && p.cur().Type != TokenAssign {
			return RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "expected ':' or '=' after field name"}
		}
		p.advance() // consume ':' or '='

		val, err := p.ParseExpression(precLowest)
		if err != nil {
			return RowValue{}, err
		}
		fields[fieldName] = val

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRBrace {
			p.advance()
			break
		}
		return RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in row value"}
	}

	return RowValue{Fields: fields}, nil
}

func (p *Parser) parseFromStatement() (Statement, error) {
	startTok := p.cur()
	p.advance() // consume 'from'

	source, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	pipe := PipelineStmt{
		Source:   source,
		Position: startTok.Pos,
	}

	for {
		hasSep := p.skipSeparators()
		if p.cur().Type == TokenEOF {
			break
		}
		if !hasSep {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("expected '|' or newline before %q", p.cur().Literal),
			}
		}

		if p.cur().Type == TokenKeyword && p.cur().Literal == "update" {
			updatePos := p.advance().Pos // consume 'update'
			assignments, err := p.parseUpdateAssignments()
			if err != nil {
				return nil, err
			}
			p.skipSeparators()
			if p.cur().Type != TokenEOF {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: fmt.Sprintf("unexpected token %q after update", p.cur().Literal),
				}
			}
			return &UpdateStmt{
				Source:      pipe,
				Assignments: assignments,
				Position:    updatePos,
			}, nil
		}

		if p.cur().Type == TokenKeyword && p.cur().Literal == "delete" {
			deletePos := p.advance().Pos // consume 'delete'
			p.skipSeparators()
			if p.cur().Type != TokenEOF {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: fmt.Sprintf("unexpected token %q after delete", p.cur().Literal),
				}
			}
			return &DeleteStmt{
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

func (p *Parser) parseUpdateAssignments() ([]Assignment, error) {
	var assignments []Assignment

	if p.cur().Type == TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == TokenRBrace {
				p.advance()
				break
			}
			if p.cur().Type == TokenEOF {
				return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in update statement"}
			}

			assign, err := p.parseUpdateAssignment()
			if err != nil {
				return nil, err
			}
			assignments = append(assignments, assign)

			if p.cur().Type == TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == TokenRBrace {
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

func (p *Parser) parseUpdateAssignment() (Assignment, error) {
	name, err := p.parseDottedIdentifier()
	if err != nil {
		return Assignment{}, err
	}

	if p.cur().Type != TokenColon && p.cur().Type != TokenAssign {
		return Assignment{}, &ParseError{Pos: p.cur().Pos, Msg: "expected ':' or '=' after field name in update"}
	}
	p.advance() // consume ':' or '='

	val, err := p.ParseExpression(precLowest)
	if err != nil {
		return Assignment{}, err
	}

	return Assignment{Name: name, Value: val}, nil
}

func (p *Parser) parseCheckpoint() *CheckpointStmt {
	pos := p.advance().Pos // consume 'checkpoint'
	return &CheckpointStmt{Position: pos}
}

func (p *Parser) parseFlush() *FlushStmt {
	pos := p.advance().Pos // consume 'flush'
	target := ""
	if p.cur().Type == TokenKeyword || p.cur().Type == TokenIdentifier {
		target = p.advance().Literal
	}
	return &FlushStmt{Target: target, Position: pos}
}

func (p *Parser) parseBegin() *BeginStmt {
	pos := p.advance().Pos // consume 'begin'
	return &BeginStmt{Position: pos}
}

func (p *Parser) parseCommit() *CommitStmt {
	pos := p.advance().Pos // consume 'commit'
	return &CommitStmt{Position: pos}
}

func (p *Parser) parseRollback() *RollbackStmt {
	pos := p.advance().Pos // consume 'rollback'
	return &RollbackStmt{Position: pos}
}
