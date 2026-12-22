// Package db provides the internal database engine coordinator, canonical error
// taxonomy, and 100%-page-accounting structural database verification.
package db

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/fts"
	"ghala.dev/internal/ftsindex"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
)

// Canonical sentinel errors surfaced by internal/db and aliased by package ghala.
var (
	ErrLocked = errors.New(
		"db: database is locked by another writer or process; retry, increase busy timeout, or use a read-only transaction",
	)
	ErrReadOnly             = errors.New("db: database or transaction is read-only")
	ErrClosed               = errors.New("db: database or transaction is closed")
	ErrCorrupt              = errors.New("db: database file or page structure is corrupt")
	ErrUnsupportedFormat    = errors.New("db: unsupported database format, WAL version, or compatibility flags")
	ErrInvalidKey           = errors.New("db: invalid or missing encryption key")
	ErrKeyRotationRequired  = errors.New("db: encrypted page write budget exhausted; vacuum required")
	ErrUniqueViolation      = errors.New("db: unique constraint violation")
	ErrForeignKeyViolation  = errors.New("db: foreign key constraint violation")
	ErrCheckViolation       = errors.New("db: check constraint violation")
	ErrNotNullViolation     = errors.New("db: not-null constraint violation")
	ErrMemoryLimitExceeded  = errors.New("db: work memory limit exceeded")
	ErrBufferPoolExhausted  = errors.New("db: buffer pool exhausted; all frames pinned")
	ErrWALSizeLimitExceeded = errors.New("db: WAL size limit exceeded")
	ErrIndexKeyTooLarge     = errors.New("db: index key exceeds maximum byte length")
	ErrValueTooLarge        = errors.New("db: value exceeds maximum byte length")
	ErrNotFound             = errors.New("db: object or key not found")
	ErrAlreadyExists        = errors.New("db: object already exists")
	ErrInvalidArgument      = errors.New("db: invalid argument")
	ErrTxState              = errors.New("db: invalid transaction state")
	ErrUnimplemented        = errors.New("db: not yet implemented")
)

var canonicalSentinels = []error{
	ErrLocked,
	ErrReadOnly,
	ErrClosed,
	ErrCorrupt,
	ErrUnsupportedFormat,
	ErrInvalidKey,
	ErrKeyRotationRequired,
	ErrUniqueViolation,
	ErrForeignKeyViolation,
	ErrCheckViolation,
	ErrNotNullViolation,
	ErrMemoryLimitExceeded,
	ErrBufferPoolExhausted,
	ErrWALSizeLimitExceeded,
	ErrIndexKeyTooLarge,
	ErrValueTooLarge,
	ErrNotFound,
	ErrAlreadyExists,
	ErrInvalidArgument,
	ErrTxState,
	ErrUnimplemented,
}

var highPrioritySentinels = []error{
	ErrCorrupt,
	ErrUnsupportedFormat,
	ErrClosed,
	ErrLocked,
	ErrInvalidKey,
	ErrKeyRotationRequired,
	ErrReadOnly,
	ErrMemoryLimitExceeded,
	ErrBufferPoolExhausted,
	ErrWALSizeLimitExceeded,
	ErrTxState,
	ErrUnimplemented,
}

func isHighPrioritySentinel(err error) bool {
	for _, s := range highPrioritySentinels {
		if errors.Is(err, s) {
			return true
		}
	}
	return false
}

// SyntaxError describes a PRQL lexical or parser syntax error with source location context.
type SyntaxError struct {
	Line    int
	Column  int
	Message string
	Source  string
	Err     error
}

// Error implements error.
func (e *SyntaxError) Error() string {
	if e.Line > 0 && e.Column > 0 {
		return fmt.Sprintf("syntax error at line %d, column %d: %s", e.Line, e.Column, e.Message)
	}
	if e.Message != "" {
		return "syntax error: " + e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "syntax error"
}

// Unwrap returns the underlying cause error.
func (e *SyntaxError) Unwrap() error {
	return e.Err
}

// SemanticError describes a PRQL semantic or planning diagnostic error.
type SemanticError struct {
	Message string
	Source  string
	Err     error
}

// Error implements error.
func (e *SemanticError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "semantic error"
}

// Unwrap returns the underlying cause error.
func (e *SemanticError) Unwrap() error {
	return e.Err
}

type canonicalError struct {
	sentinel error
	cause    error
}

func (e *canonicalError) Error() string {
	if errors.Is(e.sentinel, ErrLocked) {
		if errors.Is(e.cause, vfs.ErrLocked) {
			return fmt.Sprintf(
				"%s; open with --read-only / WithReadOnly(true) or snapshot via Backup (%v)",
				e.sentinel.Error(),
				e.cause,
			)
		}
		return fmt.Sprintf("%s (%v)", e.sentinel.Error(), e.cause)
	}
	return fmt.Sprintf("%s: %v", e.sentinel.Error(), e.cause)
}

func (e *canonicalError) Unwrap() []error {
	return []error{e.sentinel, e.cause}
}

type errMappingRule struct {
	canonical error
	targets   []error
}

var errorMappingTable = []errMappingRule{
	{
		canonical: ErrLocked,
		targets:   []error{vfs.ErrLocked, pager.ErrBusy},
	},
	{
		canonical: ErrInvalidKey,
		targets:   []error{page.ErrInvalidKey},
	},
	{
		canonical: ErrKeyRotationRequired,
		targets:   []error{page.ErrKeyRotationRequired},
	},
	{
		canonical: ErrReadOnly,
		targets:   []error{vfs.ErrReadOnly, pager.ErrReadOnly},
	},
	{
		canonical: ErrClosed,
		targets:   []error{vfs.ErrClosed, pager.ErrClosed, btree.ErrCursorClosed},
	},
	{
		canonical: ErrUnsupportedFormat,
		targets: []error{
			page.ErrUnsupportedFormat,
			page.ErrUnsupportedWAL,
			record.ErrUnsupportedRecordVersion,
		},
	},
	{
		canonical: ErrCorrupt,
		targets: []error{
			vfs.ErrShortRead,
			vfs.ErrShortWrite,
			page.ErrInvalidMagic,
			page.ErrCorruptSuperblock,
			page.ErrCorruptPage,
			page.ErrInvalidPageID,
			page.ErrInvalidPageKind,
			page.ErrCorruptWAL,
			page.ErrCounterExhausted,
			pager.ErrCorruptWAL,
			pager.ErrWALMismatch,
			pager.ErrCorruptFreeList,
			pager.ErrPagerBroken,
			pager.ErrCounterExhausted,
			pager.ErrDoubleFree,
			record.ErrCorruptRecord,
			record.ErrCorruptToast,
			record.ErrCorruptKey,
			btree.ErrCorruptTree,
			btree.ErrDepthExceeded,
			catalog.ErrCorruptCatalog,
			ftsindex.ErrCorruptIndex,
			jsonb.ErrInvalidJSONB,
		},
	},
	{
		canonical: ErrUniqueViolation,
		targets:   []error{stmt.ErrUniqueViolation, btree.ErrDuplicateKey},
	},
	{
		canonical: ErrForeignKeyViolation,
		targets:   []error{stmt.ErrForeignKeyViolation},
	},
	{
		canonical: ErrCheckViolation,
		targets:   []error{stmt.ErrCheckViolation},
	},
	{
		canonical: ErrNotNullViolation,
		targets:   []error{stmt.ErrNotNullViolation, record.ErrNullConstraint},
	},
	{
		canonical: ErrMemoryLimitExceeded,
		targets:   []error{eval.ErrMemoryLimitExceeded},
	},
	{
		canonical: ErrBufferPoolExhausted,
		targets:   []error{pager.ErrBufferPoolExhausted},
	},
	{
		canonical: ErrWALSizeLimitExceeded,
		targets:   []error{pager.ErrWALSizeLimitExceeded},
	},
	{
		canonical: ErrIndexKeyTooLarge,
		targets:   []error{record.ErrIndexKeyTooLarge},
	},
	{
		canonical: ErrValueTooLarge,
		targets: []error{
			record.ErrValueTooLarge,
			record.ErrStructTooLarge,
			btree.ErrValueTooLarge,
			jsonb.ErrVarLengthTooLarge,
		},
	},
	{
		canonical: ErrTxState,
		targets: []error{
			pager.ErrTxClosed,
			pager.ErrTxActive,
			pager.ErrNoSuchSavepoint,
			pager.ErrPinnedPages,
			stmt.ErrStalePlan,
		},
	},
	{
		canonical: ErrNotFound,
		targets: []error{
			vfs.ErrNotExist,
			catalog.ErrNotFound,
			plan.ErrNotFound,
			btree.ErrKeyNotFound,
			jsonb.ErrKeyNotFound,
		},
	},
	{
		canonical: ErrAlreadyExists,
		targets: []error{
			vfs.ErrExist,
			catalog.ErrAlreadyExists,
			prql.ErrDuplicateName,
		},
	},
	{
		canonical: ErrUnimplemented,
		targets: []error{
			prql.ErrUnimplemented,
			plan.ErrUnsupported,
			stmt.ErrUnimplemented,
			eval.ErrUnimplemented,
		},
	},
	{
		canonical: ErrInvalidArgument,
		targets: []error{
			vfs.ErrInvalidOptions,
			vfs.ErrInvalidOffset,
			vfs.ErrInvalidSize,
			vfs.ErrNoSpace,
			vfs.ErrIsDir,
			vfs.ErrNotDir,
			vfs.ErrNotSupported,
			page.ErrInvalidReserve,
			pager.ErrInvalidPageID,
			pager.ErrDatabaseFull,
			record.ErrTypeMismatch,
			record.ErrTooManyColumns,
			record.ErrSchemaMismatch,
			record.ErrInvalidColumnIndex,
			record.ErrInvalidArgument,
			record.ErrInvalidUTF8,
			record.ErrInvalidJSONB,
			record.ErrValueOutOfRange,
			record.ErrStructDepthExceeded,
			record.ErrToastInStruct,
			record.ErrInvalidKeySpec,
			record.ErrUnsupportedKeyType,
			btree.ErrInvalidArgument,
			catalog.ErrInvalidArgument,
			catalog.ErrInvalidSchema,
			catalog.ErrTypeCycle,
			catalog.ErrDependency,
			catalog.ErrSequenceOverflow,
			plan.ErrInvalidPlan,
			plan.ErrCyclicPlan,
			eval.ErrInvalidArgument,
			eval.ErrRowOutOfBounds,
			eval.ErrDivisionByZero,
			eval.ErrOverflow,
			eval.ErrEvalDepth,
			eval.ErrNonConstant,
			fts.ErrInvalidUTF8,
			fts.ErrInvalidTokenizer,
			fts.ErrInvalidQuery,
			fts.ErrInvalidMode,
			fts.ErrInvalidRegex,
			fts.ErrInvalidWeights,
			ftsindex.ErrInvalidArgument,
			ftsindex.ErrInvalidUTF8,
			stmt.ErrInvalidArgument,
			stmt.ErrNoRecords,
			stmt.ErrConstraintViolation,
			jsonb.ErrInvalidJSON,
			jsonb.ErrIndexOutOfBounds,
			jsonb.ErrNotAnObject,
			jsonb.ErrNotAnArray,
			jsonb.ErrBufferTooSmall,
			jsonb.ErrInvalidUTF8,
			jsonb.ErrInvalidJSONPath,
			ir.ErrNotDDL,
			prql.ErrEnumMemberLimit,
			prql.ErrEnumValueOutOfRange,
			prql.ErrUnknownFunction,
			prql.ErrNotTransform,
			prql.ErrTransformAsValue,
			prql.ErrPipelineSource,
			prql.ErrInvalidPipeline,
			prql.ErrInvalidRelation,
			prql.ErrUnknownField,
			prql.ErrFieldNotFound,
			prql.ErrColumnNotFound,
			prql.ErrAmbiguousColumn,
			prql.ErrInvalidQualifier,
			prql.ErrUnsupportedColumnType,
			prql.ErrNotQuery,
			prql.ErrTypeMismatch,
			prql.ErrColumnLimitExceeded,
			prql.ErrInvalidArgument,
			prql.ErrInvalidLiteral,
		},
	},
}

func hasCanonicalSentinel(err error) bool {
	for _, s := range canonicalSentinels {
		if errors.Is(err, s) {
			return true
		}
	}
	return false
}

// NormalizeError maps storage, record, catalog, planner, execution, and PRQL errors
// onto canonical db.Err* sentinels while preserving underlying causes for errors.Is.
func NormalizeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if synErr, ok := errors.AsType[*SyntaxError](err); ok && synErr != nil {
		return err
	}
	if semErr, ok := errors.AsType[*SemanticError](err); ok && semErr != nil {
		return err
	}
	if hasCanonicalSentinel(err) {
		return err
	}

	for _, rule := range errorMappingTable {
		for _, target := range rule.targets {
			if errors.Is(err, target) {
				return &canonicalError{sentinel: rule.canonical, cause: err}
			}
		}
	}

	if syn := tryParseSyntaxError(err, ""); syn != nil {
		return syn
	}
	if isSemanticError(err) {
		return &SemanticError{
			Message: err.Error(),
			Err:     &canonicalError{sentinel: ErrInvalidArgument, cause: err},
		}
	}
	return err
}

// redactedErrorCategory maps an error to a static canonical category string
// (never returning raw user literals or bound parameter values) for logs.
func redactedErrorCategory(err error) string {
	if err == nil {
		return ""
	}
	norm := NormalizeError(err)
	if errors.Is(norm, context.Canceled) {
		return "context canceled"
	}
	if errors.Is(norm, context.DeadlineExceeded) {
		return "context deadline exceeded"
	}
	if synErr, ok := errors.AsType[*SyntaxError](norm); ok && synErr != nil {
		return fmt.Sprintf("syntax error at line %d, column %d", synErr.Line, synErr.Column)
	}
	if semErr, ok := errors.AsType[*SemanticError](norm); ok && semErr != nil {
		for _, s := range canonicalSentinels {
			if !errors.Is(s, ErrInvalidArgument) && errors.Is(norm, s) {
				return s.Error()
			}
		}
		return "semantic error"
	}
	for _, s := range canonicalSentinels {
		if errors.Is(norm, s) {
			return s.Error()
		}
	}
	return "execution error"
}

// NormalizeQueryError maps errors produced while parsing, lowering, or planning source text
// into *SyntaxError, *SemanticError, or canonical db.Err* sentinels.
func NormalizeQueryError(err error, source string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	norm := NormalizeError(err)
	if isHighPrioritySentinel(norm) {
		return norm
	}
	if synErr, ok := errors.AsType[*SyntaxError](err); ok && synErr != nil {
		return err
	}
	if semErr, ok := errors.AsType[*SemanticError](err); ok && semErr != nil {
		return err
	}
	if !hasCanonicalSentinel(norm) {
		if syn := tryParseSyntaxError(err, source); syn != nil {
			return syn
		}
	}
	if synErr, ok := errors.AsType[*SyntaxError](norm); ok && synErr != nil {
		if synErr.Source == "" && source != "" {
			cp := *synErr
			cp.Source = source
			return &cp
		}
		return synErr
	}
	if semErr, ok := errors.AsType[*SemanticError](norm); ok && semErr != nil {
		if semErr.Source == "" && source != "" {
			cp := *semErr
			cp.Source = source
			return &cp
		}
		return semErr
	}
	if isSemanticError(err) || errors.Is(norm, ErrNotFound) || errors.Is(norm, ErrAlreadyExists) {
		return &SemanticError{
			Message: err.Error(),
			Source:  source,
			Err:     norm,
		}
	}
	return norm
}

var lexerSyntaxSentinels = []error{
	prql.ErrUnterminatedString,
	prql.ErrUnterminatedQuotedIdent,
	prql.ErrInvalidDate,
	prql.ErrInvalidEscape,
	prql.ErrInputTooLarge,
	prql.ErrIdentTooLong,
	prql.ErrEmptyIdent,
	prql.ErrInvalidBlob,
	prql.ErrUnsupportedSyntax,
	prql.ErrInvalidUTF8,
}

func tryParseSyntaxError(err error, source string) *SyntaxError {
	msg := err.Error()
	const prefix = "syntax error at line "
	if rest, ok := strings.CutPrefix(msg, prefix); ok {
		if linePart, afterCol, ok := strings.Cut(rest, ", column "); ok {
			lineNum, lerr := strconv.Atoi(linePart)
			if colPart, errMsg, ok := strings.Cut(afterCol, ": "); lerr == nil && ok && lineNum > 0 {
				colNum, cerr := strconv.Atoi(colPart)
				if cerr == nil && colNum > 0 {
					return &SyntaxError{
						Line:    lineNum,
						Column:  colNum,
						Message: errMsg,
						Source:  source,
						Err:     &canonicalError{sentinel: ErrInvalidArgument, cause: err},
					}
				}
			}
		}
	}
	for _, target := range lexerSyntaxSentinels {
		if errors.Is(err, target) {
			return &SyntaxError{
				Line:    1,
				Column:  1,
				Message: msg,
				Source:  source,
				Err:     &canonicalError{sentinel: ErrInvalidArgument, cause: err},
			}
		}
	}
	if strings.HasPrefix(msg, "prql: unclosed '") ||
		strings.HasPrefix(msg, "prql: unexpected closing '") ||
		strings.HasPrefix(msg, "prql: mismatched '") {
		return &SyntaxError{
			Line:    1,
			Column:  1,
			Message: msg,
			Source:  source,
			Err:     &canonicalError{sentinel: ErrInvalidArgument, cause: err},
		}
	}
	return nil
}

var semanticSentinels = []error{
	prql.ErrEnumMemberLimit,
	prql.ErrEnumValueOutOfRange,
	prql.ErrUnknownFunction,
	prql.ErrNotTransform,
	prql.ErrTransformAsValue,
	prql.ErrPipelineSource,
	prql.ErrInvalidPipeline,
	prql.ErrInvalidRelation,
	prql.ErrUnknownField,
	prql.ErrFieldNotFound,
	prql.ErrColumnNotFound,
	prql.ErrAmbiguousColumn,
	prql.ErrInvalidQualifier,
	prql.ErrUnsupportedColumnType,
	prql.ErrNotQuery,
	prql.ErrTypeMismatch,
	prql.ErrColumnLimitExceeded,
	prql.ErrDuplicateName,
	prql.ErrInvalidArgument,
	prql.ErrInvalidLiteral,
	plan.ErrInvalidPlan,
	plan.ErrCyclicPlan,
	plan.ErrNotFound,
}

func isSemanticError(err error) bool {
	for _, target := range semanticSentinels {
		if errors.Is(err, target) {
			return true
		}
	}
	return strings.Contains(err.Error(), "sema: ")
}
