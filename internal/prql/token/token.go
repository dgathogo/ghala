package token

import "fmt"

// Type enumerates PRQL and extended DDL/DML token types.
type Type uint8

const (
	TokenEOF Type = iota
	TokenIllegal
	TokenNewline

	// Literals and identifiers
	TokenIdentifier
	TokenKeyword
	TokenString
	TokenNumber
	TokenDate
	TokenQuotedIdent // `quoted identifier`
	TokenParam
	TokenFString // f"…" interpolated string
	TokenBlob    // x"…" / x'…' hex byte-string literal

	// Punctuation & Delimiters
	TokenPipe      // |
	TokenSemicolon // ;
	TokenLBrack    // [
	TokenRBrack    // ]
	TokenLBrace    // {
	TokenRBrace    // }
	TokenLParen    // (
	TokenRParen    // )
	TokenColon     // :
	TokenComma     // ,
	TokenDot       // .
	TokenRange     // ..

	// Operators
	TokenEq       // ==
	TokenNeq      // !=
	TokenLt       // <
	TokenLte      // <=
	TokenGt       // >
	TokenGte      // >=
	TokenAssign   // =
	TokenPlus     // +
	TokenMinus    // -
	TokenStar     // *
	TokenSlash    // /
	TokenPercent  // %
	TokenIntDiv   // //
	TokenPow      // **
	TokenAnd      // &&
	TokenOr       // ||
	TokenNot      // !
	TokenCoalesce // ??
	TokenRegex    // ~=
	TokenTilde    // ~ (text substring match)
	TokenArrow    // ->
	TokenFatArrow // =>
)

// Pos describes a source position (1-based line and column, 0-based byte offset).
// The fields are int32 so a Pos fits in 12 bytes. This assumes the source is
// under 2 GiB (int32's range); the lexer does not currently enforce that bound,
// so a larger input would overflow the offset.
type Pos struct {
	Offset int32
	Line   int32
	Column int32
}

func (p Pos) String() string {
	return fmt.Sprintf("%d:%d", p.Line, p.Column)
}

// Token represents a lexical token with its type, string literal, and position.
// Fields are ordered widest-alignment-last so the struct packs into 32 bytes
// (Type and SpaceBefore share the first word, then Pos, then the string).
type Token struct {
	Type Type
	// SpaceBefore reports whether inline whitespace (spaces, tabs, carriage
	// returns) preceded this token. It is what makes range binding
	// whitespace-sensitive, mirroring PRQL's `bind_left` / `bind_right`.
	SpaceBefore bool
	Pos         Pos
	Literal     string
}

func (t Token) String() string {
	return fmt.Sprintf("Token(%s, %q, %s)", t.Type, t.Literal, t.Pos)
}

// String returns a human-readable name for the Type.
func (t Type) String() string {
	switch t {
	case TokenEOF:
		return "EOF"
	case TokenIllegal:
		return "ILLEGAL"
	case TokenNewline:
		return "NEWLINE"
	case TokenIdentifier:
		return "IDENT"
	case TokenKeyword:
		return "KEYWORD"
	case TokenString:
		return "STRING"
	case TokenNumber:
		return "NUMBER"
	case TokenDate:
		return "DATE"
	case TokenQuotedIdent:
		return "QUOTED_IDENT"
	case TokenParam:
		return "PARAM"
	case TokenFString:
		return "FSTRING"
	case TokenBlob:
		return "BLOB"
	case TokenPipe:
		return "PIPE"
	case TokenSemicolon:
		return "SEMICOLON"
	case TokenLBrack:
		return "LBRACK"
	case TokenRBrack:
		return "RBRACK"
	case TokenLBrace:
		return "LBRACE"
	case TokenRBrace:
		return "RBRACE"
	case TokenLParen:
		return "LPAREN"
	case TokenRParen:
		return "RPAREN"
	case TokenColon:
		return "COLON"
	case TokenComma:
		return "COMMA"
	case TokenDot:
		return "DOT"
	case TokenRange:
		return "RANGE"
	case TokenEq:
		return "EQ"
	case TokenNeq:
		return "NEQ"
	case TokenLt:
		return "LT"
	case TokenLte:
		return "LTE"
	case TokenGt:
		return "GT"
	case TokenGte:
		return "GTE"
	case TokenAssign:
		return "ASSIGN"
	case TokenPlus:
		return "PLUS"
	case TokenMinus:
		return "MINUS"
	case TokenStar:
		return "STAR"
	case TokenSlash:
		return "SLASH"
	case TokenPercent:
		return "PERCENT"
	case TokenIntDiv:
		return "INTDIV"
	case TokenPow:
		return "POW"
	case TokenCoalesce:
		return "COALESCE"
	case TokenRegex:
		return "REGEX"
	case TokenTilde:
		return "TILDE"
	case TokenArrow:
		return "ARROW"
	case TokenFatArrow:
		return "FATARROW"
	case TokenAnd:
		return "AND"
	case TokenOr:
		return "OR"
	case TokenNot:
		return "NOT"
	default:
		return fmt.Sprintf("Type(%d)", uint8(t))
	}
}

// keywords maps lowercased keywords to true. Transform names are not keywords;
// they are resolved by name in sema.
var keywords = map[string]bool{
	// PRQL declarations.
	"let":  true,
	"case": true,
	"func": true,

	// DDL statements
	"create":  true,
	"alter":   true,
	"explain": true,
	"drop":    true,

	// DML statements
	"insert": true,
	"update": true,
	"delete": true,

	// Transaction & Session
	"begin":      true,
	"commit":     true,
	"rollback":   true,
	"savepoint":  true,
	"release":    true,
	"checkpoint": true,
	"backup":     true,
	"vacuum":     true,

	// Logical & Literal constants
	"true":  true,
	"false": true,
	"null":  true,

	// Relation qualifiers
	"this": true,
	"that": true,
}

// LookupKeyword returns TokenKeyword if the literal is a keyword, else TokenIdentifier.
func LookupKeyword(ident string) Type {
	if keywords[ident] {
		return TokenKeyword
	}
	return TokenIdentifier
}

// Operator precedence levels shared by parser and formatter.
const (
	PrecLowest int = iota
	PrecArrow
	PrecPipe
	PrecFuncApply
	PrecOr
	PrecAnd
	PrecCoalesce
	PrecCompare
	PrecAdditive
	PrecMultiplicative
	PrecPow
	PrecRange
	PrecUnary
	PrecMember
)

// BinaryOpInfo returns the PRQL operator symbol, binding precedence, and
// right-associativity for a binary operator token.
func BinaryOpInfo(op Type) (sym string, prec int, rightAssoc, ok bool) {
	switch op {
	case TokenOr:
		return "||", PrecOr, false, true
	case TokenAnd:
		return "&&", PrecAnd, false, true
	case TokenCoalesce:
		return "??", PrecCoalesce, false, true
	case TokenEq:
		return "==", PrecCompare, false, true
	case TokenNeq:
		return "!=", PrecCompare, false, true
	case TokenLt:
		return "<", PrecCompare, false, true
	case TokenLte:
		return "<=", PrecCompare, false, true
	case TokenGt:
		return ">", PrecCompare, false, true
	case TokenGte:
		return ">=", PrecCompare, false, true
	case TokenRegex:
		return "~=", PrecCompare, false, true
	case TokenTilde:
		return "~", PrecCompare, false, true
	case TokenPlus:
		return "+", PrecAdditive, false, true
	case TokenMinus:
		return "-", PrecAdditive, false, true
	case TokenStar:
		return "*", PrecMultiplicative, false, true
	case TokenSlash:
		return "/", PrecMultiplicative, false, true
	case TokenIntDiv:
		return "//", PrecMultiplicative, false, true
	case TokenPercent:
		return "%", PrecMultiplicative, false, true
	case TokenPow:
		return "**", PrecPow, true, true
	default:
		return "", 0, false, false
	}
}

// FlipCompare returns the comparison operator with swapped operand sides.
func FlipCompare(op Type) Type {
	switch op {
	case TokenLt:
		return TokenGt
	case TokenLte:
		return TokenGte
	case TokenGt:
		return TokenLt
	case TokenGte:
		return TokenLte
	default:
		return op
	}
}
