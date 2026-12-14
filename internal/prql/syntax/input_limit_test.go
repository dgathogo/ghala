package syntax

import (
	"errors"
	"testing"
)

// TestOversizedInputRejected verifies that a source larger than the largest byte
// offset a token.Pos can address is rejected with ErrInputTooLarge instead of
// silently overflowing positions. The bound is lowered for the test so it does
// not need to allocate a multi-gigabyte string.
func TestOversizedInputRejected(t *testing.T) {
	old := maxSourceSize
	maxSourceSize = 8
	defer func() { maxSourceSize = old }()

	// At the limit: accepted.
	if _, err := TokenizeAll("12345678"); err != nil {
		t.Errorf("TokenizeAll(8 bytes) err = %v, want nil", err)
	}

	// Over the limit: rejected from both entry points.
	if _, err := TokenizeAll("123456789"); !errors.Is(err, ErrInputTooLarge) {
		t.Errorf("TokenizeAll(9 bytes) err = %v, want ErrInputTooLarge", err)
	}
	l := NewLexer("123456789")
	if _, err := l.NextToken(); !errors.Is(err, ErrInputTooLarge) {
		t.Errorf("NextToken on oversized input err = %v, want ErrInputTooLarge", err)
	}
}
