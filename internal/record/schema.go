package record

import "fmt"

// ColumnSpec defines a single physical table column or nested struct field.
type ColumnSpec struct {
	Name           string
	Type           Type
	Nullable       bool
	InitialDefault Value
	StructSchema   *Schema
	EnumID         int
}

// Schema is an immutable, concurrent-safe validated row or struct schema.
type Schema struct {
	cols  []ColumnSpec
	depth int
}

// NewSchema validates cols and returns an immutable, concurrent-safe Schema.
func NewSchema(cols []ColumnSpec) (*Schema, error) {
	if len(cols) > MaxColumns {
		return nil, ErrTooManyColumns
	}
	cloned := make([]ColumnSpec, len(cols))
	maxChildDepth := 0
	for i, col := range cols {
		if !col.Type.ValidColumnType() {
			return nil, fmt.Errorf("%w: invalid column %d type %v", ErrSchemaMismatch, i, col.Type)
		}
		if (col.Type == TypeStruct) != (col.StructSchema != nil) {
			return nil, fmt.Errorf("%w: column %d StructSchema mismatch", ErrSchemaMismatch, i)
		}
		if col.Type == TypeStruct {
			if col.StructSchema.NumColumns() == 0 {
				return nil, fmt.Errorf("%w: column %d empty struct schema", ErrSchemaMismatch, i)
			}
			childDepth := 1 + col.StructSchema.depth
			if childDepth > MaxStructDepth {
				return nil, fmt.Errorf("%w: %w", ErrSchemaMismatch, ErrStructDepthExceeded)
			}
			if col.StructSchema.depth > maxChildDepth {
				maxChildDepth = col.StructSchema.depth
			}
		}
		if !col.InitialDefault.IsNull() {
			if col.InitialDefault.IsToast() {
				return nil, fmt.Errorf("%w: %w", ErrSchemaMismatch, ErrCorruptToast)
			}
			if col.InitialDefault.Type() != col.Type {
				return nil, fmt.Errorf("%w: %w", ErrSchemaMismatch, ErrTypeMismatch)
			}
			if err := validateValueAgainstColumn(col, col.InitialDefault, 0); err != nil {
				return nil, fmt.Errorf("%w: invalid InitialDefault on column %d: %w", ErrSchemaMismatch, i, err)
			}
		}
		col.InitialDefault = col.InitialDefault.Clone()
		cloned[i] = col
	}
	depth := 1
	if maxChildDepth > 0 {
		depth = 1 + maxChildDepth
	}
	return &Schema{
		cols:  cloned,
		depth: depth,
	}, nil
}

// NumColumns returns the number of columns in s, or 0 when s is nil.
func (s *Schema) NumColumns() int {
	if s == nil {
		return 0
	}
	return len(s.cols)
}

// Column returns a copy of column i with a detached InitialDefault clone.
func (s *Schema) Column(i int) ColumnSpec {
	if s == nil || i < 0 || i >= len(s.cols) {
		panic("record: schema column index out of bounds")
	}
	col := s.cols[i]
	col.InitialDefault = col.InitialDefault.Clone()
	return col
}
