package parser

import (
	"sync"

	"ghala.dev/internal/prql/lexer"
	"ghala.dev/internal/prql/token"
)

// maxPooledTokens bounds the capacity of token slices retained in tokenBufPool
// so oversized custom-limit scripts do not pin large backing arrays in the pool.
const maxPooledTokens = lexer.MaxQueryBytes/4 + 14

// tokenBufPool recycles token slices across parses. Parsing consumes the tokens
// and the resulting AST retains only token.Pos values and strings (never the
// token slice itself), so the slice is dead once parsing returns and can be
// reused by the next parse. This removes the token slice — the single largest
// allocation in the parser's profile — from the steady-state hot path.
var tokenBufPool = sync.Pool{New: func() any { return new([]token.Token) }}

// releaseTokens returns bufp to tokenBufPool when its capacity is within maxPooledTokens.
func releaseTokens(bufp *[]token.Token) {
	if bufp == nil || cap(*bufp) > maxPooledTokens {
		return
	}
	tokenBufPool.Put(bufp)
}

// acquireTokens tokenizes input into a pooled buffer using the default limit.
func acquireTokens(input string) ([]token.Token, *[]token.Token, error) {
	return acquireTokensWithLimit(input, 0)
}

// acquireTokensWithLimit tokenizes input into a pooled buffer, enforcing
// maxBytes (or the default MaxQueryBytes when maxBytes <= 0).
func acquireTokensWithLimit(input string, maxBytes int) ([]token.Token, *[]token.Token, error) {
	bufp := tokenBufPool.Get().(*[]token.Token)
	var (
		tokens []token.Token
		err    error
	)
	if maxBytes <= 0 {
		tokens, err = lexer.TokenizeInto(*bufp, input)
	} else {
		tokens, err = lexer.TokenizeIntoWithLimit(*bufp, input, maxBytes)
	}
	if err != nil {
		releaseTokens(bufp)
		return nil, nil, err
	}
	*bufp = tokens
	return tokens, bufp, nil
}
