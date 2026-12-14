package stmt

import (
	"testing"

	"ghala.dev/internal/eval"
)

func TestBackfillSoftBatchLimit(t *testing.T) {
	if got := backfillSoftBatchLimit(eval.NewUnlimitedMemoryAccount(nil)); got != ftsMaxBackfillBatchMB {
		t.Fatalf("unlimited softBatchLimit = %d, want %d", got, ftsMaxBackfillBatchMB)
	}
	if got := backfillSoftBatchLimit(nil); got != ftsMaxBackfillBatchMB {
		t.Fatalf("nil mem softBatchLimit = %d, want %d", got, ftsMaxBackfillBatchMB)
	}
	if got := backfillSoftBatchLimit(eval.NewMemoryAccount(1024, nil)); got != 1024 {
		t.Fatalf("tiny mem softBatchLimit = %d, want 1024", got)
	}
	if got := backfillSoftBatchLimit(eval.NewMemoryAccount(64<<20, nil)); got != ftsMaxBackfillBatchMB {
		t.Fatalf("large mem softBatchLimit = %d, want %d", got, ftsMaxBackfillBatchMB)
	}
}
