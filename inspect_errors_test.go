package ghala

import (
	"errors"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func TestMapInspectError_PageVsPagerInvalidPageID(t *testing.T) {
	if got := mapInspectError(page.ErrInvalidPageID); !errors.Is(got, ErrCorrupt) {
		t.Fatalf("mapInspectError(page.ErrInvalidPageID) = %v, want ErrCorrupt", got)
	}
	if got := mapInspectError(pager.ErrInvalidPageID); !errors.Is(got, ErrInvalidArgument) {
		t.Fatalf("mapInspectError(pager.ErrInvalidPageID) = %v, want ErrInvalidArgument", got)
	}
}
