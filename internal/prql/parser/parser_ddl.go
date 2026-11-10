package parser

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// ParseDDL parses a DDL statement string into a ast.Statement AST node.
func ParseDDL(input string) (ast.Statement, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer tokenBufPool.Put(bufp)
	p := newParser(tokens, input)
	return p.ParseDDL()
}

// ParseDDL parses a DDL statement starting with `create` or `drop`.
func (p *Parser) ParseDDL() (ast.Statement, error) {
	p.skipSeparators()
	if p.cur().Type == token.TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty DDL statement"}
	}

	tok := p.cur()
	if tok.Type != token.TokenKeyword {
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
	case "alter":
		return p.parseAlter()
	default:
		return nil, &ParseError{
			Pos: tok.Pos,
			Msg: fmt.Sprintf("expected 'create', 'drop', or 'alter', got %q", tok.Literal),
		}
	}
}

// parseAlter parses `alter table <name> add <col> = <type> [attrs]`.
func (p *Parser) parseAlter() (ast.Statement, error) {
	startPos := p.advance().Pos // consume 'alter'

	if !isIdentLike(p.cur()) || p.cur().Literal != "table" {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected 'table' after 'alter'",
		}
	}
	p.advance() // consume 'table'

	tableName, err := p.parseIdentName("expected table name after 'alter table'")
	if err != nil {
		return nil, err
	}

	if isIdentLike(p.cur()) && p.cur().Literal == "drop" {
		p.advance() // consume 'drop'
		if isIdentLike(p.cur()) && p.cur().Literal == "column" {
			p.advance() // consume the optional 'column'
		}
		name, err := p.parseIdentName("expected a column name after 'alter table <name> drop column'")
		if err != nil {
			return nil, err
		}
		return &ast.AlterTableStmt{Table: tableName, Drop: name, Position: startPos}, nil
	}

	if isIdentLike(p.cur()) && p.cur().Literal == "rename" {
		p.advance() // consume 'rename'
		// `rename to <new>` renames the table. A plain `to` (not a quoted
		// identifier) is the table-rename form; anything else names a column.
		if p.cur().Type == token.TokenIdentifier && p.cur().Literal == "to" {
			p.advance() // consume 'to'
			newName, err := p.parseIdentName("expected a new table name after 'rename to'")
			if err != nil {
				return nil, err
			}
			return &ast.AlterTableStmt{
				Table:    tableName,
				Rename:   &ast.RenameAction{To: newName},
				Position: startPos,
			}, nil
		}
		if isIdentLike(p.cur()) && p.cur().Literal == "column" {
			p.advance() // consume the optional 'column'
		}
		col, err := p.parseIdentName("expected a column name after 'rename column'")
		if err != nil {
			return nil, err
		}
		if p.cur().Type != token.TokenIdentifier || p.cur().Literal != "to" {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'to' after the column name in 'rename column'",
			}
		}
		p.advance() // consume 'to'
		newName, err := p.parseIdentName("expected a new column name after 'to'")
		if err != nil {
			return nil, err
		}
		return &ast.AlterTableStmt{
			Table:    tableName,
			Rename:   &ast.RenameAction{Column: col, To: newName},
			Position: startPos,
		}, nil
	}

	if !isIdentLike(p.cur()) || p.cur().Literal != "add" {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected 'add', 'drop', or 'rename' after 'alter table <name>'",
		}
	}
	p.advance() // consume 'add'

	col, err := p.parseColumnDef()
	if err != nil {
		return nil, err
	}
	return &ast.AlterTableStmt{Table: tableName, Add: &col, Position: startPos}, nil
}

func (p *Parser) parseCreate() (ast.Statement, error) {
	startPos := p.advance().Pos // consume 'create'

	if !isIdentLike(p.cur()) {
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
	case "text":
		if !isIdentLike(p.cur()) || p.cur().Literal != "index" {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'index' after 'text'",
			}
		}
		p.advance() // consume 'index'
		stmt, err := p.parseCreateIndex(startPos)
		if err != nil {
			return nil, err
		}
		stmt.Text = true
		return stmt, nil
	case "unique":
		if !isIdentLike(p.cur()) || p.cur().Literal != "index" {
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

func (p *Parser) parseCreateEnum(pos token.Pos) (*ast.CreateEnumStmt, error) {
	name, err := p.parseIdentName("expected enum name")
	if err != nil {
		return nil, err
	}
	members, err := p.parseEnumBody()
	if err != nil {
		return nil, err
	}
	return newEnumStmt(name, members, true, pos), nil
}

// parseEnumDecl parses a bare `enum Name { member = value, … }` declaration.
func (p *Parser) parseEnumDecl() (*ast.CreateEnumStmt, error) {
	pos := p.advance().Pos // consume 'enum'
	name, err := p.parseIdentName("expected enum name")
	if err != nil {
		return nil, err
	}
	members, err := p.parseEnumBody()
	if err != nil {
		return nil, err
	}
	return newEnumStmt(name, members, false, pos), nil
}

// parseEnumBody parses `{ member = value, … }`, the PRQL enum body.
func (p *Parser) parseEnumBody() ([]ast.EnumMember, error) {
	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' to start an enum body"}
	}
	pos := p.advance().Pos // consume '{'

	var members []ast.EnumMember
	for p.cur().Type != token.TokenRBrace {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '{' in enum definition"}
		}
		name, err := p.parseIdentName("expected an enum member name")
		if err != nil {
			return nil, err
		}
		if p.cur().Type != token.TokenAssign {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '=' after enum member name"}
		}
		p.advance() // consume '='
		value, err := p.parseEnumValue()
		if err != nil {
			return nil, err
		}
		members = append(members, ast.EnumMember{Name: name, Value: value})

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type != token.TokenRBrace {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected ',' or '}' in enum member list",
			}
		}
	}
	p.advance() // consume '}'
	return members, nil
}

// parseEnumValue parses an explicit integer enum value.
func (p *Parser) parseEnumValue() (int64, error) {
	neg := false
	if p.cur().Type == token.TokenMinus {
		neg = true
		p.advance()
	}
	if p.cur().Type != token.TokenNumber {
		return 0, &ParseError{Pos: p.cur().Pos, Msg: "expected an integer enum value"}
	}
	tok := p.advance()
	n, err := strconv.ParseInt(strings.ReplaceAll(tok.Literal, "_", ""), 10, 64)
	if err != nil {
		return 0, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("invalid enum value %q", tok.Literal)}
	}
	if neg {
		n = -n
	}
	return n, nil
}

// newEnumStmt builds an enum declaration from its parsed members.
func newEnumStmt(
	name string,
	members []ast.EnumMember,
	create bool,
	pos token.Pos,
) *ast.CreateEnumStmt {
	return &ast.CreateEnumStmt{Name: name, Members: members, Create: create, Position: pos}
}

func (p *Parser) parseCreateType(pos token.Pos) (*ast.CreateTypeStmt, error) {
	name, err := p.parseIdentName("expected type name")
	if err != nil {
		return nil, err
	}
	typ, err := p.parseTypeExpr()
	if err != nil {
		return nil, err
	}
	return newTypeStmt(name, typ, true, pos), nil
}

// parseTypeDecl parses a bare `type Name = <type>` declaration.
func (p *Parser) parseTypeDecl() (*ast.CreateTypeStmt, error) {
	pos := p.advance().Pos // consume 'type'
	name, err := p.parseIdentName("expected type name")
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenAssign {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '=' in type declaration"}
	}
	p.advance() // consume '='
	typ, err := p.parseTypeExpr()
	if err != nil {
		return nil, err
	}
	return newTypeStmt(name, typ, false, pos), nil
}

// newTypeStmt builds a type declaration from its parsed body.
func newTypeStmt(name string, typ ast.TypeExpr, create bool, pos token.Pos) *ast.CreateTypeStmt {
	return &ast.CreateTypeStmt{Name: name, Type: typ, Create: create, Position: pos}
}

func (p *Parser) parseCreateTable(pos token.Pos) (ast.Statement, error) {
	ifNotExists := p.parseIfNotExists()
	name, err := p.parseIdentName("expected table name")
	if err != nil {
		return nil, err
	}

	// A CSV source names the table's data instead of a column list:
	// `create table t from_csv "<path>"` / `… from_text format:csv "<data>"`.
	if isIdentLike(p.cur()) && (p.cur().Literal == "from_csv" || p.cur().Literal == "from_text") {
		return p.parseImportTable(pos, name, ifNotExists)
	}

	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected '{' or a CSV source (from_csv/from_text) after table name",
		}
	}
	p.advance() // consume '{'

	var columns []ast.ColumnDef
	var primaryKey []string
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in table definition"}
		}

		if isIdentLike(p.cur()) && p.cur().Literal == "primary" &&
			isIdentLike(p.peek()) && p.peek().Literal == "key" {
			pk, err := p.parseTablePrimaryKey()
			if err != nil {
				return nil, err
			}
			primaryKey = pk
		} else {
			col, err := p.parseColumnDef()
			if err != nil {
				return nil, err
			}
			columns = append(columns, col)
		}

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ',' or '}' in column definition list",
		}
	}

	return &ast.CreateTableStmt{
		Name:        name,
		Columns:     columns,
		PrimaryKey:  primaryKey,
		IfNotExists: ifNotExists,
		Position:    pos,
	}, nil
}

// parseImportTable parses the CSV source of a `create table … from_csv` /
// `… from_text format:csv` statement, with the source keyword on the current
// token. The source is parsed as the same call expression the front-end
// validates, so the argument grammar (a positional string plus `format:`,
// `sep:`, and `header:`) is shared with that validation.
func (p *Parser) parseImportTable(
	pos token.Pos,
	name string,
	ifNotExists bool,
) (*ast.ImportTableStmt, error) {
	source, err := p.ParseExpression(precPipe)
	if err != nil {
		return nil, err
	}
	call, ok := source.(*ast.CallExpr)
	if !ok {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected a CSV source: from_csv \"<path>\" or from_text format:csv \"<data>\"",
		}
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after the CSV source", p.cur().Literal),
		}
	}
	return &ast.ImportTableStmt{
		Name:        name,
		Source:      call,
		IfNotExists: ifNotExists,
		Position:    pos,
	}, nil
}

// parseIfNotExists consumes an optional `if not exists` clause, reporting
// whether it was present. It backtracks when the three-token sequence does not
// match, so a name that merely starts with `if` is still parsed as a name.
func (p *Parser) parseIfNotExists() bool {
	if !isIdentLike(p.cur()) || p.cur().Literal != "if" {
		return false
	}
	save := p.pos
	p.advance() // consume 'if'
	if !isIdentLike(p.cur()) || p.cur().Literal != "not" {
		p.pos = save
		return false
	}
	p.advance() // consume 'not'
	if !isIdentLike(p.cur()) || p.cur().Literal != "exists" {
		p.pos = save
		return false
	}
	p.advance() // consume 'exists'
	return true
}

// parseTablePrimaryKey parses a table-level `primary key { a, b }` constraint.
func (p *Parser) parseTablePrimaryKey() ([]string, error) {
	p.advance() // consume 'primary'
	p.advance() // consume 'key'

	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' after 'primary key'"}
	}
	p.advance() // consume '{'

	var cols []string
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in primary key"}
		}

		colName, err := p.parseDottedIdentifier()
		if err != nil {
			return nil, err
		}
		cols = append(cols, colName)

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ',' or '}' in primary key column list",
		}
	}
	if len(cols) == 0 {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "primary key requires at least one column"}
	}
	return cols, nil
}

func (p *Parser) parseColumnDef() (ast.ColumnDef, error) {
	colName, err := p.parseDottedIdentifier()
	if err != nil {
		return ast.ColumnDef{}, err
	}
	if strings.Contains(colName, ".") {
		return ast.ColumnDef{}, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("dotted column name %q not allowed in table definition", colName),
		}
	}

	if p.cur().Type != token.TokenAssign {
		return ast.ColumnDef{}, &ParseError{Pos: p.cur().Pos, Msg: "expected '=' after column name"}
	}
	p.advance() // consume '='

	typ, err := p.parseTypeExpr()
	if err != nil {
		return ast.ColumnDef{}, err
	}
	col := ast.ColumnDef{Name: colName, Type: typ}

	// Parse optional column attributes: primary_key, not_null, unique,
	// autoincrement, default.
	for isIdentLike(p.cur()) {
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
		case "autoincrement":
			col.AutoIncrement = true
			p.advance()
		case "default":
			p.advance() // consume 'default'
			// Parse at function-application precedence so the expression stops
			// before the next attribute or the column separator.
			def, err := p.ParseExpression(precFuncApply)
			if err != nil {
				return ast.ColumnDef{}, err
			}
			col.Default = def
		case "references":
			p.advance() // consume 'references'
			ref, err := p.parseForeignKeyRef()
			if err != nil {
				return ast.ColumnDef{}, err
			}
			col.References = ref
		case "check":
			p.advance() // consume 'check'
			pos := p.cur().Pos
			start := int(pos.Offset)
			// Parse at function-application precedence so the predicate stops
			// before the next attribute (an identifier) or the column separator.
			expr, err := p.ParseExpression(precFuncApply)
			if err != nil {
				return ast.ColumnDef{}, err
			}
			end := len(p.source)
			if p.cur().Type != token.TokenEOF {
				end = int(p.cur().Pos.Offset)
			}
			text := ""
			if start >= 0 && start <= end && end <= len(p.source) {
				text = strings.TrimSpace(p.source[start:end])
			}
			if col.Check == nil {
				col.Check = expr
				col.CheckText = text
			} else {
				// Multiple checks on one column are ANDed, matching SQL's
				// semantics: the row must satisfy every predicate. Parenthesize
				// each side so a top-level `||` keeps its meaning.
				col.Check = &ast.BinaryExpr{
					Left:     col.Check,
					Right:    expr,
					Op:       token.TokenAnd,
					Position: pos,
				}
				col.CheckText = "(" + col.CheckText + ") && (" + text + ")"
			}
		default:
			return col, nil
		}
	}

	return col, nil
}

// parseForeignKeyRef parses `references <table>(<col>) [on delete <action>]`.
func (p *Parser) parseForeignKeyRef() (*ast.ForeignKey, error) {
	table, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenLParen {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '(' after the referenced table"}
	}
	p.advance() // consume '('
	column, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenRParen {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ')' after the referenced column"}
	}
	p.advance() // consume ')'

	fk := &ast.ForeignKey{Table: table, Column: column}
	if !isIdentLike(p.cur()) || p.cur().Literal != "on" {
		return fk, nil
	}
	p.advance() // consume 'on'
	if !isIdentLike(p.cur()) || p.cur().Literal != "delete" {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'delete' after 'on'"}
	}
	p.advance() // consume 'delete'
	action, err := p.parseIdentName("expected a delete action (cascade, restrict, set null, no action)")
	if err != nil {
		return nil, err
	}
	action = strings.ToLower(action)
	// `set null` and `no action` are two words.
	if action == "set" || action == "no" {
		word, err := p.parseIdentName("expected the second word of the delete action")
		if err != nil {
			return nil, err
		}
		action += " " + strings.ToLower(word)
	}
	switch action {
	case "cascade", "restrict", "set null", "no action":
		fk.OnDelete = action
		return fk, nil
	default:
		return nil, &ParseError{Pos: p.cur().Pos, Msg: fmt.Sprintf("unknown delete action %q", action)}
	}
}

func (p *Parser) parseCreateIndex(pos token.Pos) (*ast.CreateIndexStmt, error) {
	ifNotExists := p.parseIfNotExists()
	indexName, err := p.parseIdentName("expected index name")
	if err != nil {
		return nil, err
	}

	if !isIdentLike(p.cur()) || p.cur().Literal != "on" {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'on' after index name"}
	}
	p.advance() // consume 'on'

	tableName, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' after table name"}
	}
	p.advance() // consume '{'

	var cols []string
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in index column list"}
		}

		colName, err := p.parseDottedIdentifier()
		if err != nil {
			return nil, err
		}
		cols = append(cols, colName)

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in index column list"}
	}

	return &ast.CreateIndexStmt{
		Name:        indexName,
		Table:       tableName,
		Columns:     cols,
		IfNotExists: ifNotExists,
		Position:    pos,
	}, nil
}

func (p *Parser) parseDrop() (ast.Statement, error) {
	startPos := p.advance().Pos // consume 'drop'

	if !isIdentLike(p.cur()) {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected an entity type (table, index, type, enum) after 'drop'",
		}
	}

	entityTok := p.advance()
	switch entityTok.Literal {
	case "table":
		if p.cur().Type != token.TokenIdentifier && p.cur().Type != token.TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected table name after 'drop table'"}
		}
		tableName := p.advance().Literal
		return &ast.DropTableStmt{Name: tableName, Position: startPos}, nil
	case "index":
		if p.cur().Type != token.TokenIdentifier && p.cur().Type != token.TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected index name after 'drop index'"}
		}
		indexName := p.advance().Literal
		return &ast.DropIndexStmt{Name: indexName, Position: startPos}, nil
	case "type":
		if p.cur().Type != token.TokenIdentifier && p.cur().Type != token.TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected type name after 'drop type'"}
		}
		typeName := p.advance().Literal
		return &ast.DropTypeStmt{Name: typeName, Position: startPos}, nil
	case "enum":
		if p.cur().Type != token.TokenIdentifier && p.cur().Type != token.TokenKeyword {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected enum name after 'drop enum'"}
		}
		enumName := p.advance().Literal
		return &ast.DropEnumStmt{Name: enumName, Position: startPos}, nil
	default:
		return nil, &ParseError{
			Pos: entityTok.Pos,
			Msg: fmt.Sprintf(
				"expected entity type (table, index, type, enum) after 'drop', got %q",
				entityTok.Literal,
			),
		}
	}
}
