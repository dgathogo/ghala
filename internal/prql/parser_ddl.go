package prql

import (
	"fmt"
	"strings"
)

// ParseDDL parses a DDL statement string into a Statement AST node.
func ParseDDL(input string) (Statement, error) {
	tokens, err := TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	return p.ParseDDL()
}

// ParseDDL parses a DDL statement starting with `create` or `drop`.
func (p *Parser) ParseDDL() (Statement, error) {
	p.skipSeparators()
	if p.cur().Type == TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty DDL statement"}
	}

	tok := p.cur()
	if tok.Type != TokenKeyword {
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("expected 'create' or 'drop', got %q", tok.Literal),
		}
	}

	switch tok.Literal {
	case "create":
		return p.parseCreate()
	case "drop":
		return p.parseDrop()
	default:
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("expected 'create' or 'drop', got %q", tok.Literal),
		}
	}
}

func (p *Parser) parseCreate() (Statement, error) {
	startPos := p.advance().Pos // consume 'create'

	if p.cur().Type != TokenKeyword {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected entity type after 'create' (enum, type, table, index)",
		}
	}

	entityTok := p.advance()
	switch entityTok.Literal {
	case "enum":
		return p.parseCreateEnum(startPos)
	case "type":
		return p.parseCreateType(startPos)
	case "table":
		return p.parseCreateTable(startPos)
	case "index":
		return p.parseCreateIndex(startPos)
	case "unique":
		if p.cur().Type != TokenKeyword || p.cur().Literal != "index" {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'index' after 'unique'",
			}
		}
		p.advance() // consume 'index'
		stmt, err := p.parseCreateIndex(startPos)
		if err != nil {
			return nil, err
		}
		stmt.Unique = true
		return stmt, nil
	default:
		return nil, &ParseError{
			Pos: entityTok.Pos,
			Msg: fmt.Sprintf("unknown entity type %q after 'create'", entityTok.Literal),
		}
	}
}

func (p *Parser) parseCreateEnum(pos Pos) (*CreateEnumStmt, error) {
	if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected enum name"}
	}
	name := p.advance().Literal

	if p.cur().Type != TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after enum name"}
	}
	p.advance() // consume '['

	var values []string
	for {
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		if p.cur().Type == TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '[' in enum definition"}
		}
		if p.cur().Type != TokenString {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected string literal enum value, got " + p.cur().Literal,
			}
		}
		values = append(values, p.advance().Literal)

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in enum value list"}
	}

	return &CreateEnumStmt{Name: name, Values: values, Position: pos}, nil
}

func (p *Parser) parseCreateType(pos Pos) (*CreateTypeStmt, error) {
	if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected type name"}
	}
	name := p.advance().Literal

	if p.cur().Type != TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after type name"}
	}
	p.advance() // consume '['

	var fields []TypeField
	for {
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		if p.cur().Type == TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '[' in type definition"}
		}

		if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected field name in type definition"}
		}
		fieldName := p.advance().Literal

		if p.cur().Type != TokenColon {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ':' after field name"}
		}
		p.advance() // consume ':'

		if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected field type"}
		}
		fieldType := p.advance().Literal

		var notNull bool
		for p.cur().Type == TokenKeyword {
			switch p.cur().Literal {
			case "not_null":
				notNull = true
				p.advance()
			default:
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: fmt.Sprintf("composite type field does not support %q attribute", p.cur().Literal),
				}
			}
		}

		fields = append(fields, TypeField{Name: fieldName, Type: fieldType, NotNull: notNull})

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in type field list"}
	}

	return &CreateTypeStmt{Name: name, Fields: fields, Position: pos}, nil
}

func (p *Parser) parseCreateTable(pos Pos) (*CreateTableStmt, error) {
	if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected table name"}
	}
	name := p.advance().Literal

	if p.cur().Type != TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after table name"}
	}
	p.advance() // consume '['

	var columns []ColumnDef
	for {
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		if p.cur().Type == TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '[' in table definition"}
		}

		col, err := p.parseColumnDef()
		if err != nil {
			return nil, err
		}
		columns = append(columns, col)

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in column definition list"}
	}

	return &CreateTableStmt{Name: name, Columns: columns, Position: pos}, nil
}

func (p *Parser) parseColumnDef() (ColumnDef, error) {
	colName, err := p.parseDottedIdentifier()
	if err != nil {
		return ColumnDef{}, err
	}
	if strings.Contains(colName, ".") {
		return ColumnDef{}, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("dotted column name %q not allowed in table definition", colName),
		}
	}

	if p.cur().Type != TokenColon {
		return ColumnDef{}, &ParseError{Pos: p.cur().Pos, Msg: "expected ':' after column name"}
	}
	p.advance() // consume ':'

	if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
		return ColumnDef{}, &ParseError{Pos: p.cur().Pos, Msg: "expected column type"}
	}
	colType := p.advance().Literal

	col := ColumnDef{
		Name: colName,
		Type: colType,
	}

	// Parse optional column attributes: primary_key, not_null, unique
	for p.cur().Type == TokenKeyword {
		switch p.cur().Literal {
		case "primary_key":
			col.PrimaryKey = true
			p.advance()
		case "not_null":
			col.NotNull = true
			p.advance()
		case "unique":
			col.Unique = true
			p.advance()
		default:
			return col, nil
		}
	}

	return col, nil
}

func (p *Parser) parseCreateIndex(pos Pos) (*CreateIndexStmt, error) {
	if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected index name"}
	}
	indexName := p.advance().Literal

	if p.cur().Type != TokenKeyword || p.cur().Literal != "on" {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'on' after index name"}
	}
	p.advance() // consume 'on'

	tableName, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	if p.cur().Type != TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after table name"}
	}
	p.advance() // consume '['

	var cols []string
	for {
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		if p.cur().Type == TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '[' in index column list"}
		}

		colName, err := p.parseDottedIdentifier()
		if err != nil {
			return nil, err
		}
		cols = append(cols, colName)

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in index column list"}
	}

	return &CreateIndexStmt{
		Name:     indexName,
		Table:    tableName,
		Columns:  cols,
		Position: pos,
	}, nil
}

func (p *Parser) parseDrop() (Statement, error) {
	startPos := p.advance().Pos // consume 'drop'

	if p.cur().Type != TokenKeyword {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'table' or 'index' after 'drop'"}
	}

	entityTok := p.advance()
	switch entityTok.Literal {
	case "table":
		if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected table name after 'drop table'"}
		}
		tableName := p.advance().Literal
		return &DropTableStmt{Name: tableName, Position: startPos}, nil
	case "index":
		if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected index name after 'drop index'"}
		}
		indexName := p.advance().Literal
		return &DropIndexStmt{Name: indexName, Position: startPos}, nil
	case "type":
		if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected type name after 'drop type'"}
		}
		typeName := p.advance().Literal
		return &DropTypeStmt{Name: typeName, Position: startPos}, nil
	case "enum":
		if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected enum name after 'drop enum'"}
		}
		enumName := p.advance().Literal
		return &DropEnumStmt{Name: enumName, Position: startPos}, nil
	default:
		return nil, &ParseError{
			Pos: entityTok.Pos,
			Msg: fmt.Sprintf("expected entity type (table, index, type, enum) after 'drop', got %q", entityTok.Literal),
		}
	}
}
