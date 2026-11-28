package exec

import (
	"context"
	"errors"
	"testing"
)

// Contract checks for the shared context helper used by every operator:
//
//   - A canceled context yields the context's own error (context.Canceled) so
//     errors.Is matching works across package boundaries.
//   - A live context yields no error.
//
// Callers must pass a non-nil context. The helper is consumed outside this
// package, so it is part of the export surface.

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
