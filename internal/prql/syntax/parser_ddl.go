package syntax

import (
	"fmt"
	"strconv"
	"strings"

	"ghala.dev/internal/prql/token"
)

// ParseDDL parses a DDL statement string into a Statement AST node.
func ParseDDL(input string) (Statement, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer releaseTokens(bufp)
	p := newParser(tokens, input)
	stmt, err := p.ParseDDL()
	if err != nil {
		return nil, err
	}
	p.skipStatementTerminators()
	if p.cur().Type != token.TokenEOF {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after DDL statement", p.cur().Literal),
		}
	}
	return stmt, nil
}

// ParseDDL parses a DDL statement starting with `create`, `drop`, or `alter`.
func (p *Parser) ParseDDL() (Statement, error) {
	p.skipStatementTerminators()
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

// parseAlter parses `alter table <name> (add|drop|rename|restart) ...`.
func (p *Parser) parseAlter() (Statement, error) {
	startPos := p.advance().Pos // consume 'alter'

	if !isUnquotedWord(p.cur(), "table") {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected 'table' after 'alter'",
		}
	}
	p.advance() // consume 'table'

	tableID, err := p.parseIdent("expected table name after 'alter table'")
	if err != nil {
		return nil, err
	}

	var stmt Statement
	switch {
	case isUnquotedWord(p.cur(), "drop"):
		p.advance() // consume 'drop'
		if !isUnquotedWord(p.cur(), "column") {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'column' after 'alter table <name> drop'",
			}
		}
		p.advance() // consume 'column'
		colID, err := p.parseIdent("expected a column name after 'alter table <name> drop column'")
		if err != nil {
			return nil, err
		}
		stmt = &AlterTableStmt{
			Table:       tableID.Name,
			TableQuoted: tableID.Quoted,
			Drop:        colID.Name,
			DropQuoted:  colID.Quoted,
			Position:    startPos,
		}
	case isUnquotedWord(p.cur(), "rename"):
		p.advance() // consume 'rename'
		// `rename to <new>` renames the table when an unquoted `to` follows;
		// otherwise an unquoted `column` is required for `rename column <c> to <new>`.
		if isUnquotedWord(p.cur(), "to") {
			p.advance() // consume 'to'
			newID, err := p.parseIdent("expected a new table name after 'rename to'")
			if err != nil {
				return nil, err
			}
			stmt = &AlterTableStmt{
				Table:       tableID.Name,
				TableQuoted: tableID.Quoted,
				Rename:      &RenameAction{To: newID.Name, ToQuoted: newID.Quoted},
				Position:    startPos,
			}
		} else {
			if !isUnquotedWord(p.cur(), "column") {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: "expected 'to' or 'column' after 'alter table <name> rename'",
				}
			}
			p.advance() // consume 'column'
			colID, err := p.parseIdent("expected a column name after 'rename column'")
			if err != nil {
				return nil, err
			}
			if !isUnquotedWord(p.cur(), "to") {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: "expected 'to' after the column name in 'rename column'",
				}
			}
			p.advance() // consume 'to'
			newID, err := p.parseIdent("expected a new column name after 'to'")
			if err != nil {
				return nil, err
			}
			stmt = &AlterTableStmt{
				Table:       tableID.Name,
				TableQuoted: tableID.Quoted,
				Rename: &RenameAction{
					Column:       colID.Name,
					ColumnQuoted: colID.Quoted,
					To:           newID.Name,
					ToQuoted:     newID.Quoted,
				},
				Position: startPos,
			}
		}
	case isUnquotedWord(p.cur(), "add"):
		p.advance() // consume 'add'
		col, err := p.parseColumnDef()
		if err != nil {
			return nil, err
		}
		stmt = &AlterTableStmt{
			Table:       tableID.Name,
			TableQuoted: tableID.Quoted,
			Add:         &col,
			Position:    startPos,
		}
	case isUnquotedWord(p.cur(), "restart"):
		p.advance() // consume 'restart'
		colID, err := p.parseIdent("expected a column name after 'alter table <name> restart'")
		if err != nil {
			return nil, err
		}
		if p.cur().Type != token.TokenAssign {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected '=' after column name in 'alter table <name> restart'",
			}
		}
		p.advance() // consume '='
		val, err := p.parseSignedInt64("restart")
		if err != nil {
			return nil, err
		}
		stmt = &AlterTableStmt{
			Table:       tableID.Name,
			TableQuoted: tableID.Quoted,
			Restart: &RestartAction{
				Column:       colID.Name,
				ColumnQuoted: colID.Quoted,
				Value:        val,
			},
			Position: startPos,
		}
	default:
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected 'add', 'drop', 'rename', or 'restart' after 'alter table <name>'",
		}
	}

	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after alter table", p.cur().Literal),
		}
	}
	return stmt, nil
}

func (p *Parser) parseCreate() (Statement, error) {
	startPos := p.advance().Pos // consume 'create'

	if !isIdentLike(p.cur()) || p.cur().Type == token.TokenQuotedIdent {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected entity type after 'create' (enum, type, table, view, index)",
		}
	}

	if isUnquotedWord(p.cur(), "or") {
		p.advance() // consume 'or'
		if !isUnquotedWord(p.cur(), "replace") {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'replace' after 'create or'",
			}
		}
		p.advance() // consume 'replace'
		if !isUnquotedWord(p.cur(), "view") {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'view' after 'create or replace'",
			}
		}
		p.advance() // consume 'view'
		return p.parseCreateView(startPos, true)
	}

	entityTok := p.advance()
	switch entityTok.Literal {
	case "enum":
		return p.parseCreateEnum(startPos)
	case "type":
		return p.parseCreateType(startPos)
	case "table":
		return p.parseCreateTable(startPos)
	case "view":
		return p.parseCreateView(startPos, false)
	case "index":
		return p.parseCreateIndex(startPos, false, false)
	case "text":
		if !isUnquotedWord(p.cur(), "index") {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'index' after 'text'",
			}
		}
		p.advance() // consume 'index'
		return p.parseCreateIndex(startPos, false, true)
	case "unique":
		if !isUnquotedWord(p.cur(), "index") {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'index' after 'unique'",
			}
		}
		p.advance() // consume 'index'
		return p.parseCreateIndex(startPos, true, false)
	default:
		return nil, &ParseError{
			Pos: entityTok.Pos,
			Msg: fmt.Sprintf("unknown entity type %q after 'create'", entityTok.Literal),
		}
	}
}

func (p *Parser) parseCreateEnum(pos token.Pos) (*CreateEnumStmt, error) {
	id, err := p.parseIdent("expected enum name")
	if err != nil {
		return nil, err
	}
	members, err := p.parseEnumBody()
	if err != nil {
		return nil, err
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after create enum", p.cur().Literal),
		}
	}
	return &CreateEnumStmt{
		Name:     id.Name,
		Quoted:   id.Quoted,
		Members:  members,
		Position: pos,
	}, nil
}

// parseEnumBody parses `{ member = value, … }`, the PRQL enum body.
func (p *Parser) parseEnumBody() ([]EnumMember, error) {
	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' to start an enum body"}
	}
	pos := p.advance().Pos // consume '{'

	var members []EnumMember
	for p.cur().Type != token.TokenRBrace {
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: pos, Msg: "unclosed '{' in enum definition"}
		}
		id, err := p.parseIdent("expected an enum member name")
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
		members = append(members, EnumMember{Name: id.Name, Quoted: id.Quoted, Value: value})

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
	if len(members) == 0 {
		return nil, &ParseError{Pos: pos, Msg: "enum requires at least one member"}
	}
	return members, nil
}

// parseEnumValue parses an explicit integer enum value.
func (p *Parser) parseEnumValue() (int64, error) {
	return p.parseSignedInt64("enum")
}

func (p *Parser) parseSignedInt64(kind string) (int64, error) {
	neg := false
	if p.cur().Type == token.TokenMinus {
		neg = true
		p.advance()
	}
	if p.cur().Type != token.TokenNumber {
		return 0, &ParseError{Pos: p.cur().Pos, Msg: fmt.Sprintf("expected an integer %s value", kind)}
	}
	tok := p.advance()
	raw := strings.ReplaceAll(tok.Literal, "_", "")
	if neg {
		raw = "-" + raw
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("invalid %s value %q", kind, tok.Literal)}
	}
	return n, nil
}

func (p *Parser) parseCreateType(pos token.Pos) (*CreateTypeStmt, error) {
	id, err := p.parseIdent("expected type name")
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenAssign {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected '=' after type name in 'create type'",
		}
	}
	p.advance() // consume '='
	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected '{' struct body after '=' in 'create type'",
		}
	}
	typ, err := p.parseTypeExpr()
	if err != nil {
		return nil, err
	}
	if tup, ok := typ.(*TupleType); ok {
		for _, f := range tup.Fields {
			if f.Name == "" {
				return nil, &ParseError{
					Pos: pos,
					Msg: "struct fields in 'create type' must be named (`field = type`)",
				}
			}
		}
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after create type", p.cur().Literal),
		}
	}
	return &CreateTypeStmt{
		Name:     id.Name,
		Quoted:   id.Quoted,
		Type:     typ,
		Position: pos,
	}, nil
}

func (p *Parser) parseCreateView(pos token.Pos, orReplace bool) (*CreateViewStmt, error) {
	ifNotExists := p.parseIfNotExists()
	if orReplace && ifNotExists {
		return nil, &ParseError{
			Pos: pos,
			Msg: "'or replace' and 'if not exists' are mutually exclusive in 'create view'",
		}
	}
	id, err := p.parseIdent("expected view name")
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenAssign {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '=' after view name"}
	}
	p.advance() // consume '='
	if p.cur().Type != token.TokenLParen {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '(' before view pipeline"}
	}
	openPos := p.advance().Pos // consume '('
	p.parenDepth++
	defer func() { p.parenDepth-- }()

	pipe, err := p.parsePipeline(token.TokenRParen, false)
	if err != nil {
		return nil, err
	}
	p.skipNewlines()
	if p.cur().Type != token.TokenRParen {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("expected ')' to close view pipeline (opening '(' at %s)", openPos),
		}
	}
	p.advance() // consume ')'

	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after create view", p.cur().Literal),
		}
	}
	return &CreateViewStmt{
		Name:        id.Name,
		Quoted:      id.Quoted,
		Query:       pipe,
		OrReplace:   orReplace,
		IfNotExists: ifNotExists,
		Position:    pos,
	}, nil
}

func (p *Parser) prevTokenLine() int32 {
	if p.pos <= 0 || p.pos-1 >= len(p.tokens) {
		return 0
	}
	return p.tokens[p.pos-1].Pos.Line
}

func (p *Parser) parseCreateTable(pos token.Pos) (Statement, error) {
	ifNotExists := p.parseIfNotExists()
	id, err := p.parseIdent("expected table name")
	if err != nil {
		return nil, err
	}

	// A CSV source names the table's data instead of a column list:
	// `create table t from_csv "<path>"` / `… from_text format:csv "<data>"`.
	if isUnquotedWord(p.cur(), "from_csv") || isUnquotedWord(p.cur(), "from_text") {
		return p.parseImportTable(pos, id, ifNotExists)
	}

	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected '{' or a CSV source (from_csv/from_text) after table name",
		}
	}
	p.advance() // consume '{'

	var (
		columns    []ColumnDef
		primaryKey []string
		pkSegs     [][]Ident
		hasTablePK bool
	)
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in table definition"}
		}

		if isUnquotedWord(p.cur(), "primary_key") &&
			p.peek().Type == token.TokenLBrace {
			if hasTablePK {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: "duplicate primary_key constraint in create table",
				}
			}
			segs, pk, err := p.parseTablePrimaryKey()
			if err != nil {
				return nil, err
			}
			primaryKey = pk
			pkSegs = segs
			hasTablePK = true
		} else {
			col, err := p.parseColumnDef()
			if err != nil {
				return nil, err
			}
			columns = append(columns, col)
		}

		lastLine := p.prevTokenLine()
		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Pos.Line > lastLine {
			continue
		}
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ',' or '}' in column definition list",
		}
	}

	if len(columns) == 0 {
		return nil, &ParseError{Pos: pos, Msg: "create table requires at least one column"}
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after create table", p.cur().Literal),
		}
	}

	return &CreateTableStmt{
		Name:               id.Name,
		Quoted:             id.Quoted,
		Columns:            columns,
		PrimaryKey:         primaryKey,
		PrimaryKeySegments: pkSegs,
		IfNotExists:        ifNotExists,
		Position:           pos,
	}, nil
}

// parseImportTable parses the CSV source of a `create table … from_csv` /
// `… from_text format:csv` statement, with the source keyword on the current
// token.
func (p *Parser) parseImportTable(
	pos token.Pos,
	id Ident,
	ifNotExists bool,
) (*ImportTableStmt, error) {
	source, err := p.ParseExpression(token.PrecPipe)
	if err != nil {
		return nil, err
	}
	call, ok := source.(*CallExpr)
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
	return &ImportTableStmt{
		Name:        id.Name,
		Quoted:      id.Quoted,
		Source:      call,
		IfNotExists: ifNotExists,
		Position:    pos,
	}, nil
}

// parseIfNotExists consumes an optional `if not exists` clause, reporting
// whether it was present. It backtracks when the three-token sequence does not
// match, so a name that merely starts with `if` is still parsed as a name.
func (p *Parser) parseIfNotExists() bool {
	if !isUnquotedWord(p.cur(), "if") {
		return false
	}
	save := p.pos
	p.advance() // consume 'if'
	if !isUnquotedWord(p.cur(), "not") {
		p.pos = save
		return false
	}
	p.advance() // consume 'not'
	if !isUnquotedWord(p.cur(), "exists") {
		p.pos = save
		return false
	}
	p.advance() // consume 'exists'
	return true
}

// parseIfExists consumes an optional `if exists` clause with backtracking.
func (p *Parser) parseIfExists() bool {
	if !isUnquotedWord(p.cur(), "if") {
		return false
	}
	save := p.pos
	p.advance() // consume 'if'
	if !isUnquotedWord(p.cur(), "exists") {
		p.pos = save
		return false
	}
	p.advance() // consume 'exists'
	return true
}

// parseTablePrimaryKey parses a table-level `primary_key { a, b }` constraint.
func (p *Parser) parseTablePrimaryKey() ([][]Ident, []string, error) {
	p.advance() // consume 'primary_key'

	if p.cur().Type != token.TokenLBrace {
		return nil, nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' after 'primary_key'"}
	}
	p.advance() // consume '{'

	var (
		cols []string
		segs [][]Ident
	)
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in primary_key"}
		}

		colSegs, colName, err := p.parseDottedIdent()
		if err != nil {
			return nil, nil, err
		}
		cols = append(cols, colName)
		segs = append(segs, colSegs)

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		return nil, nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ',' or '}' in primary_key column list",
		}
	}
	if len(cols) == 0 {
		return nil, nil, &ParseError{Pos: p.cur().Pos, Msg: "primary_key requires at least one column"}
	}
	return segs, cols, nil
}

func (p *Parser) parseColumnDef() (ColumnDef, error) {
	colID, err := p.parseIdent("expected column name")
	if err != nil {
		return ColumnDef{}, err
	}
	if p.cur().Type == token.TokenDot {
		return ColumnDef{}, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("dotted column name %q not allowed in table definition", colID.Name),
		}
	}

	if p.cur().Type != token.TokenAssign {
		return ColumnDef{}, &ParseError{Pos: p.cur().Pos, Msg: "expected '=' after column name"}
	}
	p.advance() // consume '='

	typ, err := p.parseTypeExpr()
	if err != nil {
		return ColumnDef{}, err
	}
	col := ColumnDef{Name: colID.Name, Quoted: colID.Quoted, Type: typ}

	// Parse optional column attributes: primary_key, not_null, unique,
	// autoincrement, default, references, check.
	var checkTexts []string
	maxChecks := p.maxASTDepth()
attrLoop:
	for isIdentLike(p.cur()) && p.cur().Type != token.TokenQuotedIdent {
		// Stop before the next newline-separated column or table primary_key.
		if p.peek().Type == token.TokenAssign ||
			(p.cur().Literal == "primary_key" && p.peek().Type == token.TokenLBrace) {
			break attrLoop
		}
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
			if col.Default != nil {
				return ColumnDef{}, &ParseError{
					Pos: p.cur().Pos,
					Msg: "duplicate default constraint on column " + col.Name,
				}
			}
			p.advance() // consume 'default'
			def, err := p.ParseExpression(token.PrecUnary)
			if err != nil {
				return ColumnDef{}, err
			}
			col.Default = def
		case "references":
			if col.References != nil {
				return ColumnDef{}, &ParseError{
					Pos: p.cur().Pos,
					Msg: "duplicate references constraint on column " + col.Name,
				}
			}
			p.advance() // consume 'references'
			ref, err := p.parseForeignKeyRef()
			if err != nil {
				return ColumnDef{}, err
			}
			col.References = ref
		case "check":
			if len(checkTexts) >= maxChecks {
				return ColumnDef{}, &ParseError{
					Pos: p.cur().Pos,
					Msg: fmt.Sprintf("too many check constraints on column %s (max %d)", col.Name, maxChecks),
				}
			}
			p.advance() // consume 'check'
			if p.cur().Type != token.TokenLParen {
				return ColumnDef{}, &ParseError{
					Pos: p.cur().Pos,
					Msg: "expected '(' after 'check'",
				}
			}
			openPos := p.cur().Pos
			expr, start, end, err := p.parseParenBody("expected ')' to close check constraint")
			if err != nil {
				return ColumnDef{}, err
			}

			text := ""
			if start >= 0 && start <= end && end <= len(p.source) {
				text = strings.TrimSpace(p.source[start:end])
			}
			if col.Check == nil {
				col.Check = expr
			} else {
				col.Check = &BinaryExpr{
					Left:     col.Check,
					Right:    expr,
					Op:       token.TokenAnd,
					Position: openPos,
				}
			}
			checkTexts = append(checkTexts, text)
		default:
			break attrLoop
		}
	}
	col.CheckText = joinCheckTexts(checkTexts)

	return col, nil
}

func joinCheckTexts(texts []string) string {
	switch len(texts) {
	case 0:
		return ""
	case 1:
		return texts[0]
	}
	var b strings.Builder
	for range len(texts) - 1 {
		b.WriteByte('(')
	}
	b.WriteString(texts[0])
	for _, t := range texts[1:] {
		b.WriteString(") && (")
		b.WriteString(t)
		b.WriteByte(')')
	}
	return b.String()
}

// parseForeignKeyRef parses `references <table>(<col>) [on delete <action>]`.
func (p *Parser) parseForeignKeyRef() (*ForeignKey, error) {
	tableSegs, table, err := p.parseDottedIdent()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenLParen {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '(' after the referenced table"}
	}
	p.advance() // consume '('
	colSegs, column, err := p.parseDottedIdent()
	if err != nil {
		return nil, err
	}
	if p.cur().Type != token.TokenRParen {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ')' after the referenced column"}
	}
	p.advance() // consume ')'

	fk := &ForeignKey{
		Table:          table,
		TableSegments:  tableSegs,
		Column:         column,
		ColumnSegments: colSegs,
	}
	if !isUnquotedWord(p.cur(), "on") {
		return fk, nil
	}
	p.advance() // consume 'on'
	if !isUnquotedWord(p.cur(), "delete") {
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

func (p *Parser) parseCreateIndex(pos token.Pos, unique, text bool) (*CreateIndexStmt, error) {
	ifNotExists := p.parseIfNotExists()

	var indexID Ident
	if isIdentLike(p.cur()) &&
		(!isUnquotedWord(p.cur(), "on") ||
			(isUnquotedWord(p.peek(), "on") &&
				p.peekN(2).Type != token.TokenLBrace &&
				p.peekN(2).Type != token.TokenDot)) {
		var err error
		indexID, err = p.parseIdent("expected index name")
		if err != nil {
			return nil, err
		}
	}

	if !isUnquotedWord(p.cur(), "on") {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'on' in 'create index'"}
	}
	p.advance() // consume 'on'

	tableSegs, tableName, err := p.parseDottedIdent()
	if err != nil {
		return nil, err
	}

	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' after table name"}
	}
	p.advance() // consume '{'

	var keys []IndexKey
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in index column list"}
		}

		if p.cur().Type == token.TokenLParen {
			if text {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: "text indexes only accept column identifiers, not expressions",
				}
			}
			expr, start, end, err := p.parseParenBody("expected ')' to close index expression")
			if err != nil {
				return nil, err
			}

			exprText := ""
			if start >= 0 && start <= end && end <= len(p.source) {
				exprText = strings.TrimSpace(p.source[start:end])
			}
			keys = append(keys, IndexKey{Expr: expr, ExprText: exprText})
		} else if text {
			colID, err := p.parseIdent("expected column name in text index")
			if err != nil {
				return nil, err
			}
			keys = append(keys, IndexKey{Column: colID.Name, Segments: []Ident{colID}})
		} else {
			colSegs, colName, err := p.parseDottedIdent()
			if err != nil {
				return nil, err
			}
			keys = append(keys, IndexKey{Column: colName, Segments: colSegs})
		}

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
	if len(keys) == 0 {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "index requires at least one key"}
	}

	var include []Ident
	if !text && isUnquotedWord(p.cur(), "include") {
		p.advance() // consume 'include'
		if p.cur().Type != token.TokenLBrace {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' after 'include'"}
		}
		p.advance() // consume '{'
		for {
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			if p.cur().Type == token.TokenEOF {
				return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in include list"}
			}
			colID, err := p.parseIdent("expected column name in include list")
			if err != nil {
				return nil, err
			}
			include = append(include, colID)
			if p.cur().Type == token.TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in include list"}
		}
		if len(include) == 0 {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "include requires at least one column"}
		}
	}

	tokenizer := ""
	if text && isUnquotedWord(p.cur(), "tokenizer") &&
		p.peek().Type == token.TokenColon {
		p.advance() // consume 'tokenizer'
		p.advance() // consume ':'
		if !isIdentLike(p.cur()) || p.cur().Type == token.TokenQuotedIdent {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'words' or 'trigram' after 'tokenizer:'",
			}
		}
		tokVal := p.advance().Literal
		if tokVal != "words" && tokVal != "trigram" {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("invalid tokenizer %q (want 'words' or 'trigram')", tokVal),
			}
		}
		tokenizer = tokVal
	}

	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after create index", p.cur().Literal),
		}
	}

	return &CreateIndexStmt{
		Name:          indexID.Name,
		NameQuoted:    indexID.Quoted,
		Table:         tableName,
		TableSegments: tableSegs,
		Keys:          keys,
		Include:       include,
		Unique:        unique,
		Text:          text,
		Tokenizer:     tokenizer,
		IfNotExists:   ifNotExists,
		Position:      pos,
	}, nil
}

func (p *Parser) parseDrop() (Statement, error) {
	startPos := p.advance().Pos // consume 'drop'

	if !isIdentLike(p.cur()) || p.cur().Type == token.TokenQuotedIdent {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected an entity type (table, view, index, type, enum) after 'drop'",
		}
	}

	entityTok := p.advance()
	ifExists := p.parseIfExists()
	var stmt Statement
	switch entityTok.Literal {
	case "table":
		id, err := p.parseIdent("expected table name after 'drop table'")
		if err != nil {
			return nil, err
		}
		stmt = &DropTableStmt{
			Name:     id.Name,
			Quoted:   id.Quoted,
			IfExists: ifExists,
			Position: startPos,
		}
	case "view":
		id, err := p.parseIdent("expected view name after 'drop view'")
		if err != nil {
			return nil, err
		}
		stmt = &DropViewStmt{
			Name:     id.Name,
			Quoted:   id.Quoted,
			IfExists: ifExists,
			Position: startPos,
		}
	case "index":
		id, err := p.parseIdent("expected index name after 'drop index'")
		if err != nil {
			return nil, err
		}
		stmt = &DropIndexStmt{
			Name:     id.Name,
			Quoted:   id.Quoted,
			IfExists: ifExists,
			Position: startPos,
		}
	case "type":
		id, err := p.parseIdent("expected type name after 'drop type'")
		if err != nil {
			return nil, err
		}
		stmt = &DropTypeStmt{
			Name:     id.Name,
			Quoted:   id.Quoted,
			IfExists: ifExists,
			Position: startPos,
		}
	case "enum":
		id, err := p.parseIdent("expected enum name after 'drop enum'")
		if err != nil {
			return nil, err
		}
		stmt = &DropEnumStmt{
			Name:     id.Name,
			Quoted:   id.Quoted,
			IfExists: ifExists,
			Position: startPos,
		}
	default:
		return nil, &ParseError{
			Pos: entityTok.Pos,
			Msg: fmt.Sprintf(
				"expected entity type (table, view, index, type, enum) after 'drop', got %q",
				entityTok.Literal,
			),
		}
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after drop %s", p.cur().Literal, entityTok.Literal),
		}
	}
	return stmt, nil
}
