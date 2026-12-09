package sema

import "errors"

// Sentinel errors for semantic analysis. Each is wrapped with `%w` at the site
// that raises it, so callers and tests can classify a failure with errors.Is
// instead of matching message text.
var (
	// ErrUnimplemented indicates valid PRQL that Ghala cannot execute. The
	// parser accepts the full grammar; sema is the backend gate that decides what
	// the engine runs.
	ErrUnimplemented = errors.New("prql: not implemented")

	// ErrEnumMemberLimit indicates an enum declaration with more members than the
	// storage encoding can address.
	ErrEnumMemberLimit = errors.New("sema: enum member limit exceeded")

	// ErrEnumValueOutOfRange indicates an enum member value outside the 16-bit
	// range the physical encoding reserves for member values.
	ErrEnumValueOutOfRange = errors.New("sema: enum member value out of 16-bit range")

	// ErrUnknownFunction indicates a call to a name that is not a stdlib function.
	ErrUnknownFunction = errors.New("sema: unknown function")

	// ErrNotTransform indicates a scalar function used where a transform is required.
	ErrNotTransform = errors.New("sema: not a transform")

	// ErrTransformAsValue indicates a transform used where a scalar value is required.
	ErrTransformAsValue = errors.New("sema: transform used as a value")

	// ErrPipelineSource indicates a pipeline whose leading `from` is missing or invalid.
	ErrPipelineSource = errors.New("sema: a pipeline must start with `from`")

	// ErrInvalidPipeline indicates a malformed pipeline structure.
	ErrInvalidPipeline = errors.New("sema: invalid pipeline")

	// ErrInvalidArgument indicates a transform or function called with the wrong arguments.
	ErrInvalidArgument = errors.New("sema: invalid argument")

	// ErrInvalidRelation indicates a malformed inline relation literal.
	ErrInvalidRelation = errors.New("sema: invalid relation literal")

	// ErrInvalidLiteral indicates a literal that could not be decoded.
	ErrInvalidLiteral = errors.New("sema: invalid literal")

	// ErrTypeMismatch indicates a comparison between values of different type
	// families. int and float are one numeric family; every other type is its own
	// family. A literal or parameter is coerced to the other operand's type when
	// the coercion is well defined (a text literal to a temporal column, a date
	// literal to a timestamp); anything else is rejected here rather than
	// silently coerced or dropped at run time. It is the same sentinel the
	// executor raises for a runtime type mismatch, so callers classify both with
	// one errors.Is check.
	ErrTypeMismatch = errors.New("type mismatch")

	// ErrColumnNotFound indicates a reference to a column that does not exist.
	ErrColumnNotFound = errors.New("sema: column not found")

	// ErrFieldNotFound indicates a reference to a composite field that does not exist.
	ErrFieldNotFound = errors.New("sema: field not found")

	// ErrUnknownField indicates an assignment or insert into an undeclared composite field.
	ErrUnknownField = errors.New("sema: unknown field")

	// ErrAmbiguousColumn indicates a column name that matches more than one column.
	ErrAmbiguousColumn = errors.New("sema: ambiguous column")

	// ErrInvalidQualifier indicates a `this`/`that` qualifier used outside its scope.
	ErrInvalidQualifier = errors.New("sema: invalid qualifier")

	// ErrUnsupportedColumnType indicates a type expression that cannot be a
	// column type: arrays, tuples, and function types have no column
	// encoding. The message names the supported alternative (a json column
	// for arrays; a declared composite type for tuples).
	ErrUnsupportedColumnType = errors.New("sema: unsupported column type")

	// ErrNotQuery indicates a query script that is not a set of `let` bindings
	// followed by a single pipeline.
	ErrNotQuery = errors.New("sema: query may contain only `let` bindings and a final pipeline")

	// ErrColumnLimitExceeded indicates a table, composite type, or index
	// exceeding the frozen column/key limit.
	ErrColumnLimitExceeded = errors.New("sema: column limit exceeded")

	// ErrDuplicateName indicates a duplicate column, field, or member name.
	ErrDuplicateName = errors.New("sema: duplicate name")
)
