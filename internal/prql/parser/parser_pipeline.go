package parser

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// ParsePipeline parses a PRQL pipeline query into a ast.PipelineStmt AST node.
func ParsePipeline(input string) (*ast.PipelineStmt, error) {
	tokens, bufp, err := acquireTokens(input)
	if err != nil {
		return nil, err
	}
	defer tokenBufPool.Put(bufp)
	p := newParser(tokens, input)
	return p.ParsePipeline()
}

// ParsePipeline parses a pipeline statement.
func (p *Parser) ParsePipeline() (*ast.PipelineStmt, error) {
	p.resetParams()
	p.skipSeparators()
	p.skipPrqlHeader()
	explain, analyze := p.consumeExplain()
	stmt, err := p.parsePipeline(token.TokenEOF, false)
	if err != nil {
		return nil, err
	}
	stmt.Explain = explain
	stmt.Analyze = analyze
	if p.atInto() {
		return nil, &ParseError{
			Pos: p.cur().Pos,
			Msg: "`into` binds a declaration, not a query pipeline",
		}
	}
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
	p.skipSeparators()
	if p.cur().Type == token.TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty pipeline query"}
	}

	stmt := &ast.PipelineStmt{Position: p.cur().Pos}
	for !p.atDMLTerminator(stopDML) && !p.atInto() {
		elem, err := p.ParseExpression(precPipe)
		if err != nil {
			return nil, err
		}
		stmt.Calls = append(stmt.Calls, elem)

		hasSep := p.skipSeparators()
		if p.cur().Type == token.TokenEOF || p.cur().Type == stop || p.atInto() {
			break
		}
		// A line break before a new statement ends this pipeline rather than
		// piping into it: PRQL's rule is that a line break does not act as a pipe
		// before a new statement, which starts with `let` or `from`.
		if hasSep && startsStatement(p.cur()) {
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

// startsStatement reports whether tok begins a new top-level statement, so a
// line break before it ends the current pipeline rather than piping into it.
// PRQL's rule is that a line break does not act as a pipe before a new
// statement, which starts with `let` or `from`; the DDL/DML/admin keywords are
// ZenithDB statement heads too.
func startsStatement(tok token.Token) bool {
	if tok.Type == token.TokenKeyword {
		switch tok.Literal {
		case "let", "module", "import", "internal", "type", "enum",
			"create", "drop", "insert", "checkpoint", "backup", "flush",
			"begin", "commit", "rollback", "savepoint":
			return true
		}
		return false
	}
	// `from` is not a keyword; it is resolved by sema.
	return tok.Type == token.TokenIdentifier && tok.Literal == "from"
}

// atInto reports whether the parser is positioned at the `into` keyword, which
// binds the preceding pipeline to a name.
func (p *Parser) atInto() bool {
	return p.cur().Type == token.TokenKeyword && p.cur().Literal == "into"
}

// atStatementEnd reports whether the parser is positioned at the end of a
// statement: end of input or a line break. A statement whose last token is not
// the last token of input (a pipeline `update`/`delete`, or an `into` binding)
// ends here, so ParseStatements can continue with the next statement.
func (p *Parser) atStatementEnd() bool {
	return p.cur().Type == token.TokenEOF || p.cur().Type == token.TokenNewline
}

// isDMLKeyword reports whether tok is a DML statement keyword (`update` or
// `delete`) that terminates a pipeline.
func isDMLKeyword(tok token.Token) bool {
	return tok.Type == token.TokenKeyword &&
		(tok.Literal == "update" || tok.Literal == "delete" || tok.Literal == "insert")
}

// atDMLTerminator reports whether the parser is positioned at a trailing
// `update`/`delete` that ends a pipeline when stopDML is set.
func (p *Parser) atDMLTerminator(stopDML bool) bool {
	return stopDML && isDMLKeyword(p.cur())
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
