package stmt

import (
	"testing"

	"ghala.dev/internal/exec"
)

func TestBackfillSoftBatchLimit(t *testing.T) {
	if got := backfillSoftBatchLimit(exec.NewUnlimitedMemoryAccount(nil)); got != ftsMaxBackfillBatchMB {
		t.Fatalf("unlimited softBatchLimit = %d, want %d", got, ftsMaxBackfillBatchMB)
	}
	if got := backfillSoftBatchLimit(nil); got != ftsMaxBackfillBatchMB {
		t.Fatalf("nil mem softBatchLimit = %d, want %d", got, ftsMaxBackfillBatchMB)
	}
	if got := backfillSoftBatchLimit(exec.NewMemoryAccount(1024, nil)); got != 1024 {
		t.Fatalf("tiny mem softBatchLimit = %d, want 1024", got)
	}
	if got := backfillSoftBatchLimit(exec.NewMemoryAccount(64<<20, nil)); got != ftsMaxBackfillBatchMB {
		t.Fatalf("large mem softBatchLimit = %d, want %d", got, ftsMaxBackfillBatchMB)
	}
}
