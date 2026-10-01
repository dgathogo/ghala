package parser

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/lexer"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// ParsePipeline parses a PRQL pipeline query into a ast.PipelineStmt AST node.
func ParsePipeline(input string) (*ast.PipelineStmt, error) {
	tokens, err := lexer.TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	return p.ParsePipeline()
}

// ParsePipeline parses a pipeline statement starting with `from`.
func (p *Parser) ParsePipeline() (*ast.PipelineStmt, error) {
	p.resetParams()
	return p.parsePipeline(token.TokenEOF)
}

// parsePipeline parses a pipeline that ends at stop (TokenEOF at the top level,
// TokenRParen inside a subquery).
func (p *Parser) parsePipeline(stop token.Type) (*ast.PipelineStmt, error) {
	p.skipSeparators()
	p.skipPrqlHeader()
	p.skipSeparators()
	if p.cur().Type == token.TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty pipeline query"}
	}

	startTok := p.cur()
	if msg := unimplementedKeyword(startTok.Literal); msg != "" {
		return nil, &ParseError{Pos: startTok.Pos, Msg: msg}
	}
	if startTok.Type != token.TokenKeyword || startTok.Literal != "from" {
		return nil, &ParseError{
			Pos: startTok.Pos,
			Msg: fmt.Sprintf("pipeline must start with 'from', got %q", startTok.Literal),
		}
	}
	p.advance() // consume 'from'

	stmt := &ast.PipelineStmt{Position: startTok.Pos}
	if err := p.parsePipelineSource(stmt); err != nil {
		return nil, err
	}

	for {
		hasSep := p.skipSeparators()
		if p.cur().Type == token.TokenEOF || p.cur().Type == stop {
			break
		}
		if !hasSep {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("expected '|' or newline before %q", p.cur().Literal),
			}
		}

		transform, err := p.parseTransform()
		if err != nil {
			return nil, err
		}
		stmt.Transforms = append(stmt.Transforms, transform)
	}

	return stmt, nil
}

// parsePipelineSource parses the source of a `from` into stmt: a relation
// literal (`[…]`), a subquery (`(…)`), or an optionally-aliased table name.
func (p *Parser) parsePipelineSource(stmt *ast.PipelineStmt) error {
	switch {
	case p.cur().Type == token.TokenLBrack:
		arr, err := p.parseArrayLiteral()
		if err != nil {
			return err
		}
		stmt.Relation = arr.(*ast.ArrayExpr).Items

	case p.cur().Type == token.TokenLParen:
		p.pipelineDepth++
		defer func() { p.pipelineDepth-- }()
		if p.pipelineDepth > maxExprDepth {
			return &ParseError{Pos: p.cur().Pos, Msg: "maximum subquery nesting depth exceeded"}
		}
		p.advance() // consume '('
		inner, err := p.parsePipeline(token.TokenRParen)
		if err != nil {
			return err
		}
		if p.cur().Type != token.TokenRParen {
			return &ParseError{Pos: p.cur().Pos, Msg: "expected ')' after subquery"}
		}
		p.advance() // consume ')'
		stmt.Subquery = inner

	default:
		source, alias, err := p.parseFromSource()
		if err != nil {
			return err
		}
		stmt.Source = source
		stmt.Alias = alias
	}
	return nil
}

func (p *Parser) skipSeparators() bool {
	skipped := false
	for p.cur().Type == token.TokenPipe || p.cur().Type == token.TokenNewline {
		p.advance()
		skipped = true
	}
	return skipped
}

// skipPrqlHeader consumes a leading `prql target:…` header, which PRQL uses to
// select a SQL dialect. ZenithDB has no dialect, so the header is accepted and
// ignored. It must appear at the start of a statement and ends at the line break.
func (p *Parser) skipPrqlHeader() {
	if p.cur().Type != token.TokenIdentifier || p.cur().Literal != "prql" {
		return
	}
	for p.cur().Type != token.TokenNewline && p.cur().Type != token.TokenEOF {
		p.advance()
	}
}

// isIdentLike reports whether tok can serve as an identifier: a plain
// identifier, a keyword used as a name, or a backtick-quoted identifier.
func isIdentLike(tok token.Token) bool {
	return tok.Type == token.TokenIdentifier || tok.Type == token.TokenKeyword ||
		tok.Type == token.TokenQuotedIdent
}

// parseFromSource parses the source of a `from`: an optional alias followed by
// a (possibly dotted) table name, e.g. `from e = employees`.
func (p *Parser) parseFromSource() (source, alias string, err error) {
	if (p.cur().Type == token.TokenIdentifier || p.cur().Type == token.TokenQuotedIdent) &&
		p.peek().Type == token.TokenAssign {
		alias = p.advance().Literal
		p.advance() // consume '='
	}
	source, err = p.parseDottedIdentifier()
	return source, alias, err
}

func (p *Parser) parseDottedIdentifier() (string, error) {
	if !isIdentLike(p.cur()) {
		return "", &ParseError{Pos: p.cur().Pos, Msg: "expected table name"}
	}
	first := p.advance().Literal
	// Fast path: a single identifier (no dots) needs no builder.
	if p.cur().Type != token.TokenDot {
		return first, nil
	}

	var b strings.Builder
	b.WriteString(first)
	for p.cur().Type == token.TokenDot {
		p.advance() // consume '.'
		if !isIdentLike(p.cur()) {
			return "", &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		b.WriteByte('.')
		b.WriteString(p.advance().Literal)
	}
	return b.String(), nil
}

func (p *Parser) parseTransform() (ast.Transform, error) {
	tok := p.cur()
	if tok.Type != token.TokenKeyword {
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unknown transform %q", tok.Literal)}
	}

	switch tok.Literal {
	case "filter":
		return p.parseFilterTransform()
	case "select":
		return p.parseSelectTransform()
	case "derive":
		return p.parseDeriveTransform()
	case "sort":
		return p.parseSortTransform()
	case "take":
		return p.parseTakeTransform()
	case "join":
		return p.parseJoinTransform()
	default:
		if msg := unimplementedKeyword(tok.Literal); msg != "" {
			return nil, &ParseError{Pos: tok.Pos, Msg: msg}
		}
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unknown transform %q", tok.Literal)}
	}
}

func (p *Parser) parseFilterTransform() (*ast.FilterTransform, error) {
	pos := p.advance().Pos // consume 'filter'
	pred, err := p.ParseExpression(precPipe)
	if err != nil {
		return nil, err
	}
	return &ast.FilterTransform{Predicate: pred, Position: pos}, nil
}

func (p *Parser) parseSelectTransform() (*ast.SelectTransform, error) {
	pos := p.advance().Pos // consume 'select'

	// Exclusion form: `select !{ … }`.
	if p.cur().Type == token.TokenNot && p.peek().Type == token.TokenLBrace {
		p.advance() // consume '!'
		p.advance() // consume '{'
		var excluded []string
		for {
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			path, err := p.parseExclusionPath()
			if err != nil {
				return nil, err
			}
			excluded = append(excluded, path)

			if p.cur().Type == token.TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in select exclusion list"}
		}
		return &ast.SelectTransform{Exclude: true, Excluded: excluded, Position: pos}, nil
	}

	var fields []ast.Assignment
	if p.cur().Type == token.TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			field, err := p.parseSelectField()
			if err != nil {
				return nil, err
			}
			fields = append(fields, field)

			if p.cur().Type == token.TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in select list"}
		}
	} else {
		field, err := p.parseSelectField()
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}

	return &ast.SelectTransform{Fields: fields, Position: pos}, nil
}

// parseSelectField parses one select item: `name = expr` (an alias) or a bare
// expression whose name is inferred.
func (p *Parser) parseSelectField() (ast.Assignment, error) {
	if (p.cur().Type == token.TokenIdentifier || p.cur().Type == token.TokenQuotedIdent) &&
		p.peek().Type == token.TokenAssign {
		name := p.advance().Literal
		p.advance() // consume '='
		val, err := p.ParseExpression(precPipe)
		if err != nil {
			return ast.Assignment{}, err
		}
		return ast.Assignment{Name: name, Value: val}, nil
	}

	val, err := p.ParseExpression(precPipe)
	if err != nil {
		return ast.Assignment{}, err
	}
	return ast.Assignment{Value: val}, nil
}

// parseExclusionPath parses a column path in a `select !{ … }` list: a dotted
// name, optionally ending in a `.*` wildcard (e.g. `artists.*`).
func (p *Parser) parseExclusionPath() (string, error) {
	if !isIdentLike(p.cur()) {
		return "", &ParseError{Pos: p.cur().Pos, Msg: "expected a column name in the select exclusion list"}
	}
	var b strings.Builder
	b.WriteString(p.advance().Literal)

	for p.cur().Type == token.TokenDot {
		p.advance() // consume '.'
		if p.cur().Type == token.TokenStar {
			p.advance()
			b.WriteString(".*")
			break
		}
		if !isIdentLike(p.cur()) {
			return "", &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		b.WriteByte('.')
		b.WriteString(p.advance().Literal)
	}
	return b.String(), nil
}

func (p *Parser) parseDeriveTransform() (*ast.DeriveTransform, error) {
	pos := p.advance().Pos // consume 'derive'
	var assignments []ast.Assignment

	if p.cur().Type == token.TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			assign, err := p.parseAssignment()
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
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in derive block"}
		}
	} else {
		assign, err := p.parseAssignment()
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, assign)
	}

	return &ast.DeriveTransform{Assignments: assignments, Position: pos}, nil
}

func (p *Parser) parseAssignment() (ast.Assignment, error) {
	name, err := p.parseDottedIdentifier()
	if err != nil {
		return ast.Assignment{}, &ParseError{Pos: p.cur().Pos, Msg: "expected assignment target identifier"}
	}

	if p.cur().Type != token.TokenAssign {
		return ast.Assignment{}, &ParseError{Pos: p.cur().Pos, Msg: fmt.Sprintf("expected '=' after %q", name)}
	}
	p.advance() // consume '='

	val, err := p.ParseExpression(precPipe)
	if err != nil {
		return ast.Assignment{}, err
	}
	return ast.Assignment{Name: name, Value: val}, nil
}

func (p *Parser) parseSortTransform() (*ast.SortTransform, error) {
	pos := p.advance().Pos // consume 'sort'
	var fields []ast.SortField

	if p.cur().Type == token.TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			field, err := p.parseSortField()
			if err != nil {
				return nil, err
			}
			fields = append(fields, field)

			if p.cur().Type == token.TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == token.TokenRBrace {
				p.advance()
				break
			}
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in sort list"}
		}
	} else {
		field, err := p.parseSortField()
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}

	return &ast.SortTransform{Fields: fields, Position: pos}, nil
}

func (p *Parser) parseSortField() (ast.SortField, error) {
	desc := false
	if p.cur().Type == token.TokenMinus {
		desc = true
		p.advance() // consume '-'
	}
	expr, err := p.ParseExpression(precPipe)
	if err != nil {
		return ast.SortField{}, err
	}
	return ast.SortField{Expr: expr, Desc: desc}, nil
}

// parseTakeTransform parses `take n` or a 1-based inclusive range:
// `take start..end`, `take start..`, or `take ..end`. A range becomes an
// offset plus a limit; an open end yields Limit < 0 (unlimited).
func (p *Parser) parseTakeTransform() (*ast.TakeTransform, error) {
	pos := p.advance().Pos // consume 'take'

	start, hasStart, err := p.parseTakeBound()
	if err != nil {
		return nil, err
	}

	if p.cur().Type != token.TokenRange {
		if !hasStart {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected an integer or range after 'take'"}
		}
		return &ast.TakeTransform{Limit: start, Offset: 0, Position: pos}, nil
	}
	p.advance() // consume '..'

	end, hasEnd, err := p.parseTakeBound()
	if err != nil {
		return nil, err
	}
	if !hasStart && !hasEnd {
		return nil, &ParseError{Pos: pos, Msg: "take range must have a start or an end"}
	}

	offset := int64(0)
	if hasStart {
		if start < 1 {
			return nil, &ParseError{Pos: pos, Msg: fmt.Sprintf("take range start must be >= 1, got %d", start)}
		}
		offset = start - 1
	}
	limit := int64(-1) // unlimited
	if hasEnd {
		if hasStart {
			if end < start {
				return nil, &ParseError{Pos: pos, Msg: fmt.Sprintf("take range end %d is before start %d", end, start)}
			}
			limit = end - start + 1
		} else {
			limit = end
		}
	}
	return &ast.TakeTransform{Limit: limit, Offset: offset, Position: pos}, nil
}

// parseTakeBound reads an optional integer bound of a take range.
func (p *Parser) parseTakeBound() (int64, bool, error) {
	if p.cur().Type != token.TokenNumber {
		return 0, false, nil
	}
	numStr := p.advance().Literal
	n, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return 0, false, &ParseError{Pos: p.cur().Pos, Msg: fmt.Sprintf("invalid take bound %q: %v", numStr, err)}
	}
	return n, true, nil
}

// parseJoinTransform parses PRQL's join syntax:
//
//	join side:{inner|left|right|full} rel (condition)
//
// `side` is optional (default inner), `rel` may carry an alias (`p=positions`),
// and the condition is a parenthesized expression, the self-equality shorthand
// `(==col)`, or the literal `true` for a cross join.
func (p *Parser) parseJoinTransform() (*ast.JoinTransform, error) {
	pos := p.advance().Pos // consume 'join'

	side := "inner"
	for p.cur().Type == token.TokenIdentifier && p.peek().Type == token.TokenColon {
		key := p.advance().Literal
		p.advance() // consume ':'
		if key != "side" {
			return nil, &ParseError{Pos: pos, Msg: fmt.Sprintf("unknown join parameter %q", key)}
		}
		sideTok := p.cur()
		if sideTok.Type != token.TokenIdentifier && sideTok.Type != token.TokenKeyword {
			return nil, &ParseError{Pos: sideTok.Pos, Msg: "expected join side (e.g. left, inner)"}
		}
		side = p.advance().Literal
	}

	alias := ""
	if (p.cur().Type == token.TokenIdentifier || p.cur().Type == token.TokenQuotedIdent) &&
		p.peek().Type == token.TokenAssign {
		alias = p.advance().Literal
		p.advance() // consume '='
	}

	table, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	on, err := p.parseJoinCondition()
	if err != nil {
		return nil, err
	}

	return &ast.JoinTransform{
		Table:    table,
		Alias:    alias,
		On:       on,
		Side:     side,
		Position: pos,
	}, nil
}

// parseJoinCondition parses a join condition: a parenthesized expression, the
// self-equality shorthand `(==col)` (meaning `this.col == that.col`), or the
// literal `true` for a cross join.
func (p *Parser) parseJoinCondition() (ast.Expr, error) {
	if p.cur().Type == token.TokenKeyword && p.cur().Literal == "true" {
		tok := p.advance()
		return &ast.LiteralExpr{Type: token.TokenKeyword, Value: "true", Position: tok.Pos}, nil
	}
	if p.cur().Type != token.TokenLParen {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected join condition: '(expr)', '(==col)', or 'true'"}
	}
	p.advance() // consume '('

	var cond ast.Expr
	if p.cur().Type == token.TokenEq {
		eqPos := p.advance().Pos // consume '=='
		col, err := p.parseDottedIdentifier()
		if err != nil {
			return nil, err
		}
		cond = &ast.BinaryExpr{
			Left:     dottedExpr("this."+col, eqPos),
			Op:       token.TokenEq,
			Right:    dottedExpr("that."+col, eqPos),
			Position: eqPos,
		}
	} else {
		c, err := p.ParseExpression(precLowest)
		if err != nil {
			return nil, err
		}
		cond = c
	}

	if p.cur().Type != token.TokenRParen {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ')' after join condition"}
	}
	p.advance()
	return cond, nil
}

// dottedExpr builds a (possibly dotted) field-access expression from a name.
func dottedExpr(name string, pos token.Pos) ast.Expr {
	parts := strings.Split(name, ".")
	var e ast.Expr = &ast.IdentExpr{Name: parts[0], Position: pos}
	for _, part := range parts[1:] {
		e = &ast.FieldAccessExpr{Parent: e, Field: part, Position: pos}
	}
	return e
}
