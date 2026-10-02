package prql

import (
	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/parser"
	"github.com/dgathogo/zenithdb/internal/prql/token"
)

// Lexical tokens and positions.
type (
	Token     = token.Token
	TokenType = token.Type
	Pos       = token.Pos
)

// TokenType constants.
const (
	TokenEOF         = token.TokenEOF
	TokenIllegal     = token.TokenIllegal
	TokenNewline     = token.TokenNewline
	TokenIdentifier  = token.TokenIdentifier
	TokenKeyword     = token.TokenKeyword
	TokenString      = token.TokenString
	TokenNumber      = token.TokenNumber
	TokenDate        = token.TokenDate
	TokenQuotedIdent = token.TokenQuotedIdent
	TokenParam       = token.TokenParam
	TokenFString     = token.TokenFString
	TokenSString     = token.TokenSString
	TokenPipe        = token.TokenPipe
	TokenLBrack      = token.TokenLBrack
	TokenRBrack      = token.TokenRBrack
	TokenLBrace      = token.TokenLBrace
	TokenRBrace      = token.TokenRBrace
	TokenLParen      = token.TokenLParen
	TokenRParen      = token.TokenRParen
	TokenColon       = token.TokenColon
	TokenComma       = token.TokenComma
	TokenDot         = token.TokenDot
	TokenRange       = token.TokenRange
	TokenEq          = token.TokenEq
	TokenNeq         = token.TokenNeq
	TokenLt          = token.TokenLt
	TokenLte         = token.TokenLte
	TokenGt          = token.TokenGt
	TokenGte         = token.TokenGte
	TokenAssign      = token.TokenAssign
	TokenPlus        = token.TokenPlus
	TokenMinus       = token.TokenMinus
	TokenStar        = token.TokenStar
	TokenSlash       = token.TokenSlash
	TokenPercent     = token.TokenPercent
	TokenIntDiv      = token.TokenIntDiv
	TokenPow         = token.TokenPow
	TokenAnd         = token.TokenAnd
	TokenOr          = token.TokenOr
	TokenNot         = token.TokenNot
	TokenCoalesce    = token.TokenCoalesce
	TokenRegex       = token.TokenRegex
	TokenArrow       = token.TokenArrow
	TokenFatArrow    = token.TokenFatArrow
)

// AST core interfaces.
type (
	Node      = ast.Node
	Expr      = ast.Expr
	Statement = ast.Statement
)

// AST expression nodes.
type (
	IdentExpr       = ast.IdentExpr
	LiteralExpr     = ast.LiteralExpr
	ParamExpr       = ast.ParamExpr
	UnaryExpr       = ast.UnaryExpr
	BinaryExpr      = ast.BinaryExpr
	FieldAccessExpr = ast.FieldAccessExpr
	CallExpr        = ast.CallExpr
	CallArg         = ast.CallArg
	FStringExpr     = ast.FStringExpr
	FStringPart     = ast.FStringPart
	SStringExpr     = ast.SStringExpr
	ArrayExpr       = ast.ArrayExpr
	TupleExpr       = ast.TupleExpr
	TupleField      = ast.TupleField
	RangeExpr       = ast.RangeExpr
	CaseExpr        = ast.CaseExpr
	CaseBranch      = ast.CaseBranch
	IntoExpr        = ast.IntoExpr
	FuncExpr        = ast.FuncExpr
	FuncParam       = ast.FuncParam
)

// AST type expressions.
type (
	TypeExpr       = ast.TypeExpr
	NamedType      = ast.NamedType
	ArrayType      = ast.ArrayType
	TupleType      = ast.TupleType
	TypeTupleField = ast.TypeTupleField
	FuncType       = ast.FuncType
	TypeAnnotation = ast.TypeAnnotation
)

// AST declaration nodes.
type (
	LetStmt      = ast.LetStmt
	FuncStmt     = ast.FuncStmt
	ModuleStmt   = ast.ModuleStmt
	ImportStmt   = ast.ImportStmt
	InternalStmt = ast.InternalStmt
)

// AST pipeline nodes.
type (
	PipelineStmt = ast.PipelineStmt
	Assignment   = ast.Assignment
)

// AST DDL nodes.
type (
	CreateEnumStmt  = ast.CreateEnumStmt
	EnumMember      = ast.EnumMember
	TypeField       = ast.TypeField
	CreateTypeStmt  = ast.CreateTypeStmt
	ColumnDef       = ast.ColumnDef
	CreateTableStmt = ast.CreateTableStmt
	CreateIndexStmt = ast.CreateIndexStmt
	DropTableStmt   = ast.DropTableStmt
	DropIndexStmt   = ast.DropIndexStmt
	DropTypeStmt    = ast.DropTypeStmt
	DropEnumStmt    = ast.DropEnumStmt
)

// AST DML nodes.
type (
	RowValue   = ast.RowValue
	InsertStmt = ast.InsertStmt
	UpdateStmt = ast.UpdateStmt
	DeleteStmt = ast.DeleteStmt
)

// AST administrative nodes.
type (
	CheckpointStmt = ast.CheckpointStmt
	FlushStmt      = ast.FlushStmt
	BeginStmt      = ast.BeginStmt
	CommitStmt     = ast.CommitStmt
	RollbackStmt   = ast.RollbackStmt
)

// ParseError records the position and description of a syntax error.
type ParseError = parser.ParseError
