package prql

import (
	"ghala.dev/internal/prql/sema"
)

// Re-exported front-end limits from sema.
const (
	MaxColumns          = sema.MaxColumns
	MaxEnumMembers      = sema.MaxEnumMembers
	MaxIndexKeys        = sema.MaxIndexKeys
	MaxInlineExpansions = sema.MaxInlineExpansions
	MaxExpandedASTNodes = sema.MaxExpandedASTNodes
)

// Sentinel errors re-exported from sema.
var (
	ErrUnimplemented         = sema.ErrUnimplemented
	ErrEnumMemberLimit       = sema.ErrEnumMemberLimit
	ErrEnumValueOutOfRange   = sema.ErrEnumValueOutOfRange
	ErrUnknownFunction       = sema.ErrUnknownFunction
	ErrNotTransform          = sema.ErrNotTransform
	ErrTransformAsValue      = sema.ErrTransformAsValue
	ErrPipelineSource        = sema.ErrPipelineSource
	ErrInvalidPipeline       = sema.ErrInvalidPipeline
	ErrInvalidRelation       = sema.ErrInvalidRelation
	ErrUnknownField          = sema.ErrUnknownField
	ErrFieldNotFound         = sema.ErrFieldNotFound
	ErrColumnNotFound        = sema.ErrColumnNotFound
	ErrAmbiguousColumn       = sema.ErrAmbiguousColumn
	ErrInvalidQualifier      = sema.ErrInvalidQualifier
	ErrUnsupportedColumnType = sema.ErrUnsupportedColumnType
	ErrNotQuery              = sema.ErrNotQuery
	ErrTypeMismatch          = sema.ErrTypeMismatch
	ErrColumnLimitExceeded   = sema.ErrColumnLimitExceeded
	ErrDuplicateName         = sema.ErrDuplicateName
	ErrInvalidArgument       = sema.ErrInvalidArgument
	ErrInvalidLiteral        = sema.ErrInvalidLiteral
)
