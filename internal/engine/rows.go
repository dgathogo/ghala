package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"sync"

	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/jsonb"
)

// uuidLen is the width of a raw UUID in bytes.
const uuidLen = 16

const maxPooledJSONBuf = 512 * 1024

var jsonBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256)
		return &b
	},
}

// Rows implements database/sql/driver.Rows for Volcano execution iterators.
type Rows struct {
	ctx  context.Context
	plan exec.Operator
	// batcher drains the plan in batches when it can and in rows otherwise, so
	// the driver pays one NextBatch call per page instead of one Next call per
	// row. batch holds the batch being consumed and batchPos the next row in it.
	batcher  exec.BatchOperator
	batch    *exec.Batch
	batchPos int
	schema   []string
	// jsonbCols[i] is true when output column i carries a binary JSONB
	// payload (a json column); those values materialize as JSON text.
	jsonbCols map[int]bool
	// uuidBuf backs the raw 16-byte slices returned for uuid columns, one slot
	// per output column. It is reused across rows: database/sql copies the bytes
	// into the scan destination, so the buffer need not outlive the call. Reusing
	// it keeps materializing a uuid from allocating per row.
	uuidBuf []byte
	jsonBuf *[]byte
	guard   txStreamGuard
	closed  bool
}

type txStreamGuard interface {
	checkValid() error
}

// NewRowsWithContext wraps a Volcano operator plan into driver.Rows with context tracking.
func NewRowsWithContext(ctx context.Context, plan exec.Operator) *Rows {
	jsonbCols := exec.JSONBColumns(plan)
	if len(jsonbCols) > 0 {
		exec.EnableStreamingJSONBBorrow(plan)
	}
	guard, _ := plan.(txStreamGuard)
	return &Rows{
		ctx:       ctx,
		plan:      plan,
		batcher:   batchSource(plan),
		schema:    plan.Schema(),
		jsonbCols: jsonbCols,
		guard:     guard,
		closed:    false,
	}
}

// nativeBatchSource is implemented by plan wrappers that can report whether the
// plan they wrap batches natively.
type nativeBatchSource interface {
	nativeBatch() exec.BatchOperator
}

// batchSource returns the operator Rows should drain in batches, or nil to drain
// row by row. The batch path only pays off when the plan produces a whole page
// at once: an operator that merely adapts Next into one-row batches is no faster
// than draining Next directly, so it is not selected.
func batchSource(plan exec.Operator) exec.BatchOperator {
	if nb, ok := plan.(nativeBatchSource); ok {
		return nb.nativeBatch()
	}
	if exec.BatchesPage(plan) {
		return plan.(exec.BatchOperator)
	}
	return nil
}

// Columns returns the ordered column names produced by the query plan.
func (r *Rows) Columns() []string {
	if r.schema == nil {
		return []string{}
	}
	return r.schema
}

// Close closes the underlying query plan operator.
func (r *Rows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.jsonBuf != nil {
		if cap(*r.jsonBuf) <= maxPooledJSONBuf {
			*r.jsonBuf = (*r.jsonBuf)[:0]
			jsonBufPool.Put(r.jsonBuf)
		}
		r.jsonBuf = nil
	}
	if r.plan != nil {
		return r.plan.Close()
	}
	return nil
}

// Next advances to the next tuple and populates dest.
func (r *Rows) Next(dest []driver.Value) error {
	if r.closed {
		return io.EOF
	}
	if err := exec.CheckContext(r.ctx); err != nil {
		_ = r.Close()
		return err
	}

	values, err := r.nextValues()
	if err != nil {
		if errors.Is(err, io.EOF) {
			_ = r.Close()
			return io.EOF
		}
		return err
	}

	for i := 0; i < len(dest) && i < len(values); i++ {
		val := values[i]
		if cv, ok := val.(*composite.Record); ok {
			if cv == nil || cv.Null {
				dest[i] = nil
			} else {
				dest[i] = cv.ToMap(nil)
			}
			continue
		}
		// Temporal storage types materialize as driver-compatible values:
		// instants and calendar days as time.Time so database/sql scans them
		// natively.
		if ts, ok := val.(encoding.TimestampTZ); ok {
			dest[i] = ts.ToTime()
			continue
		}
		if d, ok := val.(encoding.Date); ok {
			dest[i] = d.ToTime()
			continue
		}
		// A time of day names no instant, so it materializes as its canonical
		// clock string (scannable into a string destination).
		if tod, ok := val.(encoding.TimeOfDay); ok {
			dest[i] = tod.String()
			continue
		}
		// A UUID materializes as its raw 16 bytes, so it scans into a []byte (or a
		// uuid.UUID) destination.
		if u, ok := val.(encoding.UUID); ok {
			dest[i] = r.uuidBytes(i, u)
			continue
		}
		// A stored json column is a binary JSONB payload; it materializes as
		// JSON text (scannable into a string destination). The column's
		// declared type decides: []byte in a blob column stays raw bytes.
		if bin, ok := val.([]byte); ok && r.isJSONBColumn(i) {
			if r.jsonBuf == nil {
				bufPtr, poolOK := jsonBufPool.Get().(*[]byte)
				if !poolOK {
					b := make([]byte, 0, 256)
					bufPtr = &b
				}
				r.jsonBuf = bufPtr
			}
			rendered, err := jsonb.AppendJSON((*r.jsonBuf)[:0], bin)
			*r.jsonBuf = rendered
			if err == nil {
				dest[i] = string(rendered)
				continue
			}
			// Corrupt payload fallback: copy bytes so a borrowed slice never
			// escapes past the next row read.
			dest[i] = append([]byte(nil), bin...)
			continue
		}
		dest[i] = val
	}

	return nil
}

// nextValues returns the next row's values, draining the plan in batches when it
// produces a whole page at once and one row at a time otherwise. A batch of N
// rows replaces N Next calls with one, amortizing the per-row call overhead
// across a page. The values slice is borrowed and is valid only until the next
// Next call.
func (r *Rows) nextValues() ([]any, error) {
	callCtx := context.Background()
	if r.ctx != nil {
		callCtx = r.ctx
	}
	if r.batcher == nil {
		tuple, err := r.plan.Next(callCtx)
		if err != nil {
			return nil, err
		}
		if tuple == nil {
			return nil, io.EOF
		}
		return tuple.Values, nil
	}
	for {
		if r.batch != nil && r.batchPos < len(r.batch.Rows) {
			if r.guard != nil {
				if err := r.guard.checkValid(); err != nil {
					r.batch = nil
					return nil, err
				}
			}
			values := r.batch.Rows[r.batchPos]
			r.batchPos++
			return values, nil
		}
		batch, err := r.batcher.NextBatch(callCtx)
		if err != nil {
			return nil, err
		}
		if batch == nil || len(batch.Rows) == 0 {
			return nil, io.EOF
		}
		r.batch = batch
		r.batchPos = 0
	}
}

// isJSONBColumn reports whether output column i's declared storage type is
// jsonb. Blob columns also carry []byte values; only a jsonb column's bytes
// are a binary JSONB payload.
func (r *Rows) isJSONBColumn(i int) bool {
	return r.jsonbCols[i]
}

// uuidBytes returns the raw 16 bytes of u in a buffer owned by r and reused
// across rows. Each output column gets its own slot, so two uuid columns in one
// row do not alias. database/sql copies the bytes into the scan destination, so
// the buffer does not need to outlive the call.
func (r *Rows) uuidBytes(col int, u encoding.UUID) []byte {
	if len(r.uuidBuf) < (col+1)*uuidLen {
		r.uuidBuf = make([]byte, (col+1)*uuidLen)
	}
	b := r.uuidBuf[col*uuidLen : (col+1)*uuidLen]
	copy(b, u[:])
	return b
}
