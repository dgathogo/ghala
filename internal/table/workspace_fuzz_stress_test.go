//go:build fuzzstress

package table

import (
	"testing"
	"time"
)

func TestWorkspaceFuzzWorstCase_64KB(t *testing.T) {
	shapes := map[string][]byte{
		"64KB mixed":   largeOpsOf(255, 64*1024),
		"64KB applies": largeOpsOf(7, 64*1024),
	}
	for name, ops := range shapes {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			runWorkspaceFuzzOps(t, ops)
			t.Logf("%d ops in %v", len(ops)/3, time.Since(start))
		})
	}
}
