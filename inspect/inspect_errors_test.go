package inspect

import (
	"errors"
	"testing"

	"ghala.dev/internal/db"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func TestMapInspectError_PageVsPagerInvalidPageID(t *testing.T) {
	if got := mapInspectError(page.ErrInvalidPageID); !errors.Is(got, db.ErrCorrupt) {
		t.Fatalf("mapInspectError(page.ErrInvalidPageID) = %v, want db.ErrCorrupt", got)
	}
	if got := mapInspectError(pager.ErrInvalidPageID); !errors.Is(got, db.ErrInvalidArgument) {
		t.Fatalf("mapInspectError(pager.ErrInvalidPageID) = %v, want db.ErrInvalidArgument", got)
	}
}

func TestBuildOptionsClearsSupersededKey(t *testing.T) {
	var capturedFirst []byte
	cfg := buildOptions([]Option{
		optionFunc(func(o *pager.InspectOptions) {
			capturedFirst = []byte("12345678901234567890123456789012")
			o.EncryptionKey = capturedFirst
		}),
		WithKey([]byte("abcdefghijklmnopqrstuvwxyz012345")),
	})
	defer clear(cfg.EncryptionKey)
	for i, b := range capturedFirst {
		if b != 0 {
			t.Fatalf("superseded EncryptionKey byte %d not cleared: %x", i, b)
		}
	}
}
