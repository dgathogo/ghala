package db

import (
	"fmt"
	"testing"
)

func TestStmtParamSpecExponentialGrowth(t *testing.T) {
	var spec stmtParamSpec
	// Out-of-order and monotonic inserts should preserve exact names and grow capacity exponentially.
	spec.record(10, "ten")
	spec.record(1, "1")
	if spec.hasNamed {
		// "ten" is named so hasNamed must be true.
	} else {
		t.Fatalf("expected hasNamed=true for \"ten\"")
	}

	capGrows := 0
	prevCap := cap(spec.names)
	for i := 1; i <= 128; i++ {
		spec.record(i, fmt.Sprintf("p%d", i))
		if cap(spec.names) != prevCap {
			capGrows++
			prevCap = cap(spec.names)
		}
	}
	if spec.maxIndex != 128 || len(spec.names) != 129 {
		t.Fatalf("maxIndex=%d len(names)=%d, want 128 and 129", spec.maxIndex, len(spec.names))
	}
	if capGrows > 6 {
		t.Fatalf("cap(names) grew %d times over 1..128 sequential params, want exponential (<=6)", capGrows)
	}
	if spec.names[10] != "ten" || spec.names[1] != "1" || spec.names[128] != "p128" {
		t.Fatalf("unexpected names: [1]=%q [10]=%q [128]=%q", spec.names[1], spec.names[10], spec.names[128])
	}
}
