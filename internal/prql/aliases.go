package prql

import (
	"github.com/dgathogo/zenithdb/internal/prql/ir"
	"github.com/dgathogo/zenithdb/internal/prql/sema"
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
	AlterTableStmt  = ir.AlterTableStmt
	CreateIndexStmt = ir.CreateIndexStmt
	DropStmt        = ir.DropStmt
	InsertStmt      = ir.InsertStmt
	ConflictClause  = ir.ConflictClause
	UpdateStmt      = ir.UpdateStmt
	DeleteStmt      = ir.DeleteStmt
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
	Transform = ir.Transform
	Select    = ir.Select
	Filter    = ir.Filter
	Derive    = ir.Derive
	Take      = ir.Take
	Sort      = ir.Sort
	Join      = ir.Join
	Aggregate = ir.Aggregate
	Group     = ir.Group
	SetOp     = ir.SetOp
	Window    = ir.Window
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

// Sentinel errors re-exported from sema for backend callers.
var (
	ErrUnimplemented         = sema.ErrUnimplemented
	ErrEnumMemberLimit       = sema.ErrEnumMemberLimit
	ErrEnumValueOutOfRange   = sema.ErrEnumValueOutOfRange
	ErrUnknownField          = sema.ErrUnknownField
	ErrFieldNotFound         = sema.ErrFieldNotFound
	ErrColumnNotFound        = sema.ErrColumnNotFound
	ErrUnsupportedColumnType = sema.ErrUnsupportedColumnType
	ErrNotQuery              = sema.ErrNotQuery
	ErrTypeMismatch          = sema.ErrTypeMismatch
)
