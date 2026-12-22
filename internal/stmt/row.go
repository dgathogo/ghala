package stmt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

type stmtFolder struct{}

func (stmtFolder) FoldConst(expr ir.Expr) (record.Value, bool, error) {
	return eval.FoldConstant(expr)
}

func prqlTypeToRecordType(t ir.Type) (record.Type, bool) {
	if t == ir.TypeTuple {
		return 0, false
	}
	rt := eval.IRTypeToRecordType(t)
	if !rt.ValidColumnType() {
		return 0, false
	}
	return rt, true
}

func evalAssignExpr(
	st *execState,
	cat *catalog.Catalog,
	expr ir.Expr,
	targetType ir.Type,
	targetTypeName string,
	targetNullable bool,
	ectx *eval.EvalContext,
) (record.Value, error) {
	return evalAssignExprWithEval(st, cat, expr, nil, targetType, targetTypeName, targetNullable, ectx)
}

func evalAssignExprWithEval(
	st *execState,
	cat *catalog.Catalog,
	expr ir.Expr,
	preEval *eval.ExprEvaluator,
	targetType ir.Type,
	targetTypeName string,
	targetNullable bool,
	ectx *eval.EvalContext,
) (record.Value, error) {
	if targetType == ir.TypeComposite {
		if tup, ok := expr.(*ir.Tuple); ok {
			return evalTupleForComposite(st, cat, tup, targetTypeName, ectx)
		}
	}
	var (
		val record.Value
		err error
	)
	switch ex := expr.(type) {
	case *ir.Param:
		var params eval.Params
		if ectx != nil {
			params = ectx.Params
		}
		val, err = eval.EvalParam(ex, params)
	case *ir.Literal:
		val, err = eval.EvalLiteral(ex)
	default:
		if preEval != nil {
			val, err = preEval.EvalRow(ectx)
		} else {
			val, err = eval.EvalScalar(expr, ectx)
		}
	}
	if err != nil {
		return record.Value{}, err
	}
	return coerceAndValidateValue(cat, val, targetType, targetTypeName, targetNullable)
}

func evalTupleForComposite(
	st *execState,
	cat *catalog.Catalog,
	tup *ir.Tuple,
	compName string,
	ectx *eval.EvalContext,
) (record.Value, error) {
	comp, ok := cat.Type(compName)
	if !ok {
		return record.Value{}, fmt.Errorf("%w: unknown composite type %q", catalog.ErrInvalidSchema, compName)
	}
	fields := make([]record.Value, len(comp.Fields))
	for i := range fields {
		fields[i] = record.NullValue()
	}
	seen := make([]bool, len(comp.Fields))

	for i, tf := range tup.Fields {
		targetIdx := -1
		if tf.Name != "" {
			for j, cf := range comp.Fields {
				if strings.EqualFold(cf.Name, tf.Name) {
					targetIdx = j
					break
				}
			}
			if targetIdx < 0 {
				return record.Value{}, fmt.Errorf(
					"%w: field %q not found in %q",
					prql.ErrUnknownField,
					tf.Name,
					comp.Name,
				)
			}
		} else {
			if i >= len(comp.Fields) {
				return record.Value{}, fmt.Errorf(
					"%w: positional tuple field %d out of range for %q",
					record.ErrSchemaMismatch,
					i,
					comp.Name,
				)
			}
			targetIdx = i
		}
		if seen[targetIdx] {
			return record.Value{}, fmt.Errorf(
				"%w: duplicate field %q in %q",
				prql.ErrDuplicateName,
				comp.Fields[targetIdx].Name,
				comp.Name,
			)
		}
		seen[targetIdx] = true

		cf := comp.Fields[targetIdx]
		fv, err := evalAssignExpr(st, cat, tf.Value, cf.Type, cf.TypeName, true, ectx)
		if err != nil {
			return record.Value{}, err
		}
		fields[targetIdx] = fv
	}
	return record.StructValue(fields), nil
}

func coerceAndValidateValue(
	cat *catalog.Catalog,
	val record.Value,
	targetType ir.Type,
	targetTypeName string,
	nullable bool,
) (record.Value, error) {
	if val.IsNull() {
		if !nullable {
			return record.Value{}, ErrNotNullViolation
		}
		return record.NullValue(), nil
	}
	if val.IsToast() {
		return record.Value{}, fmt.Errorf("%w: unexpected TOAST pointer", record.ErrInvalidArgument)
	}
	recType, ok := prqlTypeToRecordType(targetType)
	if !ok {
		return record.Value{}, fmt.Errorf("%w: unsupported column type %s", record.ErrTypeMismatch, targetType)
	}

	switch recType {
	case record.TypeFloat:
		if val.Type() == record.TypeInt {
			val = record.FloatValue(float64(val.Int64()))
		}
	case record.TypeDate:
		if val.Type() == record.TypeText {
			d, err := parseDateText(val.Text())
			if err != nil {
				return record.Value{}, err
			}
			val = d
		} else if val.Type() == record.TypeTimestamp {
			sec, _ := val.Timestamp()
			days := record.FloorDivInt64(sec, 86_400)
			if days < math.MinInt32 || days > math.MaxInt32 {
				return record.Value{}, record.ErrValueOutOfRange
			}
			val = record.DateValue(int32(days))
		}
	case record.TypeTime:
		if val.Type() == record.TypeText {
			tm, err := parseTimeText(val.Text())
			if err != nil {
				return record.Value{}, err
			}
			val = tm
		}
	case record.TypeTimestamp:
		if val.Type() == record.TypeText {
			ts, err := parseTimestampText(val.Text())
			if err != nil {
				return record.Value{}, err
			}
			val = ts
		} else if val.Type() == record.TypeDate {
			ts, err := record.TimestampValue(int64(val.DateDays())*86_400, 0)
			if err != nil {
				return record.Value{}, err
			}
			val = ts
		}
	case record.TypeUUID:
		if val.Type() == record.TypeText {
			u, err := parseUUIDText(val.Text())
			if err != nil {
				return record.Value{}, err
			}
			val = u
		}
	case record.TypeJSON:
		if val.Type() == record.TypeText {
			jv, err := record.JSONTextValue([]byte(val.Text()))
			if err != nil {
				return record.Value{}, err
			}
			val = jv
		}
	case record.TypeEnum:
		if val.Type() != record.TypeEnum {
			return record.Value{}, fmt.Errorf(
				"%w: got %s, want enum %s",
				record.ErrTypeMismatch,
				val.Type(),
				targetTypeName,
			)
		}
		if et, ok := cat.Enum(targetTypeName); ok {
			ord := int64(val.Enum())
			validMember := false
			for _, m := range et.Members {
				if m.Value == ord {
					validMember = true
					break
				}
			}
			if !validMember {
				return record.Value{}, fmt.Errorf(
					"%w: invalid enum ordinal %d for %s",
					record.ErrValueOutOfRange,
					ord,
					targetTypeName,
				)
			}
		}
	case record.TypeStruct:
		if val.Type() != record.TypeStruct {
			return record.Value{}, fmt.Errorf(
				"%w: got %s, want composite %s",
				record.ErrTypeMismatch,
				val.Type(),
				targetTypeName,
			)
		}
		comp, ok := cat.Type(targetTypeName)
		if !ok {
			return record.Value{}, fmt.Errorf("%w: unknown composite type %q", catalog.ErrInvalidSchema, targetTypeName)
		}
		inFields := val.StructFields()
		if len(inFields) != len(comp.Fields) {
			return record.Value{}, fmt.Errorf(
				"%w: struct field count %d != %d for %s",
				record.ErrSchemaMismatch,
				len(inFields),
				len(comp.Fields),
				comp.Name,
			)
		}
		outFields := make([]record.Value, len(comp.Fields))
		for i, cf := range comp.Fields {
			fv, err := coerceAndValidateValue(cat, inFields[i], cf.Type, cf.TypeName, true)
			if err != nil {
				return record.Value{}, err
			}
			outFields[i] = fv
		}
		return record.StructValue(outFields), nil
	}

	if val.Type() != recType {
		return record.Value{}, fmt.Errorf("%w: got %s, want %s", record.ErrTypeMismatch, val.Type(), recType)
	}
	if recType == record.TypeText && !utf8.ValidString(val.Text()) {
		return record.Value{}, record.ErrInvalidUTF8
	}
	return val, nil
}

func wrapRecordParseErr(err error) error {
	if errors.Is(err, record.ErrInvalidArgument) {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return err
}

func parseDateText(s string) (record.Value, error) {
	v, err := record.ParseDate(strings.TrimSpace(s))
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseTimeText(s string) (record.Value, error) {
	v, err := record.ParseTime(strings.TrimSpace(s))
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseTimestampText(s string) (record.Value, error) {
	v, err := record.ParseTimestampLiteral(strings.TrimSpace(s))
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

func parseUUIDText(s string) (record.Value, error) {
	v, err := record.ParseUUID(strings.TrimSpace(s))
	if err != nil {
		return record.Value{}, wrapRecordParseErr(err)
	}
	return v, nil
}

// resolveColumnTarget resolves discrete assignment segments to a top-level column index
// and remaining nested composite field path (empty for top-level assignment).
func resolveColumnTarget(tbl *catalog.TableDef, segs []string, fallbackName string) (int, []string, error) {
	if len(segs) == 0 {
		if fallbackName == "" {
			return -1, nil, fmt.Errorf("%w: empty assignment target", ErrInvalidArgument)
		}
		segs = []string{fallbackName}
	}
	// Exact full-name match first (supports quoted column names containing dots).
	if len(segs) == 1 {
		if _, idx, ok := tbl.Column(segs[0]); ok {
			return idx, nil, nil
		}
		return -1, nil, fmt.Errorf("%w: column %s.%s", catalog.ErrNotFound, tbl.Name, segs[0])
	}
	if _, idx, ok := tbl.Column(strings.Join(segs, ".")); ok {
		return idx, nil, nil
	}
	if _, idx, ok := tbl.Column(segs[0]); ok {
		return idx, segs[1:], nil
	}
	return -1, nil, fmt.Errorf("%w: column %s.%s", catalog.ErrNotFound, tbl.Name, segs[0])
}

// resolveSourceColumnTarget resolves a pipeline output column name/segments against
// destination table columns, stripping a leading source/alias qualifier when segs[0] is not a column on tbl.
func resolveSourceColumnTarget(tbl *catalog.TableDef, segs []string, fallbackName string) (int, []string, error) {
	if colIdx, path, err := resolveColumnTarget(tbl, segs, fallbackName); err == nil {
		return colIdx, path, nil
	}
	if len(segs) > 1 {
		if _, _, isTopCol := tbl.Column(segs[0]); !isTopCol {
			return resolveColumnTarget(tbl, segs[1:], "")
		}
	}
	return resolveColumnTarget(tbl, segs, fallbackName)
}

func applyAssignmentToRow(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	row []record.Value,
	segs []string,
	fallbackName string,
	expr ir.Expr,
	rawVal *record.Value,
	ectx *eval.EvalContext,
) (func(), error) {
	colIdx, fieldPath, err := resolveColumnTarget(tbl, segs, fallbackName)
	if err != nil {
		return nil, err
	}
	return applyResolvedAssignmentToRow(st, cat, tbl, row, colIdx, fieldPath, expr, nil, rawVal, ectx)
}

func detoastValueBudgeted(
	ctx context.Context,
	rw pager.PageReadWriter,
	mem *eval.MemoryAccount,
	col record.ColumnSpec,
	val record.Value,
	maxValBytes uint32,
) (record.Value, int64, error) {
	if !val.IsToast() {
		return val, 0, nil
	}
	ptr := val.Toast()
	if err := record.ValidateToastPointer(ptr); err != nil {
		return record.Value{}, 0, err
	}
	effMax := maxValBytes
	if effMax == 0 {
		effMax = record.DefaultMaxValueBytes
	}
	if ptr.TotalByteLen > effMax {
		return record.Value{}, 0, fmt.Errorf("%w: TOAST value %d exceeds limit %d",
			record.ErrValueTooLarge, ptr.TotalByteLen, effMax)
	}
	if col.Type == record.TypeStruct && ptr.TotalByteLen > uint32(record.MaxStructBytes) {
		return record.Value{}, 0, fmt.Errorf("%w: TOAST struct %d exceeds limit %d",
			record.ErrStructTooLarge, ptr.TotalByteLen, record.MaxStructBytes)
	}
	est := int64(ptr.TotalByteLen)
	var reserved int64
	if mem != nil && est > 0 {
		if err := mem.Reserve(est); err != nil {
			return record.Value{}, 0, err
		}
		reserved = est
	}
	resolved, err := record.DetoastValue(ctx, rw, col, val, maxValBytes)
	if err != nil {
		if mem != nil && reserved > 0 {
			mem.Release(reserved)
		}
		return record.Value{}, 0, err
	}
	return resolved, reserved, nil
}

func applyResolvedAssignmentToRow(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	row []record.Value,
	colIdx int,
	fieldPath []string,
	expr ir.Expr,
	preEval *eval.ExprEvaluator,
	rawVal *record.Value,
	ectx *eval.EvalContext,
) (func(), error) {
	col := tbl.Columns[colIdx]
	if len(fieldPath) == 0 {
		var (
			val record.Value
			err error
		)
		if rawVal != nil {
			val, err = coerceAndValidateValue(cat, *rawVal, col.Type, col.TypeName, col.Nullable)
		} else {
			val, err = evalAssignExprWithEval(st, cat, expr, preEval, col.Type, col.TypeName, col.Nullable, ectx)
		}
		if err != nil {
			return nil, err
		}
		row[colIdx] = val
		return nil, nil
	}

	if col.Type != ir.TypeComposite {
		return nil, fmt.Errorf("%w: column %s.%s is not composite", record.ErrTypeMismatch, tbl.Name, col.Name)
	}
	baseVal := row[colIdx]
	var relBase func()
	if baseVal.IsToast() {
		colSpec := tbl.RecordSchema().Column(colIdx)
		var (
			res int64
			err error
		)
		baseVal, res, err = detoastValueBudgeted(st.ctx, st.sctx.RW, st.mem, colSpec, baseVal, st.maxValueBytes)
		if err != nil {
			return nil, err
		}
		if res > 0 && st.mem != nil {
			rem := res
			relBase = func() {
				if rem > 0 {
					st.mem.Release(rem)
					rem = 0
				}
			}
		}
	}
	updated, err := setCompositePath(st, cat, baseVal, col.TypeName, fieldPath, expr, rawVal, ectx)
	if err != nil {
		if relBase != nil {
			relBase()
		}
		return nil, err
	}
	row[colIdx] = updated
	return relBase, nil
}

func setCompositePath(
	st *execState,
	cat *catalog.Catalog,
	curVal record.Value,
	compName string,
	path []string,
	expr ir.Expr,
	rawVal *record.Value,
	ectx *eval.EvalContext,
) (record.Value, error) {
	comp, ok := cat.Type(compName)
	if !ok {
		return record.Value{}, fmt.Errorf("%w: unknown composite type %q", catalog.ErrInvalidSchema, compName)
	}
	var fields []record.Value
	if curVal.IsNull() {
		fields = make([]record.Value, len(comp.Fields))
		for i := range fields {
			fields[i] = record.NullValue()
		}
	} else {
		if curVal.Type() != record.TypeStruct || len(curVal.StructFields()) != len(comp.Fields) {
			return record.Value{}, fmt.Errorf("%w: invalid struct value for %q", record.ErrSchemaMismatch, comp.Name)
		}
		fields = append([]record.Value(nil), curVal.StructFields()...)
	}

	fieldIdx := -1
	for i, cf := range comp.Fields {
		if strings.EqualFold(cf.Name, path[0]) {
			fieldIdx = i
			break
		}
	}
	if fieldIdx < 0 {
		return record.Value{}, fmt.Errorf("%w: field %q not found in %q", prql.ErrUnknownField, path[0], comp.Name)
	}
	cf := comp.Fields[fieldIdx]
	if len(path) == 1 {
		var fv record.Value
		var err error
		if rawVal != nil {
			fv, err = coerceAndValidateValue(cat, *rawVal, cf.Type, cf.TypeName, true)
		} else {
			fv, err = evalAssignExpr(st, cat, expr, cf.Type, cf.TypeName, true, ectx)
		}
		if err != nil {
			return record.Value{}, err
		}
		fields[fieldIdx] = fv
		return record.StructValue(fields), nil
	}
	if cf.Type != ir.TypeComposite {
		return record.Value{}, fmt.Errorf(
			"%w: field %s.%s is not composite",
			record.ErrTypeMismatch,
			comp.Name,
			cf.Name,
		)
	}
	sub, err := setCompositePath(st, cat, fields[fieldIdx], cf.TypeName, path[1:], expr, rawVal, ectx)
	if err != nil {
		return record.Value{}, err
	}
	fields[fieldIdx] = sub
	return record.StructValue(fields), nil
}

func detoastSliceIfReferenced(
	ctx context.Context,
	rw pager.PageReadWriter,
	mem *eval.MemoryAccount,
	schema *record.Schema,
	vals []record.Value,
	exprs []ir.Expr,
	maxValBytes uint32,
) ([]record.Value, func(), error) {
	noop := func() {}
	if len(exprs) == 0 {
		return vals, noop, nil
	}
	hasAnyToast := false
	for _, v := range vals {
		if v.IsToast() {
			hasAnyToast = true
			break
		}
	}
	if !hasAnyToast {
		return vals, noop, nil
	}

	needed := make([]bool, len(vals))
	needAll := false
	for _, ex := range exprs {
		collectReferencedCols(ex, needed, &needAll)
	}
	var reserved int64
	release := func() {
		if mem != nil && reserved > 0 {
			mem.Release(reserved)
			reserved = 0
		}
	}
	out := append([]record.Value(nil), vals...)
	for i := range out {
		if !out[i].IsToast() || (!needAll && !needed[i]) {
			continue
		}
		resolved, res, err := detoastValueBudgeted(ctx, rw, mem, schema.Column(i), out[i], maxValBytes)
		if err != nil {
			release()
			return nil, noop, err
		}
		reserved += res
		out[i] = resolved
	}
	return out, release, nil
}

func collectReferencedCols(expr ir.Expr, needed []bool, needAll *bool) {
	if expr == nil || *needAll {
		return
	}
	switch ex := expr.(type) {
	case *ir.Literal, *ir.BlobLit, *ir.EnumRef, *ir.Param:
		return
	case *ir.ColumnRef:
		if ex.Index >= 0 && ex.Index < len(needed) {
			needed[ex.Index] = true
		} else {
			*needAll = true
		}
	case *ir.ExcludedRef, *ir.RowRef:
		*needAll = true
	case *ir.Unary:
		collectReferencedCols(ex.Expr, needed, needAll)
	case *ir.IsNull:
		collectReferencedCols(ex.Expr, needed, needAll)
	case *ir.Binary:
		collectReferencedCols(ex.Left, needed, needAll)
		collectReferencedCols(ex.Right, needed, needAll)
	case *ir.Call:
		for _, a := range ex.Args {
			collectReferencedCols(a.Value, needed, needAll)
		}
	case *ir.FString:
		for _, p := range ex.Parts {
			collectReferencedCols(p.Expr, needed, needAll)
		}
	case *ir.Array:
		for _, it := range ex.Items {
			collectReferencedCols(it, needed, needAll)
		}
	case *ir.Tuple:
		for _, f := range ex.Fields {
			collectReferencedCols(f.Value, needed, needAll)
		}
	case *ir.Range:
		collectReferencedCols(ex.Start, needed, needAll)
		collectReferencedCols(ex.End, needed, needAll)
	case *ir.Case:
		for _, br := range ex.Branches {
			collectReferencedCols(br.Condition, needed, needAll)
			collectReferencedCols(br.Value, needed, needAll)
		}
	default:
		*needAll = true
	}
}

func detoastSingleCol(
	ctx context.Context,
	rw pager.PageReadWriter,
	mem *eval.MemoryAccount,
	schema *record.Schema,
	colIdx int,
	val record.Value,
	maxValBytes uint32,
) (record.Value, func(), error) {
	noop := func() {}
	if !val.IsToast() {
		return val, noop, nil
	}
	resolved, res, err := detoastValueBudgeted(ctx, rw, mem, schema.Column(colIdx), val, maxValBytes)
	if err != nil {
		return record.Value{}, noop, err
	}
	if res == 0 || mem == nil {
		return resolved, noop, nil
	}
	rem := res
	return resolved, func() {
		if rem > 0 {
			mem.Release(rem)
			rem = 0
		}
	}, nil
}

func extractIndexKeyAndInclude(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []ir.Column,
	idx *catalog.IndexDef,
	vals []record.Value,
) (keyBytes []byte, hasNull bool, includeBytes []byte, err error) {
	return extractIndexKeyAndIncludeInto(st, cat, tbl, tablePRQL, idx, vals, nil, nil)
}

func extractIndexKeyAndIncludeInto(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []ir.Column,
	idx *catalog.IndexDef,
	vals []record.Value,
	keyDst []byte,
	incDst []byte,
) (keyBytes []byte, hasNull bool, includeBytes []byte, err error) {
	recSchema := tbl.RecordSchema()
	var stackSpecs [4]record.KeyColumnSpec
	var stackKeyVals [4]record.Value
	var specs []record.KeyColumnSpec
	var keyVals []record.Value
	if len(idx.Keys) <= len(stackSpecs) {
		specs = stackSpecs[:len(idx.Keys)]
		keyVals = stackKeyVals[:len(idx.Keys)]
	} else {
		specs = make([]record.KeyColumnSpec, len(idx.Keys))
		keyVals = make([]record.Value, len(idx.Keys))
	}

	var (
		detoastedRow        []record.Value
		releaseDetoastedRow func()
		keyReleases         []func()
		incReleases         []func()
	)
	defer func() {
		for _, fn := range incReleases {
			fn()
		}
		for _, fn := range keyReleases {
			fn()
		}
		if releaseDetoastedRow != nil {
			releaseDetoastedRow()
		}
	}()

	for i, k := range idx.Keys {
		if k.Expr != nil {
			if detoastedRow == nil {
				exprs := make([]ir.Expr, 0, len(idx.Keys))
				for _, ik := range idx.Keys {
					if ik.Expr != nil {
						exprs = append(exprs, ik.Expr)
					}
				}
				dr, rel, derr := detoastSliceIfReferenced(
					st.ctx, st.sctx.RW, st.mem, recSchema, vals, exprs, st.maxValueBytes,
				)
				if derr != nil {
					return nil, false, nil, derr
				}
				releaseDetoastedRow = rel
				detoastedRow = dr
			}
			ev, kerr := eval.NewExprEvaluator(k.Expr, columnTypesFromPRQL(cat, tablePRQL), tablePRQL)
			if kerr != nil {
				return nil, false, nil, kerr
			}
			ectx := &eval.EvalContext{
				Row:              eval.SliceRowView(detoastedRow),
				Now:              st.now,
				HasNow:           true,
				Schema:           tablePRQL,
				DisallowVolatile: true,
			}
			kv, kerr := ev.EvalRow(ectx)
			if kerr != nil {
				return nil, false, nil, kerr
			}
			ct := ev.OutputType()
			rt := ct.Type
			if !rt.ValidColumnType() {
				specs[i] = record.KeyColumnSpec{Dynamic: true}
			} else {
				specs[i] = record.KeyColumnSpec{Type: rt, EnumID: ct.EnumID}
			}
			keyVals[i] = kv
			if kv.IsNull() {
				hasNull = true
			}
			continue
		}

		segs := k.Segments
		if len(segs) == 0 {
			segs = []string{k.ColumnName}
		}
		colDef, colIdx, ok := tbl.Column(segs[0])
		if !ok {
			return nil, false, nil, fmt.Errorf(
				"%w: index %q column %q not found",
				catalog.ErrNotFound,
				idx.Name,
				segs[0],
			)
		}
		cv := vals[colIdx]
		if cv.IsToast() {
			var (
				relCV func()
				derr  error
			)
			cv, relCV, derr = detoastSingleCol(
				st.ctx, st.sctx.RW, st.mem, recSchema, colIdx, cv, st.maxValueBytes,
			)
			if derr != nil {
				return nil, false, nil, derr
			}
			if relCV != nil {
				keyReleases = append(keyReleases, relCV)
			}
		}
		leafType, leafEnumID, leafVal, lerr := walkCompositeKeyField(cat, colDef, cv, segs[1:])
		if lerr != nil {
			return nil, false, nil, lerr
		}
		specs[i] = record.KeyColumnSpec{Type: leafType, EnumID: leafEnumID}
		keyVals[i] = leafVal
		if leafVal.IsNull() {
			hasNull = true
		}
	}

	keyBytes, err = record.EncodeKey(keyDst[:0], specs, keyVals)
	if err != nil {
		return nil, false, nil, err
	}

	if len(idx.Include) > 0 {
		var stackIncSpecs [4]record.ColumnSpec
		var stackIncVals [4]record.Value
		var incSpecs []record.ColumnSpec
		var incVals []record.Value
		if len(idx.Include) <= len(stackIncSpecs) {
			incSpecs = stackIncSpecs[:len(idx.Include)]
			incVals = stackIncVals[:len(idx.Include)]
		} else {
			incSpecs = make([]record.ColumnSpec, len(idx.Include))
			incVals = make([]record.Value, len(idx.Include))
		}
		for i, incName := range idx.Include {
			_, colIdx, ok := tbl.Column(incName)
			if !ok {
				return nil, false, nil, fmt.Errorf(
					"%w: index %q include %q not found",
					catalog.ErrNotFound,
					idx.Name,
					incName,
				)
			}
			incSpecs[i] = recSchema.Column(colIdx)
			iv := vals[colIdx]
			if iv.IsToast() {
				var (
					relIV func()
					derr  error
				)
				iv, relIV, derr = detoastSingleCol(
					st.ctx, st.sctx.RW, st.mem, recSchema, colIdx, iv, st.maxValueBytes,
				)
				if derr != nil {
					return nil, false, nil, derr
				}
				if relIV != nil {
					incReleases = append(incReleases, relIV)
				}
			}
			incVals[i] = iv
		}
		incSchema, serr := record.NewSchema(incSpecs)
		if serr != nil {
			return nil, false, nil, serr
		}
		includeBytes, err = record.EncodeRow(incDst[:0], incSchema, incVals)
		if err != nil {
			return nil, false, nil, err
		}
	}

	return keyBytes, hasNull, includeBytes, nil
}

func walkCompositeKeyField(
	cat *catalog.Catalog,
	topCol catalog.ColumnDef,
	val record.Value,
	path []string,
) (record.Type, int, record.Value, error) {
	curType := topCol.Type
	curTypeName := topCol.TypeName
	curEnumID := topCol.EnumID
	curVal := val

	for _, seg := range path {
		comp, ok := cat.Type(curTypeName)
		if !ok {
			return 0, 0, record.Value{}, fmt.Errorf(
				"%w: unknown composite type %q",
				catalog.ErrInvalidSchema,
				curTypeName,
			)
		}
		fieldIdx := -1
		for i, cf := range comp.Fields {
			if strings.EqualFold(cf.Name, seg) {
				fieldIdx = i
				break
			}
		}
		if fieldIdx < 0 {
			return 0, 0, record.Value{}, fmt.Errorf(
				"%w: field %q not found in %q",
				prql.ErrUnknownField,
				seg,
				comp.Name,
			)
		}
		cf := comp.Fields[fieldIdx]
		curType = cf.Type
		curTypeName = cf.TypeName
		curEnumID = cf.EnumID
		if !curVal.IsNull() {
			fields := curVal.StructFields()
			if fieldIdx >= len(fields) {
				return 0, 0, record.Value{}, record.ErrSchemaMismatch
			}
			curVal = fields[fieldIdx]
		}
	}
	rt, ok := prqlTypeToRecordType(curType)
	if !ok {
		return 0, 0, record.Value{}, fmt.Errorf("%w: non-keyable type %s", record.ErrTypeMismatch, curType)
	}
	return rt, curEnumID, curVal, nil
}

func freeReplacedToastPointers(
	ctx context.Context,
	rw pager.PageReadWriter,
	schema *record.Schema,
	oldRowBytes, newRowBytes []byte,
) error {
	oldToasts, err := record.InspectToastPointers(oldRowBytes, schema)
	if err != nil {
		return err
	}
	if len(oldToasts) == 0 {
		return nil
	}
	newToasts, err := record.InspectToastPointers(newRowBytes, schema)
	if err != nil {
		return err
	}
	for _, oldTC := range oldToasts {
		stillReferenced := false
		for _, newTC := range newToasts {
			if oldTC.ColIdx == newTC.ColIdx && oldTC.Pointer == newTC.Pointer {
				stillReferenced = true
				break
			}
		}
		if !stillReferenced {
			if err := record.FreeToast(ctx, rw, oldTC.Pointer); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Materialized WorkMem-bounded Returning Operator
// ---------------------------------------------------------------------------

type returningDynState struct {
	dynamic  bool
	children []returningDynState
}

type returningBuilder struct {
	st           *execState
	assigns      []ir.Assignment
	evals        []*eval.ExprEvaluator
	inPRQL       []ir.Column
	outSchema    []eval.ColumnType
	dyn          []returningDynState
	rows         [][]record.Value
	rowsReserved int64
	chunks       []*eval.Chunk
}

func newReturningBuilder(
	st *execState,
	assigns []ir.Assignment,
	inPRQL []ir.Column,
) (*returningBuilder, error) {
	if len(assigns) == 0 {
		return nil, nil
	}
	inTypes := columnTypesFromPRQL(st.sctx.WCat.Current(), inPRQL)
	evals := make([]*eval.ExprEvaluator, len(assigns))
	outSchema := make([]eval.ColumnType, len(assigns))
	dyn := make([]returningDynState, len(assigns))
	for i, a := range assigns {
		ev, err := eval.NewExprEvaluator(a.Value, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		evals[i] = ev
		ct, ds := sanitizeReturningType(ev.OutputType())
		dyn[i] = ds
		outSchema[i] = ct
	}
	return &returningBuilder{
		st:        st,
		assigns:   assigns,
		evals:     evals,
		inPRQL:    inPRQL,
		outSchema: outSchema,
		dyn:       dyn,
	}, nil
}

func estimateReturningRowBytes(row []record.Value) int64 {
	total := int64(len(row)) * recordValueSlotBytes
	for _, v := range row {
		total += estimateValueHeapBytes(v)
	}
	return total
}

func (rb *returningBuilder) addRow(rowVals []record.Value) error {
	ectx := &eval.EvalContext{
		Row:    eval.SliceRowView(rowVals),
		Params: rb.st.sctx.Params,
		Now:    rb.st.now,
		HasNow: true,
		Schema: rb.inPRQL,
		Mem:    rb.st.mem,
	}
	outRow := make([]record.Value, len(rb.assigns))
	for i := range rb.assigns {
		v, err := rb.evals[i].EvalRow(ectx)
		if err != nil {
			return err
		}
		if !v.IsNull() {
			changed, widened := mergeReturningValueType(&rb.outSchema[i], &rb.dyn[i], v)
			if changed {
				if widened {
					for _, r := range rb.rows {
						if !r[i].IsNull() {
							r[i], _ = widenReturningValue(r[i], rb.outSchema[i])
						}
					}
				}
				if err := rb.rebuildFlushedChunks(i, widened); err != nil {
					return err
				}
			}
			v, _ = widenReturningValue(v, rb.outSchema[i])
		}
		outRow[i] = v
	}
	rowBytes := estimateReturningRowBytes(outRow)
	if err := rb.st.mem.Reserve(rowBytes); err != nil {
		return err
	}
	rb.rowsReserved += rowBytes
	rb.rows = append(rb.rows, outRow)
	if len(rb.rows) >= eval.DefaultBatchSize {
		return rb.flushBatch()
	}
	return nil
}

func (rb *returningBuilder) rebuildFlushedChunks(colIdx int, widened bool) error {
	for ci, ch := range rb.chunks {
		if err := rb.st.ctx.Err(); err != nil {
			return err
		}
		n := ch.LogicalLen()
		newCh, err := eval.NewChunk(rb.outSchema, n, rb.st.mem)
		if err != nil {
			return err
		}
		tmp := make([]record.Value, len(rb.outSchema))
		for r := range n {
			if r&1023 == 0 {
				if err := rb.st.ctx.Err(); err != nil {
					newCh.Close()
					return err
				}
			}
			if err := ch.GetRow(r, tmp); err != nil {
				newCh.Close()
				return err
			}
			if widened && !tmp[colIdx].IsNull() {
				tmp[colIdx], _ = widenReturningValue(tmp[colIdx], rb.outSchema[colIdx])
			}
			if err := newCh.AppendRow(tmp); err != nil {
				newCh.Close()
				return err
			}
		}
		ch.Close()
		rb.chunks[ci] = newCh
	}
	return nil
}

func (rb *returningBuilder) flushBatch() error {
	if len(rb.rows) == 0 {
		return nil
	}
	ch, err := eval.NewChunk(rb.outSchema, len(rb.rows), rb.st.mem)
	if err != nil {
		return err
	}
	for _, r := range rb.rows {
		if err := ch.AppendRow(r); err != nil {
			ch.Close()
			return err
		}
	}
	rb.chunks = append(rb.chunks, ch)
	clear(rb.rows)
	rb.rows = rb.rows[:0]
	if rb.rowsReserved > 0 {
		rb.st.mem.Release(rb.rowsReserved)
		rb.rowsReserved = 0
	}
	return nil
}

func (rb *returningBuilder) build() (exec.Operator, error) {
	if err := rb.flushBatch(); err != nil {
		rb.close()
		return nil, err
	}
	op := &returningOp{
		schema: rb.outSchema,
		chunks: rb.chunks,
	}
	rb.chunks = nil
	return op, nil
}

func (rb *returningBuilder) close() {
	for _, ch := range rb.chunks {
		ch.Close()
	}
	rb.chunks = nil
	clear(rb.rows)
	rb.rows = nil
	if rb.rowsReserved > 0 {
		rb.st.mem.Release(rb.rowsReserved)
		rb.rowsReserved = 0
	}
}

type returningOp struct {
	schema []eval.ColumnType
	chunks []*eval.Chunk
	idx    int
	opened bool
	closed bool
	stats  exec.OperatorStats
}

func (o *returningOp) Open(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if o.closed {
		return fmt.Errorf("%w: returning operator is closed", ErrInvalidArgument)
	}
	o.idx = 0
	o.opened = true
	return nil
}

func (o *returningOp) Next(ctx context.Context) (*eval.Chunk, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if o.closed || !o.opened || o.idx >= len(o.chunks) {
		return nil, nil
	}
	ch := o.chunks[o.idx]
	o.idx++
	o.stats.RowsOut += int64(ch.LogicalLen())
	o.stats.ChunksOut++
	return ch, nil
}

func (o *returningOp) Close() error {
	if o.closed {
		return nil
	}
	for _, ch := range o.chunks {
		ch.Close()
	}
	o.chunks = nil
	o.closed = true
	return nil
}

func (o *returningOp) Schema() []eval.ColumnType {
	out := make([]eval.ColumnType, len(o.schema))
	copy(out, o.schema)
	return out
}

func (o *returningOp) Children() []exec.Operator { return nil }

func (o *returningOp) Explain() exec.ExplainNode {
	return exec.ExplainNode{Name: "Returning"}
}

func (o *returningOp) Stats() exec.OperatorStats { return o.stats }

func (o *returningOp) Rebind(params eval.Params) error {
	if len(params) > 0 {
		return fmt.Errorf("%w: returning operator cannot be rebound", ErrInvalidArgument)
	}
	o.idx = 0
	return nil
}

func columnTypesFromPRQL(cat *catalog.Catalog, cols []ir.Column) []eval.ColumnType {
	var resolveComposite func(string) ([]ir.Column, bool)
	if cat != nil {
		resolveComposite = cat.Composite
	}
	return eval.ColumnTypesFromPRQL(cols, resolveComposite)
}

func sanitizeReturningType(ct eval.ColumnType) (eval.ColumnType, returningDynState) {
	if ct.Type == record.TypeNull || !ct.Type.ValidColumnType() {
		return eval.ColumnType{Type: record.TypeBool, Nullable: true}, returningDynState{dynamic: true}
	}
	ds := returningDynState{}
	if ct.Type == record.TypeStruct {
		if len(ct.StructFields) == 0 {
			return eval.ColumnType{Type: record.TypeBool, Nullable: true}, returningDynState{dynamic: true}
		}
		outFields := make([]eval.ColumnType, len(ct.StructFields))
		children := make([]returningDynState, len(ct.StructFields))
		for i, sf := range ct.StructFields {
			outFields[i], children[i] = sanitizeReturningType(sf)
			if children[i].dynamic {
				ds.dynamic = true
			}
		}
		ct.StructFields = outFields
		ds.children = children
	}
	ct.Nullable = true
	return ct, ds
}

func mergeReturningValueType(ct *eval.ColumnType, ds *returningDynState, v record.Value) (changed, widened bool) {
	if v.IsNull() {
		return false, false
	}
	if ds.dynamic && len(ds.children) == 0 {
		newCT, newDS := columnTypeAndDynFromValue(v)
		if newCT.Type == ct.Type &&
			newCT.Nullable == ct.Nullable &&
			len(newCT.StructFields) == len(ct.StructFields) &&
			newDS.dynamic == ds.dynamic &&
			len(newDS.children) == len(ds.children) {
			return false, false
		}
		*ct = newCT
		*ds = newDS
		return true, false
	}
	if v.Type() == record.TypeFloat && ct.Type == record.TypeInt {
		ct.Type = record.TypeFloat
		return true, true
	}
	if v.Type() == record.TypeStruct && ct.Type == record.TypeStruct {
		fs := v.StructFields()
		if len(fs) == len(ct.StructFields) && len(fs) == len(ds.children) {
			anyDyn := false
			for i, f := range fs {
				c, w := mergeReturningValueType(&ct.StructFields[i], &ds.children[i], f)
				if c {
					changed = true
				}
				if w {
					widened = true
				}
				if ds.children[i].dynamic {
					anyDyn = true
				}
			}
			ds.dynamic = anyDyn
		}
	}
	return changed, widened
}

func widenReturningValue(v record.Value, target eval.ColumnType) (record.Value, bool) {
	if v.IsNull() {
		return v, false
	}
	if v.Type() == record.TypeInt && target.Type == record.TypeFloat {
		return record.FloatValue(float64(v.Int64())), true
	}
	if v.Type() == record.TypeStruct && target.Type == record.TypeStruct {
		fs := v.StructFields()
		if len(fs) != len(target.StructFields) {
			return v, false
		}
		var out []record.Value
		for i, f := range fs {
			wf, changed := widenReturningValue(f, target.StructFields[i])
			if changed {
				if out == nil {
					out = slices.Clone(fs)
				}
				out[i] = wf
			}
		}
		if out != nil {
			return record.StructValue(out), true
		}
	}
	return v, false
}

func columnTypeAndDynFromValue(v record.Value) (eval.ColumnType, returningDynState) {
	if v.IsNull() || !v.Type().ValidColumnType() {
		return eval.ColumnType{Type: record.TypeBool, Nullable: true}, returningDynState{dynamic: true}
	}
	if v.Type() == record.TypeStruct {
		fs := v.StructFields()
		if len(fs) == 0 {
			return eval.ColumnType{Type: record.TypeBool, Nullable: true}, returningDynState{dynamic: true}
		}
		sf := make([]eval.ColumnType, len(fs))
		children := make([]returningDynState, len(fs))
		anyDyn := false
		for i, f := range fs {
			sf[i], children[i] = columnTypeAndDynFromValue(f)
			if children[i].dynamic {
				anyDyn = true
			}
		}
		return eval.ColumnType{Type: record.TypeStruct, Nullable: true, StructFields: sf}, returningDynState{
			dynamic:  anyDyn,
			children: children,
		}
	}
	return eval.ColumnType{Type: v.Type(), Nullable: true}, returningDynState{}
}
