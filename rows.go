package ghala

import (
	"fmt"

	"ghala.dev/internal/db"
)

// Rows streams query result rows.
type Rows struct {
	rows *db.Rows
}

// Row represents a single query result row returned by QueryRow.
type Row struct {
	rows *Rows
	err  error
	done bool
}

// Columns returns the result column names.
func (r *Rows) Columns() []string {
	if r == nil || r.rows == nil {
		return nil
	}
	return r.rows.Columns()
}

// ColumnTypes returns metadata for each result column.
func (r *Rows) ColumnTypes() []ColumnType {
	if r == nil || r.rows == nil {
		return nil
	}
	names := r.rows.ColumnNamesRef()
	out := make([]ColumnType, len(names))
	for i, name := range names {
		out[i].Name = name
		if typeName, nullable, ok := r.rows.ColumnTypeInfo(i); ok {
			out[i].TypeName = typeName
			out[i].Nullable = nullable
			if sf := r.rows.ColumnStructFields(i); len(sf) > 0 {
				out[i].Fields = convertEvalStructFields(sf)
			}
		}
	}
	for i := len(names); ; i++ {
		typeName, nullable, ok := r.rows.ColumnTypeInfo(i)
		if !ok {
			break
		}
		ct := ColumnType{TypeName: typeName, Nullable: nullable}
		if sf := r.rows.ColumnStructFields(i); len(sf) > 0 {
			ct.Fields = convertEvalStructFields(sf)
		}
		out = append(out, ct)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func convertEvalStructFields(fields []db.ColumnFieldType) []ColumnType {
	if len(fields) == 0 {
		return nil
	}
	out := make([]ColumnType, len(fields))
	for i, f := range fields {
		out[i] = ColumnType{
			TypeName: f.TypeName,
			Nullable: f.Nullable,
			Fields:   convertEvalStructFields(f.Fields),
		}
	}
	return out
}

// Next advances to the next row, returning false on EOF or error.
func (r *Rows) Next() bool {
	if r == nil || r.rows == nil {
		return false
	}
	return r.rows.Next()
}

// Scan copies the current row's columns into dest pointers.
func (r *Rows) Scan(dest ...any) error {
	if r == nil || r.rows == nil {
		return fmt.Errorf("%w: Scan called on nil Rows", ErrInvalidArgument)
	}
	return mapError(r.rows.Scan(dest...))
}

// ScanStruct scans the current row into the struct pointed to by dst.
func (r *Rows) ScanStruct(dst any) error {
	if r == nil || r.rows == nil {
		return fmt.Errorf("%w: ScanStruct called on nil Rows", ErrInvalidArgument)
	}
	return mapError(r.rows.ScanStruct(dst))
}

// Err returns any error encountered during iteration.
func (r *Rows) Err() error {
	if r == nil || r.rows == nil {
		return nil
	}
	return mapError(r.rows.Err())
}

// Close releases result resources.
func (r *Rows) Close() error {
	if r == nil || r.rows == nil {
		return nil
	}
	return mapError(r.rows.Close())
}

// Scan copies the single row's columns into dest pointers and closes the row.
func (r *Row) Scan(dest ...any) error {
	return r.finish(func(rows *Rows) error {
		return rows.Scan(dest...)
	})
}

// ScanStruct scans the single row into the struct pointed to by dst and closes the row.
func (r *Row) ScanStruct(dst any) error {
	return r.finish(func(rows *Rows) error {
		return rows.ScanStruct(dst)
	})
}

func (r *Row) finish(fn func(*Rows) error) error {
	if r == nil {
		return fmt.Errorf("%w: nil Row", ErrInvalidArgument)
	}
	if r.err != nil {
		return r.err
	}
	if r.done || r.rows == nil {
		return ErrNoRows
	}
	r.done = true
	defer func() { _ = r.rows.Close() }()

	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return ErrNoRows
	}
	scanErr := fn(r.rows)
	closeErr := r.rows.Close()
	if scanErr != nil {
		return scanErr
	}
	return closeErr
}

// Err returns any error encountered while executing QueryRow.
func (r *Row) Err() error {
	if r == nil {
		return nil
	}
	if r.err != nil {
		return r.err
	}
	if r.rows != nil {
		return r.rows.Err()
	}
	return nil
}
