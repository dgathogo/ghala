package prql

import (
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/prql/syntax"
	"ghala.dev/internal/prql/token"
)

const defaultNormalizedQueryLimit = 4096

// NormalizeQuery rewrites PRQL source text with all literal values replaced by
// `?` and comments stripped, truncating safely at UTF-8 boundaries to 4 KiB.
func NormalizeQuery(src string) string {
	return NormalizeQueryWithLimit(src, defaultNormalizedQueryLimit)
}

// NormalizeQueryWithLimit behaves like NormalizeQuery with an explicit output
// byte cap (non-positive values use the default 4 KiB cap).
func NormalizeQueryWithLimit(src string, maxOutBytes int) string {
	if maxOutBytes <= 0 {
		maxOutBytes = defaultNormalizedQueryLimit
	}
	l := syntax.NewLexer(src)
	var b strings.Builder
	b.Grow(min(len(src), maxOutBytes))

	prevNewline := false
	prevType := token.TokenEOF
	appendBounded := func(seg string, needSpace bool) bool {
		prefixLen := 0
		if needSpace {
			prefixLen = 1
		}
		if b.Len()+prefixLen+len(seg) > maxOutBytes {
			if b.Len()+3 <= maxOutBytes {
				b.WriteString("...")
			} else if maxOutBytes >= 3 {
				// Trim trailing runes to make room for "...".
				trimmed := b.String()
				for len(trimmed)+3 > maxOutBytes && len(trimmed) > 0 {
					_, sz := utf8.DecodeLastRuneInString(trimmed)
					trimmed = trimmed[:len(trimmed)-sz]
				}
				b.Reset()
				b.WriteString(trimmed)
				if b.Len()+3 <= maxOutBytes {
					b.WriteString("...")
				}
			}
			return false
		}
		if needSpace {
			b.WriteByte(' ')
		}
		b.WriteString(seg)
		return true
	}

	for {
		tok, err := l.NextToken()
		if err != nil || tok.Type == token.TokenIllegal {
			appendBounded("/* redacted */", b.Len() > 0)
			break
		}
		if tok.Type == token.TokenEOF {
			break
		}
		if tok.Type == token.TokenNewline {
			prevNewline = true
			continue
		}

		seg := formatNormalizedToken(tok)
		needSpace := b.Len() > 0 &&
			(tok.SpaceBefore || prevNewline) &&
			prevType != token.TokenDot &&
			tok.Type != token.TokenDot &&
			prevType != token.TokenLParen &&
			tok.Type != token.TokenRParen &&
			tok.Type != token.TokenComma &&
			tok.Type != token.TokenSemicolon
		prevNewline = false
		prevType = tok.Type
		if !appendBounded(seg, needSpace) {
			break
		}
	}
	return b.String()
}

func formatNormalizedToken(tok token.Token) string {
	switch tok.Type {
	case token.TokenString, token.TokenFString, token.TokenBlob, token.TokenNumber, token.TokenDate:
		return "?"
	case token.TokenParam:
		return "$" + tok.Literal
	case token.TokenQuotedIdent:
		return "`" + sanitizeUTF8(tok.Literal) + "`"
	default:
		return sanitizeUTF8(tok.Literal)
	}
}

func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\ufffd")
}
