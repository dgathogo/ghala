package prql

import (
	"ghala.dev/internal/prql/format"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/sema"
)

// Core execution interfaces re-exported from ir.
type (
	Statement = ir.Statement
	Expr      = ir.Expr
)

// IR statement types re-exported from ir.
type (
	PipelineStmt    = ir.PipelineStmt
	CreateTypeStmt  = ir.CreateTypeStmt
	CreateEnumStmt  = ir.CreateEnumStmt
	CreateTableStmt = ir.CreateTableStmt
	ImportTableStmt = ir.ImportTableStmt
	CreateViewStmt  = ir.CreateViewStmt
	DropViewStmt    = ir.DropViewStmt
	AlterTableStmt  = ir.AlterTableStmt
	RenameAction    = ir.RenameAction
	RestartAction   = ir.RestartAction
	CreateIndexStmt = ir.CreateIndexStmt
	IndexKey        = ir.IndexKey
	DropStmt        = ir.DropStmt
	InsertStmt      = ir.InsertStmt
	ConflictClause  = ir.ConflictClause
	UpdateStmt      = ir.UpdateStmt
	DeleteStmt      = ir.DeleteStmt
	VacuumStmt      = ir.VacuumStmt
	BeginStmt       = ir.BeginStmt
	ReleaseStmt     = ir.ReleaseStmt
	AdminStmt       = ir.AdminStmt
	LetStmt         = ir.LetStmt
)

// IR structural and schema types re-exported from ir.
type (
	Pipeline   = ir.Pipeline
	ColumnDef  = ir.ColumnDef
	CSVSource  = ir.CSVSource
	ForeignKey = ir.ForeignKey
	TypeField  = ir.TypeField
	EnumMember = ir.EnumMember
	EnumType   = ir.EnumType
	Column     = ir.Column
	Assignment = ir.Assignment
	SortField  = ir.SortField
	Relation   = ir.Relation
)

// IR expression types re-exported from ir.
type (
	Literal     = ir.Literal
	BlobLit     = ir.BlobLit
	ColumnRef   = ir.ColumnRef
	ExcludedRef = ir.ExcludedRef
	Param       = ir.Param
	Unary       = ir.Unary
	Binary      = ir.Binary
	IsNull      = ir.IsNull
	Call        = ir.Call
	CallArg     = ir.CallArg
	FString     = ir.FString
	FStringPart = ir.FStringPart
	Array       = ir.Array
	Tuple       = ir.Tuple
	TupleField  = ir.TupleField
	Range       = ir.Range
	RowRef      = ir.RowRef
	EnumRef     = ir.EnumRef
	Case        = ir.Case
	CaseBranch  = ir.CaseBranch
)

// IR transform types re-exported from ir.
type (
	Transform       = ir.Transform
	Select          = ir.Select
	Filter          = ir.Filter
	Derive          = ir.Derive
	Take            = ir.Take
	Sort            = ir.Sort
	Join            = ir.Join
	Aggregate       = ir.Aggregate
	Group           = ir.Group
	SetOp           = ir.SetOp
	Window          = ir.Window
	SearchTransform = ir.SearchTransform
	SearchWeight    = ir.SearchWeight
)

// Join side constants re-exported from ir.
const (
	JoinInner = ir.JoinInner
	JoinLeft  = ir.JoinLeft
	JoinRight = ir.JoinRight
	JoinFull  = ir.JoinFull
	JoinSemi  = ir.JoinSemi
	JoinAnti  = ir.JoinAnti
)

// Window frame types re-exported from ir.
type (
	WindowFrame     = ir.WindowFrame
	WindowFrameKind = ir.WindowFrameKind
)

const (
	FrameRows  = ir.FrameRows
	FrameRange = ir.FrameRange
)

// IR abstract types and constants re-exported from ir.
type Type = ir.Type

const (
	TypeUnknown   = ir.TypeUnknown
	TypeInt       = ir.TypeInt
	TypeFloat     = ir.TypeFloat
	TypeText      = ir.TypeText
	TypeBool      = ir.TypeBool
	TypeDate      = ir.TypeDate
	TypeTime      = ir.TypeTime
	TypeTimestamp = ir.TypeTimestamp
	TypeArray     = ir.TypeArray
	TypeTuple     = ir.TypeTuple
	TypeRange     = ir.TypeRange
	TypeNull      = ir.TypeNull
	TypeUUID      = ir.TypeUUID
	TypeJSON      = ir.TypeJSON
	TypeBlob      = ir.TypeBlob
	TypeEnum      = ir.TypeEnum
	TypeComposite = ir.TypeComposite
)

// Re-exported front-end limits from sema.
const (
	MaxColumns          = sema.MaxColumns
	MaxEnumMembers      = sema.MaxEnumMembers
	MaxIndexKeys        = sema.MaxIndexKeys
	MaxInlineExpansions = sema.MaxInlineExpansions
	MaxExpandedASTNodes = sema.MaxExpandedASTNodes
)

// Sentinel errors re-exported from sema/format for backend callers.
var (
	ErrNotDDL                = format.ErrNotDDL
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
