package prql

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/lexer"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// RenameColumnInExpr rewrites every identifier reference to oldName in a PRQL
// expression's source text to newName, preserving all other text (whitespace,
// literals, operators). It is used to keep a stored CHECK predicate valid across
// a column rename. A backtick-quoted identifier is rewritten too; a string
// literal that happens to contain the name is left untouched.
func RenameColumnInExpr(text, oldName, newName string) (string, error) {
	toks, err := lexer.TokenizeAll(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, tok := range toks {
		var span int
		switch tok.Type {
		case token.TokenIdentifier:
			if !strings.EqualFold(tok.Literal, oldName) {
				continue
			}
			span = len(tok.Literal)
		case token.TokenQuotedIdent:
			if !strings.EqualFold(tok.Literal, oldName) {
				continue
			}
			span = len(tok.Literal) + 2 // the surrounding backticks
		default:
			continue
		}
		off := int(tok.Pos.Offset)
		if off < last || off+span > len(text) {
			return "", fmt.Errorf("prql: cannot rewrite column reference at offset %d", off)
		}
		b.WriteString(text[last:off])
		b.WriteString(newName)
		last = off + span
	}
	b.WriteString(text[last:])
	return b.String(), nil
}
