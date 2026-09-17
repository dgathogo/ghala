package prql

import (
	"fmt"
	"strconv"
	"strings"
)

// ParsePipeline parses a PRQL pipeline query into a PipelineStmt AST node.
func ParsePipeline(input string) (*PipelineStmt, error) {
	tokens, err := TokenizeAll(input)
	if err != nil {
		return nil, err
	}
	p := NewParser(tokens)
	return p.ParsePipeline()
}

// ParsePipeline parses a pipeline statement starting with `from`.
func (p *Parser) ParsePipeline() (*PipelineStmt, error) {
	p.skipSeparators()
	if p.cur().Type == TokenEOF {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "empty pipeline query"}
	}

	startTok := p.cur()
	if startTok.Type != TokenKeyword || startTok.Literal != "from" {
		return nil, &ParseError{
			Pos: startTok.Pos,
			Msg: fmt.Sprintf("pipeline must start with 'from', got %q", startTok.Literal),
		}
	}
	p.advance() // consume 'from'

	source, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	stmt := &PipelineStmt{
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

		transform, err := p.parseTransform()
		if err != nil {
			return nil, err
		}
		stmt.Transforms = append(stmt.Transforms, transform)
	}

	return stmt, nil
}

func (p *Parser) skipSeparators() bool {
	skipped := false
	for p.cur().Type == TokenPipe || p.cur().Type == TokenNewline {
		p.advance()
		skipped = true
	}
	return skipped
}

func (p *Parser) parseDottedIdentifier() (string, error) {
	if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
		return "", &ParseError{Pos: p.cur().Pos, Msg: "expected table name"}
	}
	var b strings.Builder
	b.WriteString(p.advance().Literal)

	for p.cur().Type == TokenDot {
		p.advance() // consume '.'
		if p.cur().Type != TokenIdentifier && p.cur().Type != TokenKeyword {
			return "", &ParseError{Pos: p.cur().Pos, Msg: "expected identifier after '.'"}
		}
		b.WriteByte('.')
		b.WriteString(p.advance().Literal)
	}
	return b.String(), nil
}

func (p *Parser) parseTransform() (Transform, error) {
	tok := p.cur()
	if tok.Type != TokenKeyword {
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
		return nil, &ParseError{Pos: tok.Pos, Msg: fmt.Sprintf("unknown transform %q", tok.Literal)}
	}
}

func (p *Parser) parseFilterTransform() (*FilterTransform, error) {
	pos := p.advance().Pos // consume 'filter'
	pred, err := p.ParseExpression(precLowest)
	if err != nil {
		return nil, err
	}
	return &FilterTransform{Predicate: pred, Position: pos}, nil
}

func (p *Parser) parseSelectTransform() (*SelectTransform, error) {
	pos := p.advance().Pos // consume 'select'
	var fields []Expr

	if p.cur().Type == TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == TokenRBrace {
				p.advance()
				break
			}
			expr, err := p.ParseExpression(precLowest)
			if err != nil {
				return nil, err
			}
			fields = append(fields, expr)

			if p.cur().Type == TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == TokenRBrace {
				p.advance()
				break
			}
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in select list"}
		}
	} else {
		expr, err := p.ParseExpression(precLowest)
		if err != nil {
			return nil, err
		}
		fields = append(fields, expr)
	}

	return &SelectTransform{Fields: fields, Position: pos}, nil
}

func (p *Parser) parseDeriveTransform() (*DeriveTransform, error) {
	pos := p.advance().Pos // consume 'derive'
	var assignments []Assignment

	if p.cur().Type == TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == TokenRBrace {
				p.advance()
				break
			}
			assign, err := p.parseAssignment()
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
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or '}' in derive block"}
		}
	} else {
		assign, err := p.parseAssignment()
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, assign)
	}

	return &DeriveTransform{Assignments: assignments, Position: pos}, nil
}

func (p *Parser) parseAssignment() (Assignment, error) {
	if p.cur().Type != TokenIdentifier {
		return Assignment{}, &ParseError{Pos: p.cur().Pos, Msg: "expected assignment target identifier"}
	}
	name := p.advance().Literal

	if p.cur().Type != TokenAssign {
		return Assignment{}, &ParseError{Pos: p.cur().Pos, Msg: fmt.Sprintf("expected '=' after %q", name)}
	}
	p.advance() // consume '='

	val, err := p.ParseExpression(precLowest)
	if err != nil {
		return Assignment{}, err
	}
	return Assignment{Name: name, Value: val}, nil
}

func (p *Parser) parseSortTransform() (*SortTransform, error) {
	pos := p.advance().Pos // consume 'sort'
	var fields []SortField

	if p.cur().Type == TokenLBrace {
		p.advance() // consume '{'
		for {
			if p.cur().Type == TokenRBrace {
				p.advance()
				break
			}
			field, err := p.parseSortField()
			if err != nil {
				return nil, err
			}
			fields = append(fields, field)

			if p.cur().Type == TokenComma {
				p.advance()
				continue
			}
			if p.cur().Type == TokenRBrace {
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

	return &SortTransform{Fields: fields, Position: pos}, nil
}

func (p *Parser) parseSortField() (SortField, error) {
	desc := false
	if p.cur().Type == TokenMinus {
		desc = true
		p.advance() // consume '-'
	}
	expr, err := p.ParseExpression(precLowest)
	if err != nil {
		return SortField{}, err
	}
	return SortField{Expr: expr, Desc: desc}, nil
}

func (p *Parser) parseTakeTransform() (*TakeTransform, error) {
	pos := p.advance().Pos // consume 'take'

	if p.cur().Type != TokenNumber {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected integer limit after 'take'"}
	}
	numStr := p.advance().Literal
	limit, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return nil, &ParseError{Pos: pos, Msg: fmt.Sprintf("invalid limit %q: %v", numStr, err)}
	}

	return &TakeTransform{Limit: limit, Offset: 0, Position: pos}, nil
}

func (p *Parser) parseJoinTransform() (*JoinTransform, error) {
	pos := p.advance().Pos // consume 'join'

	table, err := p.parseDottedIdentifier()
	if err != nil {
		return nil, err
	}

	if p.cur().Type != TokenLBrack {
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected '[' after join table name"}
	}
	p.advance() // consume '['

	var onExpr Expr
	side := "inner"

	for {
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		if p.cur().Type == TokenEOF {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "unclosed '[' in join transform"}
		}

		keyTok := p.cur()
		p.advance()

		if p.cur().Type != TokenColon {
			return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ':' after join attribute"}
		}
		p.advance() // consume ':'

		switch keyTok.Literal {
		case "on":
			on, err := p.ParseExpression(precLowest)
			if err != nil {
				return nil, err
			}
			onExpr = on
		case "side":
			sideTok := p.cur()
			if sideTok.Type != TokenIdentifier && sideTok.Type != TokenKeyword {
				return nil, &ParseError{Pos: sideTok.Pos, Msg: "expected join side (e.g. left, inner)"}
			}
			side = p.advance().Literal
		default:
			return nil, &ParseError{Pos: keyTok.Pos, Msg: fmt.Sprintf("unknown join attribute %q", keyTok.Literal)}
		}

		if p.cur().Type == TokenComma {
			p.advance()
			continue
		}
		if p.cur().Type == TokenRBrack {
			p.advance()
			break
		}
		return nil, &ParseError{Pos: p.cur().Pos, Msg: "expected ',' or ']' in join options"}
	}

	return &JoinTransform{
		Table:    table,
		On:       onExpr,
		Side:     side,
		Position: pos,
	}, nil
}
