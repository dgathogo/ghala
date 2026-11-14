package engine

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"

	"github.com/dgathogo/zenithdb/internal/composite"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/exec"
	"github.com/dgathogo/zenithdb/internal/jsonb"
)

// uuidLen is the width of a raw UUID in bytes.
const uuidLen = 16

// Rows implements database/sql/driver.Rows for Volcano execution iterators.
type Rows struct {
	ctx    context.Context
	plan   exec.Operator
	schema []string
	// jsonbCols[i] is true when output column i carries a binary JSONB
	// payload (a json column); those values materialize as JSON text.
	jsonbCols map[int]bool
	// uuidBuf backs the raw 16-byte slices returned for uuid columns, one slot
	// per output column. It is reused across rows: database/sql copies the bytes
	// into the scan destination, so the buffer need not outlive the call. Reusing
	// it keeps materializing a uuid from allocating per row.
	uuidBuf []byte
	closed  bool
}

// NewRowsWithContext wraps a Volcano operator plan into driver.Rows with context tracking.
func NewRowsWithContext(ctx context.Context, plan exec.Operator) *Rows {
	return &Rows{
		ctx:       ctx,
		plan:      plan,
		schema:    plan.Schema(),
		jsonbCols: exec.JSONBColumns(plan),
		closed:    false,
	}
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

	callCtx := context.Background()
	if r.ctx != nil {
		callCtx = r.ctx
	}

	tuple, err := r.plan.Next(callCtx)
	if err != nil {
		if errors.Is(err, io.EOF) {
			_ = r.Close()
			return io.EOF
		}
		return err
	}
	if tuple == nil {
		_ = r.Close()
		return io.EOF
	}

	for i := 0; i < len(dest) && i < len(tuple.Values); i++ {
		val := tuple.Values[i]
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
			if rendered, err := jsonb.ToJSON(bin); err == nil {
				dest[i] = string(rendered)
				continue
			}
		}
		dest[i] = val
	}

	return nil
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
