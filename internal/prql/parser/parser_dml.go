package parser

import (
	"fmt"
	"strings"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

// ParseDML parses an insert, update, or delete statement string.
func ParseDML(input string) (ast.Statement, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer releaseTokens(bufp)
	p := newParser(tokens, input)
	stmt, err := p.ParseDML()
	if err != nil {
		return nil, err
	}
	p.skipStatementTerminators()
	if p.cur().Type != token.TokenEOF {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after DML statement", p.cur().Literal),
		}
	}
	return stmt, nil
}

// ParseStatement is the top-level parser for any PRQL statement (Pipeline, DDL, DML).
func ParseStatement(input string) (ast.Statement, error) {
	return ParseStatementWithLimit(input, 0)
}

// ParseStatementWithLimit parses a single PRQL statement using a custom input
// byte limit (values <= 0 use the default MaxQueryBytes).
func ParseStatementWithLimit(input string, maxBytes int) (ast.Statement, error) {
	tokens, bufp, err := acquireTokensWithLimit(input, maxBytes)
	if err != nil {
		return nil, err
	}
	defer releaseTokens(bufp)
	p := newParser(tokens, input)
	stmt, err := p.ParseStatement()
	if err != nil {
		return nil, err
	}
	p.skipStatementTerminators()
	if p.cur().Type != token.TokenEOF {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after statement", p.cur().Literal),
		}
	}
	return stmt, nil
}

// ParseStatements parses one or more PRQL statements from the input string
// enforcing the default MaxQueryBytes limit.
func ParseStatements(input string) ([]ast.Statement, error) {
	return ParseStatementsWithLimit(input, 0)
}

// ParseStatementsWithLimit parses one or more PRQL statements enforcing maxBytes
// instead of the default MaxQueryBytes limit (values <= 0 use MaxQueryBytes).
func ParseStatementsWithLimit(input string, maxBytes int) ([]ast.Statement, error) {
	tokens, bufp, err := acquireTokensWithLimit(input, maxBytes)
	if err != nil {
		return nil, err
	}
	defer releaseTokens(bufp)
	p := newParser(tokens, input)
	var (
		stmts          []ast.Statement
		pendingExplain bool
		pendingAnalyze bool
		explainPos     token.Pos
	)
	for {
		p.skipSeparators()
		if len(stmts) == 0 && !pendingExplain &&
			p.cur().Type == token.TokenIdentifier && p.cur().Literal == "prql" {
			saved := p.pos
			p.skipPrqlHeader()
			p.skipSeparators()
			if p.cur().Type == token.TokenEOF {
				p.pos = saved
			}
		}
		if p.cur().Type == token.TokenEOF {
			break
		}
		if !pendingExplain && p.explainPrefixedDecl() {
			explainPos = p.advance().Pos // consume 'explain'
			pendingExplain = true
			pendingAnalyze = false
			if p.cur().Type == token.TokenIdentifier && p.cur().Literal == "analyze" {
				p.advance()
				pendingAnalyze = true
			}
			continue
		}
		stmt, err := p.ParseStatement()
		if err != nil {
			return nil, err
		}
		if pendingExplain {
			switch s := stmt.(type) {
			case *ast.LetStmt:
			case *ast.PipelineStmt:
				s.Explain = true
				s.Analyze = pendingAnalyze
				pendingExplain = false
			default:
				return nil, &ParseError{Pos: explainPos, Msg: "explain requires a query pipeline"}
			}
		}
		stmts = append(stmts, stmt)
	}
	if pendingExplain {
		return nil, &ParseError{Pos: explainPos, Msg: "expected pipeline after explain"}
	}
	return stmts, nil
}

// explainPrefixedDecl reports whether the parser sits on `explain [analyze]`
// immediately followed by a `let` declaration.
func (p *Parser) explainPrefixedDecl() bool {
	if p.cur().Type != token.TokenKeyword || p.cur().Literal != "explain" {
		return false
	}
	next := p.peek()
	if next.Type == token.TokenIdentifier && next.Literal == "analyze" {
		if p.pos+2 < len(p.tokens) {
			next = p.tokens[p.pos+2]
		} else {
			next = token.Token{Type: token.TokenEOF}
		}
	}
	return next.Type == token.TokenKeyword && next.Literal == "let"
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
	if tok.Type == token.TokenKeyword {
		switch tok.Literal {
		case "create", "drop", "alter":
			return p.ParseDDL()
		case "explain":
			return p.parseExplainStatement()
		case "insert":
			return p.parseInsert()
		case "let":
			return p.parseLet()
		case "type", "enum":
			return nil, &ParseError{
				Pos: tok.Pos,
				Msg: fmt.Sprintf(
					"bare %q declaration is not supported in PRQL v1.0; use 'create %s'",
					tok.Literal,
					tok.Literal,
				),
			}
		case "case", "func":
			// Expression keywords: a bare `case`/`func` is a pipeline expression.
			return p.parseFromStatement()
		case "checkpoint":
			return p.parseCheckpoint()
		case "backup":
			return p.parseBackup()
		case "vacuum":
			return p.parseVacuum()
		case "begin":
			return p.parseBegin()
		case "commit":
			return p.parseCommit()
		case "rollback":
			return p.parseRollback()
		case "savepoint":
			return p.parseSavepoint()
		case "release":
			return p.parseRelease()
		default:
			return nil, &ParseError{
				Pos: tok.Pos,
				Msg: fmt.Sprintf("unrecognized statement keyword %q", tok.Literal),
			}
		}
	}

	if tok.Type == token.TokenIdentifier {
		switch tok.Literal {
		case "module", "import", "internal", "flush", "into":
			return nil, &ParseError{
				Pos: tok.Pos,
				Msg: fmt.Sprintf("%q is not supported in PRQL v1.0", tok.Literal),
			}
		}
	}

	// Anything else is a pipeline: a query, or a pipeline-driven DML statement.
	return p.parseFromStatement()
}

// ParseDML parses an insert, update, or delete statement.
func (p *Parser) ParseDML() (ast.Statement, error) {
	p.resetParams()
	p.skipSeparators()
	p.skipPrqlHeader()
	p.skipSeparators()
	if p.cur().Type == token.TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty DML statement"}
	}

	tok := p.cur()
	if tok.Type == token.TokenKeyword && tok.Literal == "insert" {
		return p.parseInsert()
	}
	if tok.Type == token.TokenIdentifier && tok.Literal == "from" {
		return p.parseFromStatement()
	}
	return nil, &ParseError{
		Pos: tok.Pos,
		Msg: fmt.Sprintf("expected 'insert' or 'from' for DML, got %q", tok.Literal),
	}
}

// parseInsert parses `insert Table [ { col = val, … }, … ]`. The bracketed list
// is a PRQL relation literal — an array of row tuples, the same shape `from`
// accepts — so the rows are written exactly as they would be in `from [ … ]`.
func (p *Parser) parseInsert() (*ast.InsertStmt, error) {
	startPos := p.advance().Pos // consume 'insert'

	tableSegs, table, err := p.parseDottedIdent()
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

	conflict, err := p.parseConflictClause()
	if err != nil {
		return nil, err
	}

	returning, err := p.parsePipedReturningClause()
	if err != nil {
		return nil, err
	}
	if err := p.expectDMLStatementEnd("insert"); err != nil {
		return nil, err
	}

	return &ast.InsertStmt{
		Table:         table,
		TableSegments: tableSegs,
		Rows:          rows,
		Conflict:      conflict,
		Returning:     returning,
		Position:      startPos,
	}, nil
}

// parseConflictClause parses an optional `on conflict [<target>] do nothing` or
// `on conflict [<target>] do update { … } [filter <expr>]` clause.
func (p *Parser) parseConflictClause() (*ast.ConflictClause, error) {
	if !isUnquotedWord(p.cur(), "on") {
		return nil, nil
	}
	pos := p.advance().Pos // consume 'on'

	if !isUnquotedWord(p.cur(), "conflict") {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'conflict' after 'on'"}
	}
	p.advance() // consume 'conflict'

	var (
		target  string
		targets [][]ast.Ident
	)
	if p.cur().Type == token.TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			if p.cur().Type == token.TokenEOF {
				return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in on conflict target"}
			}
			segs, name, err := p.parseDottedIdent()
			if err != nil {
				return nil, err
			}
			targets = append(targets, segs)
			if len(targets) == 1 {
				target = name
			} else {
				target = ""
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
				Msg: "expected ',' or '}' in on conflict target",
			}
		}
		if len(targets) == 0 {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "on conflict target list requires at least one column",
			}
		}
	} else if isIdentLike(p.cur()) && !isUnquotedWord(p.cur(), "do") {
		segs, name, err := p.parseDottedIdent()
		if err != nil {
			return nil, err
		}
		target = name
		targets = [][]ast.Ident{segs}
	}

	if !isUnquotedWord(p.cur(), "do") {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'do' in on conflict clause"}
	}
	p.advance() // consume 'do'

	if !isIdentLike(p.cur()) || p.cur().Type == token.TokenQuotedIdent {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'nothing' or 'update' after 'do'"}
	}
	switch action := p.cur().Literal; action {
	case "nothing":
		p.advance() // consume 'nothing'
		return &ast.ConflictClause{
			Target:   target,
			Targets:  targets,
			Action:   "nothing",
			Position: pos,
		}, nil
	case "update":
		p.advance() // consume 'update'
		assignments, err := p.parseUpdateAssignments()
		if err != nil {
			return nil, err
		}
		var filterExpr ast.Expr
		if isUnquotedWord(p.cur(), "where") {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected 'filter' (not SQL 'where') in on conflict do update",
			}
		}
		if isUnquotedWord(p.cur(), "filter") {
			p.advance() // consume 'filter'
			filterExpr, err = p.ParseExpression(precPipe)
			if err != nil {
				return nil, err
			}
		}
		return &ast.ConflictClause{
			Target:      target,
			Targets:     targets,
			Action:      "update",
			Assignments: assignments,
			Filter:      filterExpr,
			Position:    pos,
		}, nil
	default:
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("expected 'nothing' or 'update' after 'do', got %q", action),
		}
	}
}

// parsePipedReturningClause parses an optional `| returning { … }` clause
// after a DML statement, peeking across line breaks (never `;`) so multi-line
// DML pipelines attach cleanly. Legacy unpiped `returning` is rejected by the
// caller's trailing-token check.
func (p *Parser) parsePipedReturningClause() ([]ast.Assignment, error) {
	idx := p.pos
	for idx < len(p.tokens) && p.tokens[idx].Type == token.TokenNewline {
		idx++
	}
	if idx >= len(p.tokens) || p.tokens[idx].Type != token.TokenPipe {
		return nil, nil
	}
	p.pos = idx
	p.advance() // consume '|'
	p.skipNewlines()
	if !isUnquotedWord(p.cur(), "returning") {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'returning' after '|'"}
	}
	p.advance() // consume 'returning'

	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' after 'returning'"}
	}
	expr, err := p.parseTupleLiteral()
	if err != nil {
		return nil, err
	}
	tup, ok := expr.(*ast.TupleExpr)
	if !ok {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected a tuple after 'returning'"}
	}
	if len(tup.Fields) == 0 {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "returning requires at least one column"}
	}
	out := make([]ast.Assignment, len(tup.Fields))
	for i, f := range tup.Fields {
		out[i] = ast.Assignment(f)
	}
	return out, nil
}

func (p *Parser) parseRowValue() (ast.RowValue, error) {
	if p.cur().Type != token.TokenLBrace {
		return ast.RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' to start row value"}
	}
	p.advance() // consume '{'

	fields := make(map[string]ast.Expr)
	var ordered []ast.Assignment
	for {
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		if p.cur().Type == token.TokenEOF {
			return ast.RowValue{}, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '{' in row value"}
		}

		segs, fieldName, err := p.parseDottedIdent()
		if err != nil {
			return ast.RowValue{}, err
		}

		if p.cur().Type != token.TokenAssign {
			return ast.RowValue{}, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected '=' after field name",
			}
		}
		p.advance() // consume '='

		val, err := p.ParseExpression(precPipe)
		if err != nil {
			return ast.RowValue{}, err
		}
		fields[fieldName] = val
		ordered = append(ordered, ast.Assignment{
			Name:       fieldName,
			NameQuoted: len(segs) == 1 && segs[0].Quoted,
			Segments:   segs,
			Value:      val,
		})

		if p.cur().Type == token.TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == token.TokenRBrace {
			p.advance()
			break
		}
		return ast.RowValue{}, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ',' or '}' in row value",
		}
	}

	return ast.RowValue{Fields: fields, OrderedFields: ordered}, nil
}

// parseExplainStatement parses `explain [analyze] <pipeline>`.
func (p *Parser) parseExplainStatement() (ast.Statement, error) {
	explainPos := p.advance().Pos // consume 'explain'
	analyze := false
	if p.cur().Type == token.TokenIdentifier && p.cur().Literal == "analyze" {
		p.advance()
		analyze = true
	}
	stmt, err := p.parseFromStatement()
	if err != nil {
		return nil, err
	}
	ps, ok := stmt.(*ast.PipelineStmt)
	if !ok {
		return nil, &ParseError{Pos: explainPos, Msg: "explain requires a query pipeline"}
	}
	ps.Explain = true
	ps.Analyze = analyze
	return ps, nil
}

func (p *Parser) parseFromStatement() (ast.Statement, error) {
	pipe, err := p.parsePipeline(token.TokenEOF, true)
	if err != nil {
		return nil, err
	}

	if p.cur().Type == token.TokenKeyword && p.cur().Literal == "update" {
		updatePos := p.advance().Pos // consume 'update'
		assignments, err := p.parseUpdateAssignments()
		if err != nil {
			return nil, err
		}
		returning, err := p.parsePipedReturningClause()
		if err != nil {
			return nil, err
		}
		if err := p.expectDMLStatementEnd("update"); err != nil {
			return nil, err
		}
		return &ast.UpdateStmt{
			Source:      *pipe,
			Assignments: assignments,
			Returning:   returning,
			Position:    updatePos,
		}, nil
	}

	if p.cur().Type == token.TokenKeyword && p.cur().Literal == "delete" {
		deletePos := p.advance().Pos // consume 'delete'
		returning, err := p.parsePipedReturningClause()
		if err != nil {
			return nil, err
		}
		if err := p.expectDMLStatementEnd("delete"); err != nil {
			return nil, err
		}
		return &ast.DeleteStmt{
			Source:    *pipe,
			Returning: returning,
			Position:  deletePos,
		}, nil
	}

	// `from source | … | insert target` inserts the pipeline's rows into target.
	if p.cur().Type == token.TokenKeyword && p.cur().Literal == "insert" {
		insertPos := p.advance().Pos // consume 'insert'
		tableSegs, table, err := p.parseDottedIdent()
		if err != nil {
			return nil, err
		}
		conflict, err := p.parseConflictClause()
		if err != nil {
			return nil, err
		}
		returning, err := p.parsePipedReturningClause()
		if err != nil {
			return nil, err
		}
		if err := p.expectDMLStatementEnd("insert"); err != nil {
			return nil, err
		}
		return &ast.InsertStmt{
			Table:         table,
			TableSegments: tableSegs,
			Source:        pipe,
			Conflict:      conflict,
			Returning:     returning,
			Position:      insertPos,
		}, nil
	}

	return pipe, nil
}

func (p *Parser) expectDMLStatementEnd(kind string) error {
	if p.atStatementEnd() {
		return nil
	}
	tok := p.cur()
	if tok.Type == token.TokenIdentifier || tok.Type == token.TokenKeyword {
		switch {
		case strings.EqualFold(tok.Literal, "returning"):
			return &ParseError{
				Pos: tok.Pos,
				Msg: "expected '| returning { ... }' (with pipe '|') after " + kind,
			}
		case strings.EqualFold(tok.Literal, "where"):
			return &ParseError{
				Pos: tok.Pos,
				Msg: fmt.Sprintf("unexpected SQL 'where' after %s (place '| filter <expr>' before %s)", kind, kind),
			}
		}
	}
	return &ParseError{
		Pos: tok.Pos,
		Msg: fmt.Sprintf("unexpected token %q after %s", tok.Literal, kind),
	}
}

func (p *Parser) parseUpdateAssignments() ([]ast.Assignment, error) {
	if p.cur().Type != token.TokenLBrace {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '{' before update assignments"}
	}
	p.advance() // consume '{'

	var assignments []ast.Assignment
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
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ',' or '}' in update assignments",
		}
	}

	if len(assignments) == 0 {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "update requires at least one assignment"}
	}

	return assignments, nil
}

func (p *Parser) parseUpdateAssignment() (ast.Assignment, error) {
	segs, name, err := p.parseDottedIdent()
	if err != nil {
		return ast.Assignment{}, err
	}

	if p.cur().Type != token.TokenAssign {
		return ast.Assignment{}, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected '=' after field name in update",
		}
	}
	p.advance() // consume '='

	val, err := p.ParseExpression(precPipe)
	if err != nil {
		return ast.Assignment{}, err
	}

	return ast.Assignment{
		Name:       name,
		NameQuoted: len(segs) == 1 && segs[0].Quoted,
		Segments:   segs,
		Value:      val,
	}, nil
}

func (p *Parser) parseCheckpoint() (*ast.CheckpointStmt, error) {
	pos := p.advance().Pos // consume 'checkpoint'
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after checkpoint", p.cur().Literal),
		}
	}
	return &ast.CheckpointStmt{Position: pos}, nil
}

// parseBackup parses `backup to "<path>"` or `backup to $param`.
func (p *Parser) parseBackup() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'backup'
	if !isUnquotedWord(p.cur(), "to") {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'to' after 'backup'"}
	}
	p.advance() // consume 'to'
	var stmt ast.Statement
	switch p.cur().Type {
	case token.TokenString:
		path := p.advance().Literal
		if path == "" {
			return nil, &ParseError{Pos: pos, Msg: "backup path must not be empty"}
		}
		stmt = &ast.BackupStmt{Path: path, Position: pos}
	case token.TokenParam:
		tok := p.advance()
		idx, err := p.paramIndex(tok.Literal)
		if err != nil {
			return nil, &ParseError{Pos: tok.Pos, Msg: err.Error()}
		}
		stmt = &ast.BackupStmt{ParamIndex: idx, ParamName: tok.Literal, Position: pos}
	default:
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected a string path or parameter after 'backup to'",
		}
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after backup", p.cur().Literal),
		}
	}
	return stmt, nil
}

func (p *Parser) parseVacuum() (*ast.VacuumStmt, error) {
	pos := p.advance().Pos // consume 'vacuum'
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after vacuum", p.cur().Literal),
		}
	}
	return &ast.VacuumStmt{Position: pos}, nil
}

func (p *Parser) parseBegin() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'begin'
	readOnly := false
	if isUnquotedWord(p.cur(), "read") {
		p.advance() // consume 'read'
		if !isUnquotedWord(p.cur(), "only") {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'only' after 'begin read'"}
		}
		p.advance() // consume 'only'
		readOnly = true
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after begin", p.cur().Literal),
		}
	}
	return &ast.BeginStmt{ReadOnly: readOnly, Position: pos}, nil
}

func (p *Parser) parseCommit() (*ast.CommitStmt, error) {
	pos := p.advance().Pos // consume 'commit'
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after commit", p.cur().Literal),
		}
	}
	return &ast.CommitStmt{Position: pos}, nil
}

func (p *Parser) parseRollback() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'rollback'
	stmt := &ast.RollbackStmt{Position: pos}
	// `rollback to <name>` unwinds to a named savepoint; a bare `rollback`
	// discards the whole transaction.
	if isUnquotedWord(p.cur(), "to") {
		p.advance() // consume 'to'
		id, err := p.parseIdent("expected a savepoint name after 'rollback to'")
		if err != nil {
			return nil, err
		}
		stmt.To = id.Name
		stmt.ToQuoted = id.Quoted
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after rollback", p.cur().Literal),
		}
	}
	return stmt, nil
}

// parseSavepoint parses `savepoint <name>`.
func (p *Parser) parseSavepoint() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'savepoint'
	id, err := p.parseIdent("expected a savepoint name after 'savepoint'")
	if err != nil {
		return nil, err
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after savepoint", p.cur().Literal),
		}
	}
	return &ast.SavepointStmt{Name: id.Name, Quoted: id.Quoted, Position: pos}, nil
}

// parseRelease parses `release [savepoint] <name>`.
func (p *Parser) parseRelease() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'release'
	if isUnquotedWord(p.cur(), "savepoint") {
		p.advance() // consume optional 'savepoint'
	}
	id, err := p.parseIdent("expected a savepoint name after 'release'")
	if err != nil {
		return nil, err
	}
	if !p.atStatementEnd() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after release", p.cur().Literal),
		}
	}
	return &ast.ReleaseStmt{Name: id.Name, Quoted: id.Quoted, Position: pos}, nil
}
