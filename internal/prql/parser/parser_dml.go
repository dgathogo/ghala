package parser

import (
	"fmt"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// ParseDML parses an insert, update, or delete statement string.
func ParseDML(input string) (ast.Statement, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer tokenBufPool.Put(bufp)
	p := newParser(tokens, input)
	return p.ParseDML()
}

// ParseStatement is the top-level parser for any PRQL statement (Pipeline, DDL, DML).
func ParseStatement(input string) (ast.Statement, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer tokenBufPool.Put(bufp)
	p := newParser(tokens, input)
	return p.ParseStatement()
}

// ParseStatements parses one or more PRQL statements from the input string.
// An input whose tokens are all separators (pipes/newlines/comments) yields a
// nil error with zero statements; any non-separator token is either parsed
// into a statement or reported as an error — tokens are never silently dropped.
func ParseStatements(input string) ([]ast.Statement, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer tokenBufPool.Put(bufp)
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
			case *ast.LetStmt, *ast.ModuleStmt, *ast.ImportStmt, *ast.CreateTypeStmt, *ast.CreateEnumStmt:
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
// immediately followed by a compile-time declaration keyword.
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
	if next.Type != token.TokenKeyword {
		return false
	}
	switch next.Literal {
	case "let", "module", "import", "type", "enum":
		return true
	default:
		return false
	}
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
		case "module":
			return p.parseModule()
		case "import":
			return p.parseImport()
		case "internal":
			return p.parseInternal()
		case "type":
			return p.parseTypeDecl()
		case "enum":
			return p.parseEnumDecl()
		case "case", "func":
			// Expression keywords: a bare `case`/`func` is a pipeline expression.
			return p.parseFromStatement()
		case "checkpoint":
			return p.parseCheckpoint(), nil
		case "backup":
			return p.parseBackup()
		case "flush":
			return p.parseFlush(), nil
		case "begin":
			return p.parseBegin(), nil
		case "commit":
			return p.parseCommit(), nil
		case "rollback":
			return p.parseRollback()
		case "savepoint":
			return p.parseSavepoint()
		default:
			return nil, &ParseError{
				Pos: tok.Pos,
				Msg: fmt.Sprintf("unrecognized statement keyword %q", tok.Literal),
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
	if isIdentLike(tok) && tok.Literal == "from" {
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

	conflict, err := p.parseConflictClause()
	if err != nil {
		return nil, err
	}

	returning, err := p.parseReturningClause()
	if err != nil {
		return nil, err
	}

	return &ast.InsertStmt{
		Table:     table,
		Rows:      rows,
		Conflict:  conflict,
		Returning: returning,
		Position:  startPos,
	}, nil
}

// parseConflictClause parses an optional `on conflict [<target>] do nothing` or
// `on conflict [<target>] do update { … }` clause after an insert's row list. It
// returns nil when no `on` follows, so a plain insert is unaffected.
func (p *Parser) parseConflictClause() (*ast.ConflictClause, error) {
	if !isIdentLike(p.cur()) || p.cur().Literal != "on" {
		return nil, nil
	}
	pos := p.advance().Pos // consume 'on'

	if !isIdentLike(p.cur()) || p.cur().Literal != "conflict" {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'conflict' after 'on'"}
	}
	p.advance() // consume 'conflict'

	// Optional conflict target: a bare `on conflict` or `on conflict <col>`.
	target := ""
	if isIdentLike(p.cur()) && p.cur().Literal != "do" {
		name, err := p.parseDottedIdentifier()
		if err != nil {
			return nil, err
		}
		target = name
	}

	if !isIdentLike(p.cur()) || p.cur().Literal != "do" {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'do' in on conflict clause"}
	}
	p.advance() // consume 'do'

	if !isIdentLike(p.cur()) {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'nothing' or 'update' after 'do'"}
	}
	switch action := p.cur().Literal; action {
	case "nothing":
		p.advance() // consume 'nothing'
		return &ast.ConflictClause{Target: target, Action: "nothing", Position: pos}, nil
	case "update":
		p.advance() // consume 'update'
		assignments, err := p.parseUpdateAssignments()
		if err != nil {
			return nil, err
		}
		// Optional `where <expr>` guard: the update applies only when the
		// predicate holds over the existing row (with `excluded` available).
		var where ast.Expr
		if isIdentLike(p.cur()) && p.cur().Literal == "where" {
			p.advance() // consume 'where'
			where, err = p.ParseExpression(precLowest)
			if err != nil {
				return nil, err
			}
		}
		return &ast.ConflictClause{
			Target:      target,
			Action:      "update",
			Assignments: assignments,
			Where:       where,
			Position:    pos,
		}, nil
	default:
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("expected 'nothing' or 'update' after 'do', got %q", action),
		}
	}
}

// parseReturningClause parses an optional `returning { … }` clause after a DML
// statement. Each item is a bare column (`id`) or an aliased expression
// (`upper = text.upper(name)`). It returns nil when no `returning` follows.
func (p *Parser) parseReturningClause() ([]ast.Assignment, error) {
	if !isIdentLike(p.cur()) || p.cur().Literal != "returning" {
		return nil, nil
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
			return ast.RowValue{}, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected ':' or '=' after field name",
			}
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
		return ast.RowValue{}, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ',' or '}' in row value",
		}
	}

	return ast.RowValue{Fields: fields}, nil
}

// parseFromStatement parses a pipeline that may end in a DML transform
// (`update`/`delete`). It returns an UpdateStmt/DeleteStmt in that case, and the
// plain pipeline otherwise.
// parseExplainStatement parses `explain [analyze] <pipeline>`: it consumes the
// keyword (and the optional `analyze` modifier) and marks the following pipeline
// statement as an explain.
func (p *Parser) parseExplainStatement() (ast.Statement, error) {
	p.advance() // consume 'explain'
	analyze := false
	if p.cur().Type == token.TokenIdentifier && p.cur().Literal == "analyze" {
		p.advance()
		analyze = true
	}
	stmt, err := p.parseFromStatement()
	if err != nil {
		return nil, err
	}
	if ps, ok := stmt.(*ast.PipelineStmt); ok {
		ps.Explain = true
		ps.Analyze = analyze
	}
	return stmt, nil
}

func (p *Parser) parseFromStatement() (ast.Statement, error) {
	pipe, err := p.parsePipeline(token.TokenEOF, true)
	if err != nil {
		return nil, err
	}

	// `into` names the whole preceding pipeline, turning it into a declaration.
	if p.atInto() {
		intoPos := p.advance().Pos // consume 'into'
		name, err := p.parseIdentName("expected a name after 'into'")
		if err != nil {
			return nil, err
		}
		if !p.atStatementEnd() {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("unexpected token %q after into", p.cur().Literal),
			}
		}
		return &ast.IntoExpr{Value: pipe, Name: name, Position: intoPos}, nil
	}

	if p.cur().Type == token.TokenKeyword && p.cur().Literal == "update" {
		updatePos := p.advance().Pos // consume 'update'
		assignments, err := p.parseUpdateAssignments()
		if err != nil {
			return nil, err
		}
		returning, err := p.parseReturningClause()
		if err != nil {
			return nil, err
		}
		if !p.atStatementEnd() {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("unexpected token %q after update", p.cur().Literal),
			}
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
		returning, err := p.parseReturningClause()
		if err != nil {
			return nil, err
		}
		if !p.atStatementEnd() {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("unexpected token %q after delete", p.cur().Literal),
			}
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
		table, err := p.parseDottedIdentifier()
		if err != nil {
			return nil, err
		}
		conflict, err := p.parseConflictClause()
		if err != nil {
			return nil, err
		}
		returning, err := p.parseReturningClause()
		if err != nil {
			return nil, err
		}
		if !p.atStatementEnd() {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("unexpected token %q after insert", p.cur().Literal),
			}
		}
		return &ast.InsertStmt{
			Table:     table,
			Source:    pipe,
			Conflict:  conflict,
			Returning: returning,
			Position:  insertPos,
		}, nil
	}

	return pipe, nil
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
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: "expected ',' or '}' in update assignments",
			}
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
		return ast.Assignment{}, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected ':' or '=' after field name in update",
		}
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

// parseBackup parses `backup to "<path>"`. The path must be a string literal so
// it can carry separators and spaces.
func (p *Parser) parseBackup() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'backup'
	if !isIdentLike(p.cur()) || p.cur().Literal != "to" {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected 'to' after 'backup'"}
	}
	p.advance() // consume 'to'
	switch p.cur().Type {
	case token.TokenString:
		path := p.advance().Literal
		if path == "" {
			return nil, &ParseError{Pos: pos, Msg: "backup path must not be empty"}
		}
		return &ast.BackupStmt{Path: path, Position: pos}, nil
	case token.TokenParam:
		tok := p.advance()
		idx, err := p.paramIndex(tok.Literal)
		if err != nil {
			return nil, &ParseError{Pos: tok.Pos, Msg: err.Error()}
		}
		return &ast.BackupStmt{ParamIndex: idx, Position: pos}, nil
	default:
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "expected a string path or parameter after 'backup to'",
		}
	}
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

func (p *Parser) parseRollback() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'rollback'
	stmt := &ast.RollbackStmt{Position: pos}
	// `rollback to <name>` unwinds to a named savepoint; a bare `rollback`
	// discards the whole transaction.
	if p.cur().Type == token.TokenIdentifier && p.cur().Literal == "to" {
		p.advance() // consume 'to'
		name, err := p.parseIdentName("expected a savepoint name after 'rollback to'")
		if err != nil {
			return nil, err
		}
		stmt.To = name
	}
	return stmt, nil
}

// parseSavepoint parses `savepoint <name>`.
func (p *Parser) parseSavepoint() (ast.Statement, error) {
	pos := p.advance().Pos // consume 'savepoint'
	name, err := p.parseIdentName("expected a savepoint name after 'savepoint'")
	if err != nil {
		return nil, err
	}
	return &ast.SavepointStmt{Name: name, Position: pos}, nil
}
