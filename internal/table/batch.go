package table

import "github.com/dgathogo/zenithdb/internal/page"

// Batch is a reusable group of decoded rows handed between a producer and a
// consumer in one call: RowIDs[i] is the physical identity of Rows[i]. Both
// slices are owned by the producer and are reused across calls, so a consumer
// that retains a row — or the batch itself — must copy it first.
//
// The execution layer aliases this type as exec.Batch, so the scan (which lives
// below exec) produces the very type the operator seam consumes.
type Batch struct {
	RowIDs []page.RowID
	Rows   [][]any
}

// Len returns the number of rows the batch carries.
func (b *Batch) Len() int { return len(b.Rows) }
