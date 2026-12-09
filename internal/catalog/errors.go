package catalog

import "errors"

// Sentinel errors returned by internal/catalog.
var (
	ErrCorruptCatalog   = errors.New("catalog: corrupt sys_schema")
	ErrNotFound         = errors.New("catalog: relation not found")
	ErrInvalidArgument  = errors.New("catalog: invalid argument")
	ErrAlreadyExists    = errors.New("catalog: object already exists")
	ErrDependency       = errors.New("catalog: object has dependent objects")
	ErrTypeCycle        = errors.New("catalog: cyclic type definition")
	ErrInvalidSchema    = errors.New("catalog: invalid schema definition")
	ErrSequenceOverflow = errors.New("catalog: sequence value overflow")
)
