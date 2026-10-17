package exec

import (
	"context"
	"errors"
	"testing"
)

// Contract checks for the shared context helper used by every operator:
//
//   - A nil context is valid input and yields no error: callers throughout
//     this package and the engine pass nil contexts in tests and legacy paths.
//   - A canceled context yields the context's own error (context.Canceled) so
//     errors.Is matching works across package boundaries.
//   - A live context yields no error.
//
// The helper is consumed outside this package, so it is part of the export
// surface: callers must not need a second, identical copy.

func TestCheckContextNilIsNoError(t *testing.T) {
	// The nil case is the contract itself: existing callers pass nil contexts
	// (legacy paths, rows created without a deadline), so the helper must
	// tolerate nil rather than panic.
	if err := CheckContext(nil); err != nil { //nolint:staticcheck // nil tolerance is the behavior under test
		t.Fatalf("CheckContext(nil) = %v, want nil", err)
	}
}

func TestCheckContextCanceledReportsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := CheckContext(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckContext(canceled) = %v, want context.Canceled", err)
	}
}

func TestCheckContextLiveIsNoError(t *testing.T) {
	if err := CheckContext(context.Background()); err != nil {
		t.Fatalf("CheckContext(background) = %v, want nil", err)
	}
}
