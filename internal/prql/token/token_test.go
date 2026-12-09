package token

import "testing"

func TestTypeString(t *testing.T) {
	tests := []struct {
		typ  Type
		want string
	}{
		{TokenEOF, "EOF"},
		{TokenIllegal, "ILLEGAL"},
		{TokenNewline, "NEWLINE"},
		{TokenIdentifier, "IDENT"},
		{TokenKeyword, "KEYWORD"},
		{TokenString, "STRING"},
		{TokenNumber, "NUMBER"},
		{TokenDate, "DATE"},
		{TokenQuotedIdent, "QUOTED_IDENT"},
		{TokenParam, "PARAM"},
		{TokenFString, "FSTRING"},
		{TokenBlob, "BLOB"},
		{TokenPipe, "PIPE"},
		{TokenSemicolon, "SEMICOLON"},
		{TokenLBrack, "LBRACK"},
		{TokenRBrack, "RBRACK"},
		{TokenLBrace, "LBRACE"},
		{TokenRBrace, "RBRACE"},
		{TokenLParen, "LPAREN"},
		{TokenRParen, "RPAREN"},
		{TokenColon, "COLON"},
		{TokenComma, "COMMA"},
		{TokenDot, "DOT"},
		{TokenRange, "RANGE"},
		{TokenEq, "EQ"},
		{TokenNeq, "NEQ"},
		{TokenLt, "LT"},
		{TokenLte, "LTE"},
		{TokenGt, "GT"},
		{TokenGte, "GTE"},
		{TokenAssign, "ASSIGN"},
		{TokenPlus, "PLUS"},
		{TokenMinus, "MINUS"},
		{TokenStar, "STAR"},
		{TokenSlash, "SLASH"},
		{TokenPercent, "PERCENT"},
		{TokenIntDiv, "INTDIV"},
		{TokenPow, "POW"},
		{TokenCoalesce, "COALESCE"},
		{TokenRegex, "REGEX"},
		{TokenArrow, "ARROW"},
		{TokenFatArrow, "FATARROW"},
		{TokenAnd, "AND"},
		{TokenOr, "OR"},
		{TokenNot, "NOT"},
	}
	for _, tt := range tests {
		if got := tt.typ.String(); got != tt.want {
			t.Errorf("Type(%d).String() = %q, want %q", uint8(tt.typ), got, tt.want)
		}
	}

	// An unknown type falls back to its numeric form.
	if got := Type(200).String(); got != "Type(200)" {
		t.Errorf("unknown Type.String() = %q, want %q", got, "Type(200)")
	}
}

func TestPosString(t *testing.T) {
	if got := (Pos{Offset: 7, Line: 2, Column: 3}).String(); got != "2:3" {
		t.Errorf("Pos.String() = %q, want %q", got, "2:3")
	}
}

func TestTokenString(t *testing.T) {
	tok := Token{Type: TokenNumber, Literal: "42", Pos: Pos{Line: 1, Column: 5}}
	if got := tok.String(); got != `Token(NUMBER, "42", 1:5)` {
		t.Errorf("Token.String() = %q", got)
	}
}

func TestLookupKeyword(t *testing.T) {
	keywords := []string{
		// Declarations.
		"let",
		"case",
		"func",
		// DDL/DML/admin extensions.
		"create",
		"alter",
		"explain",
		"drop",
		"enum",
		"type",
		"insert",
		"update",
		"delete",
		"begin",
		"commit",
		"rollback",
		"savepoint",
		"release",
		"checkpoint",
		"backup",
		"vacuum",
		// Literals and qualifiers.
		"true",
		"false",
		"null",
		"this",
		"that",
	}
	for _, kw := range keywords {
		if got := LookupKeyword(kw); got != TokenKeyword {
			t.Errorf("LookupKeyword(%q) = %v, want KEYWORD", kw, got)
		}
	}

	// Transforms, removed v0.3 keywords, and the other non-keywords are ordinary identifiers.
	identifiers := []string{
		"users", "id", "in", "and", "or", "not", "is", "as", "side",
		"from", "filter", "select", "derive", "sort", "take", "join",
		"group", "aggregate", "window", "append", "remove", "intersect", "loop", "search",
		"table", "view", "index", "on", "primary_key", "not_null", "unique",
		"into", "module", "import", "internal", "flush",
	}
	for _, id := range identifiers {
		if got := LookupKeyword(id); got != TokenIdentifier {
			t.Errorf("LookupKeyword(%q) = %v, want IDENT", id, got)
		}
	}
}
