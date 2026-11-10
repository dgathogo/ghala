package parser

import (
	"sync"

	"github.com/dgathogo/zenithdb/internal/prql/lexer"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// tokenBufPool recycles token slices across parses. Parsing consumes the tokens
// and the resulting AST retains only token.Pos values and strings (never the
// token slice itself), so the slice is dead once parsing returns and can be
// reused by the next parse. This removes the token slice — the single largest
// allocation in the parser's profile — from the steady-state hot path.
var tokenBufPool = sync.Pool{New: func() any { return new([]token.Token) }}

// acquireTokens tokenizes input into a pooled buffer and returns the tokens
// together with the buffer to hand back to tokenBufPool once parsing is
// complete. The tokens are only valid until the buffer is returned.
func acquireTokens(input string) ([]token.Token, *[]token.Token, error) {
	bufp := tokenBufPool.Get().(*[]token.Token)
	tokens, err := lexer.TokenizeInto(*bufp, input)
	if err != nil {
		tokenBufPool.Put(bufp)
		return nil, nil, err
	}
	*bufp = tokens
	return tokens, bufp, nil
}
