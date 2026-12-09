package parser

import (
	"fmt"
	"strings"

	"ghala.dev/internal/prql/ast"
	"ghala.dev/internal/prql/token"
)

// ParsePipeline parses a PRQL pipeline query into a ast.PipelineStmt AST node.
func ParsePipeline(input string) (*ast.PipelineStmt, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer releaseTokens(bufp)
	p := newParser(tokens, input)
	return p.ParsePipeline()
}

// ParsePipeline parses a pipeline statement.
func (p *Parser) ParsePipeline() (*ast.PipelineStmt, error) {
	p.resetParams()
	p.skipSeparators()
	p.skipPrqlHeader()
	p.skipSeparators()
	explain, analyze := p.consumeExplain()
	stmt, err := p.parsePipeline(token.TokenEOF, false)
	if err != nil {
		return nil, err
	}
	stmt.Explain = explain
	stmt.Analyze = analyze
	// A pipeline ends at a new statement; a single-pipeline entry point must not
	// silently drop it.
	p.skipSeparators()
	if p.cur().Type != token.TokenEOF {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: fmt.Sprintf("unexpected token %q after pipeline", p.cur().Literal),
		}
	}
	return stmt, nil
}

// consumeExplain consumes a leading `explain` keyword and an optional `analyze`
// modifier, reporting whether each was present. The pipeline that follows is
// parsed normally. `analyze` is a plain identifier, so it is only treated as the
// modifier when it immediately follows `explain`; a pipeline cannot start with a
// bare identifier, so this is unambiguous.
func (p *Parser) consumeExplain() (explain, analyze bool) {
	if p.cur().Type != token.TokenKeyword || p.cur().Literal != "explain" {
		return false, false
	}
	p.advance()
	if p.cur().Type == token.TokenIdentifier && p.cur().Literal == "analyze" {
		p.advance()
		analyze = true
	}
	return true, analyze
}

// parsePipeline parses a pipeline: a sequence of expressions separated by pipes
// or newlines. Transform names are resolved by sema, not by the parser.
//
// stopDML makes the parser stop before a trailing `update`/`delete`, which are
// DML statement keywords rather than pipeline transforms; the caller consumes
// them. It is set only when parsing a statement that may be DML.
func (p *Parser) parsePipeline(stop token.Type, stopDML bool) (*ast.PipelineStmt, error) {
	p.depth++
	if p.depth > p.maxASTDepth() {
		p.depth--
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "maximum pipeline nesting depth exceeded"}
	}
	defer func() { p.depth-- }()

	p.skipPipelineSeparators()
	if p.cur().Type == token.TokenEOF || p.cur().Type == stop ||
		p.cur().Type == token.TokenSemicolon {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty pipeline query"}
	}

	stmt := &ast.PipelineStmt{Position: p.cur().Pos}
	for !p.atDMLTerminator(stopDML) {
		elem, err := p.ParseExpression(precPipe)
		if err != nil {
			return nil, err
		}
		if isRemovedIntoStep(elem) {
			return nil, &ParseError{Pos: elem.Pos(), Msg: "'into' is not supported in PRQL v1.0"}
		}
		stmt.Calls = append(stmt.Calls, elem)

		hasSep, sawPipe := p.skipPipelineSeparators()
		if p.cur().Type == token.TokenEOF || p.cur().Type == stop ||
			p.cur().Type == token.TokenSemicolon {
			break
		}
		// A line break before a new statement ends this pipeline rather than
		// piping into it: PRQL's rule is that a line break does not act as a pipe
		// before a new statement.
		if hasSep && startsStatement(p.cur()) {
			if sawPipe && !p.atDMLTerminator(stopDML) {
				return nil, &ParseError{
					Pos: p.cur().Pos,
					Msg: fmt.Sprintf("expected pipeline transform after '|', got %q", p.cur().Literal),
				}
			}
			break
		}
		if !hasSep {
			return nil, &ParseError{
				Pos: p.cur().Pos,
				Msg: fmt.Sprintf("expected '|' or newline before %q", p.cur().Literal),
			}
		}
	}

	return stmt, nil
}

func isRemovedIntoStep(e ast.Expr) bool {
	switch ex := e.(type) {
	case *ast.IdentExpr:
		return !ex.Quoted && ex.Name == "into"
	case *ast.CallExpr:
		return len(ex.FuncSegments) == 1 && !ex.FuncSegments[0].Quoted && ex.Func == "into"
	}
	return false
}

// startsStatement reports whether tok begins a new top-level statement, so a
// line break before it ends the current pipeline rather than piping into it.
func startsStatement(tok token.Token) bool {
	if tok.Type == token.TokenKeyword {
		switch tok.Literal {
		case "let", "create", "alter", "drop", "explain", "insert",
			"checkpoint", "backup", "vacuum",
			"begin", "commit", "rollback", "savepoint", "release":
			return true
		}
		return false
	}
	// `from` is not a keyword; it is resolved by sema.
	return tok.Type == token.TokenIdentifier && tok.Literal == "from"
}

// atStatementEnd reports whether the parser is positioned at the end of a
// statement: end of input, a line break, or a semicolon.
func (p *Parser) atStatementEnd() bool {
	return p.cur().Type == token.TokenEOF || p.cur().Type == token.TokenNewline ||
		p.cur().Type == token.TokenSemicolon
}

// isDMLKeyword reports whether tok is a DML statement keyword (`insert`,
// `update`, or `delete`) that terminates a pipeline.
func isDMLKeyword(tok token.Token) bool {
	return tok.Type == token.TokenKeyword &&
		(tok.Literal == "update" || tok.Literal == "delete" || tok.Literal == "insert")
}

// atDMLTerminator reports whether the parser is positioned at a trailing
// `insert`/`update`/`delete` that ends a pipeline when stopDML is set.
func (p *Parser) atDMLTerminator(stopDML bool) bool {
	return stopDML && isDMLKeyword(p.cur())
}

// skipPipelineSeparators consumes `|` and newlines between pipeline steps
// (never `;`, which terminates statements). It also reports whether at least
// one `|` token was consumed.
func (p *Parser) skipPipelineSeparators() (skipped, sawPipe bool) {
	for p.cur().Type == token.TokenPipe || p.cur().Type == token.TokenNewline {
		if p.cur().Type == token.TokenPipe {
			sawPipe = true
		}
		p.advance()
		skipped = true
	}
	return skipped, sawPipe
}

// skipStatementTerminators consumes statement terminators (`;` and newlines,
// never `|`).
func (p *Parser) skipStatementTerminators() {
	for p.cur().Type == token.TokenNewline || p.cur().Type == token.TokenSemicolon {
		p.advance()
	}
}

// skipSeparators consumes statement-level separators (`|`, newlines, and `;`).
func (p *Parser) skipSeparators() {
	for p.cur().Type == token.TokenPipe || p.cur().Type == token.TokenNewline ||
		p.cur().Type == token.TokenSemicolon {
		p.advance()
	}
}

// peekN returns the token at p.pos + offset, or EOF when past the end.
func (p *Parser) peekN(offset int) token.Token {
	idx := p.pos + offset
	if idx < 0 || idx >= len(p.tokens) {
		return token.Token{Type: token.TokenEOF}
	}
	return p.tokens[idx]
}

// isUnquotedWord reports whether tok is an unquoted identifier or keyword with
// the given literal (never a backtick-quoted identifier).
func isUnquotedWord(tok token.Token, lit string) bool {
	return (tok.Type == token.TokenIdentifier || tok.Type == token.TokenKeyword) &&
		tok.Literal == lit
}

// skipPrqlHeader consumes a leading `prql target:…` header, which PRQL uses to
// select a SQL dialect. Ghala has no dialect, so the header is accepted and
// ignored. It must appear at the start of a statement and ends at the line break
// or semicolon.
func (p *Parser) skipPrqlHeader() {
	if p.cur().Type != token.TokenIdentifier || p.cur().Literal != "prql" {
		return
	}
	for p.cur().Type != token.TokenNewline && p.cur().Type != token.TokenSemicolon &&
		p.cur().Type != token.TokenEOF {
		p.advance()
	}
}

// isIdentLike reports whether tok can serve as an identifier: a plain
// identifier, a keyword used as a name, or a backtick-quoted identifier.
func isIdentLike(tok token.Token) bool {
	return tok.Type == token.TokenIdentifier || tok.Type == token.TokenKeyword ||
		tok.Type == token.TokenQuotedIdent
}

func (p *Parser) parseDottedIdent() ([]ast.Ident, string, error) {
	if !isIdentLike(p.cur()) {
		return nil, "", &ParseError{Pos: p.cur().Pos, Msg: "expected table name"}
	}
	firstTok := p.advance()
	first := ast.Ident{Name: firstTok.Literal, Quoted: firstTok.Type == token.TokenQuotedIdent}
	// Fast path: a single identifier (no dots) needs no builder.
	if p.cur().Type != token.TokenDot {
		return []ast.Ident{first}, first.Name, nil
	}

	segs := []ast.Ident{first}
	var b strings.Builder
	b.WriteString(first.Name)
	for p.cur().Type == token.TokenDot {
		if len(segs) >= p.maxASTDepth() {
			return nil, "", &ParseError{
				Pos: p.cur().Pos,
				Msg: "maximum dotted identifier path depth exceeded",
			}
		}
		p.advance() // consume '.'
		if !isIdentLike(p.cur()) {
			return nil, "", &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		tok := p.advance()
		segs = append(segs, ast.Ident{Name: tok.Literal, Quoted: tok.Type == token.TokenQuotedIdent})
		b.WriteByte('.')
		b.WriteString(tok.Literal)
	}
	return segs, b.String(), nil
}
