package stmt

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

type stmtFolder struct{}

func (stmtFolder) FoldConst(expr prql.Expr) (record.Value, bool, error) {
	return exec.FoldConstant(expr)
}

func tablePRQLColumns(cat *catalog.Catalog, tbl *catalog.TableDef) []prql.Column {
	if cols, err := cat.Schema(tbl.Name); err == nil {
		return cols
	}
	return nil
}

func prqlTypeToRecordType(t prql.Type) (record.Type, bool) {
	switch t {
	case prql.TypeBool:
		return record.TypeBool, true
	case prql.TypeInt:
		return record.TypeInt, true
	case prql.TypeFloat:
		return record.TypeFloat, true
	case prql.TypeText:
		return record.TypeText, true
	case prql.TypeBlob:
		return record.TypeBlob, true
	case prql.TypeDate:
		return record.TypeDate, true
	case prql.TypeTime:
		return record.TypeTime, true
	case prql.TypeTimestamp:
		return record.TypeTimestamp, true
	case prql.TypeUUID:
		return record.TypeUUID, true
	case prql.TypeEnum:
		return record.TypeEnum, true
	case prql.TypeJSON:
		return record.TypeJSON, true
	case prql.TypeComposite:
		return record.TypeStruct, true
	default:
		return 0, false
	}
}

func evalAssignExpr(
	st *execState,
	cat *catalog.Catalog,
	expr prql.Expr,
	targetType prql.Type,
	targetTypeName string,
	targetNullable bool,
	ectx *exec.EvalContext,
) (record.Value, error) {
	return evalAssignExprWithEval(st, cat, expr, nil, targetType, targetTypeName, targetNullable, ectx)
}

func evalAssignExprWithEval(
	st *execState,
	cat *catalog.Catalog,
	expr prql.Expr,
	preEval *exec.ExprEvaluator,
	targetType prql.Type,
	targetTypeName string,
	targetNullable bool,
	ectx *exec.EvalContext,
) (record.Value, error) {
	if targetType == prql.TypeComposite {
		if tup, ok := expr.(*prql.Tuple); ok {
			return evalTupleForComposite(st, cat, tup, targetTypeName, ectx)
		}
	}
	var (
		val record.Value
		err error
	)
	switch ex := expr.(type) {
	case *prql.Param:
		var params exec.Params
		if ectx != nil {
			params = ectx.Params
		}
		val, err = exec.EvalParam(ex, params)
	case *prql.Literal:
		val, err = exec.EvalLiteral(ex)
	default:
		if preEval != nil {
			val, err = preEval.EvalRow(ectx)
		} else {
			val, err = exec.EvalScalarWithContext(expr, ectx)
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
	tup *prql.Tuple,
	compName string,
	ectx *exec.EvalContext,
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
	targetType prql.Type,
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
			days := floorDiv(sec, 86_400)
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

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func parseDateText(s string) (record.Value, error) {
	trimmed := strings.TrimSpace(s)
	if t, err := time.Parse("2006-01-02", trimmed); err == nil {
		days := floorDiv(t.UTC().Unix(), 86_400)
		if days < math.MinInt32 || days > math.MaxInt32 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.DateValue(int32(days)), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		_, offsetSec := t.Zone()
		if offsetSec < -record.MaxTimezoneOffsetSec || offsetSec > record.MaxTimezoneOffsetSec {
			return record.Value{}, record.ErrValueOutOfRange
		}
		days := floorDiv(t.UTC().Unix(), 86_400)
		if days < math.MinInt32 || days > math.MaxInt32 {
			return record.Value{}, record.ErrValueOutOfRange
		}
		return record.DateValue(int32(days)), nil
	}
	return record.Value{}, fmt.Errorf("%w: invalid date %q", ErrInvalidArgument, s)
}

func parseTimeText(s string) (record.Value, error) {
	trimmed := strings.TrimSpace(s)
	for _, layout := range []string{"15:04:05.999999999", "15:04:05", "15:04"} {
		if t, err := time.Parse(layout, trimmed); err == nil {
			nanos := (int64(t.Hour())*3600+int64(t.Minute())*60+int64(t.Second()))*1_000_000_000 +
				int64(t.Nanosecond())
			return record.TimeValue(nanos)
		}
	}
	return record.Value{}, fmt.Errorf("%w: invalid time %q", ErrInvalidArgument, s)
}

func parseTimestampText(s string) (record.Value, error) {
	trimmed := strings.TrimSpace(s)
	if v, err := record.ParseTimestamp(trimmed); err == nil {
		return v, nil
	}
	if t, err := time.Parse("2006-01-02", trimmed); err == nil {
		utc := t.UTC()
		return record.TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, trimmed); err == nil {
			utc := t.UTC()
			return record.TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
		}
	}
	return record.Value{}, fmt.Errorf("%w: invalid timestamp %q", ErrInvalidArgument, s)
}

func parseUUIDText(s string) (record.Value, error) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) != 36 || trimmed[8] != '-' || trimmed[13] != '-' || trimmed[18] != '-' || trimmed[23] != '-' {
		return record.Value{}, fmt.Errorf("%w: invalid uuid %q", ErrInvalidArgument, s)
	}
	var raw [32]byte
	copy(raw[0:8], trimmed[0:8])
	copy(raw[8:12], trimmed[9:13])
	copy(raw[12:16], trimmed[14:18])
	copy(raw[16:20], trimmed[19:23])
	copy(raw[20:32], trimmed[24:36])
	var u [16]byte
	if _, err := hex.Decode(u[:], raw[:]); err != nil {
		return record.Value{}, fmt.Errorf("%w: invalid uuid %q: %w", ErrInvalidArgument, s, err)
	}
	return record.UUIDValue(u), nil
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
		return -1, nil, fmt.Errorf("%w: column %s.%s", ErrNotFound, tbl.Name, segs[0])
	}
	if _, idx, ok := tbl.Column(strings.Join(segs, ".")); ok {
		return idx, nil, nil
	}
	if _, idx, ok := tbl.Column(segs[0]); ok {
		return idx, segs[1:], nil
	}
	return -1, nil, fmt.Errorf("%w: column %s.%s", ErrNotFound, tbl.Name, segs[0])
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
	expr prql.Expr,
	rawVal *record.Value,
	ectx *exec.EvalContext,
) error {
	colIdx, fieldPath, err := resolveColumnTarget(tbl, segs, fallbackName)
	if err != nil {
		return err
	}
	return applyResolvedAssignmentToRow(st, cat, tbl, row, colIdx, fieldPath, expr, nil, rawVal, ectx)
}

func applyResolvedAssignmentToRow(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	row []record.Value,
	colIdx int,
	fieldPath []string,
	expr prql.Expr,
	preEval *exec.ExprEvaluator,
	rawVal *record.Value,
	ectx *exec.EvalContext,
) error {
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
			return err
		}
		row[colIdx] = val
		return nil
	}

	if col.Type != prql.TypeComposite {
		return fmt.Errorf("%w: column %s.%s is not composite", record.ErrTypeMismatch, tbl.Name, col.Name)
	}
	baseVal := row[colIdx]
	if baseVal.IsToast() {
		colSpec := tbl.RecordSchema().Column(colIdx)
		var err error
		baseVal, err = record.DetoastValue(st.ctx, st.sctx.RW, colSpec, baseVal, st.maxValueBytes)
		if err != nil {
			return err
		}
	}
	updated, err := setCompositePath(st, cat, baseVal, col.TypeName, fieldPath, expr, rawVal, ectx)
	if err != nil {
		return err
	}
	row[colIdx] = updated
	return nil
}

func setCompositePath(
	st *execState,
	cat *catalog.Catalog,
	curVal record.Value,
	compName string,
	path []string,
	expr prql.Expr,
	rawVal *record.Value,
	ectx *exec.EvalContext,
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
	if cf.Type != prql.TypeComposite {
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
	schema *record.Schema,
	vals []record.Value,
	exprs []prql.Expr,
	maxValBytes uint32,
) ([]record.Value, error) {
	hasAnyToast := false
	for _, v := range vals {
		if v.IsToast() {
			hasAnyToast = true
			break
		}
	}
	if !hasAnyToast {
		return vals, nil
	}

	needed := make([]bool, len(vals))
	needAll := false
	for _, ex := range exprs {
		collectReferencedCols(ex, needed, &needAll)
	}
	out := append([]record.Value(nil), vals...)
	for i := range out {
		if !out[i].IsToast() || (!needAll && !needed[i]) {
			continue
		}
		resolved, err := record.DetoastValue(ctx, rw, schema.Column(i), out[i], maxValBytes)
		if err != nil {
			return nil, err
		}
		out[i] = resolved
	}
	return out, nil
}

func collectReferencedCols(expr prql.Expr, needed []bool, needAll *bool) {
	if expr == nil || *needAll {
		return
	}
	switch ex := expr.(type) {
	case *prql.Literal, *prql.BlobLit, *prql.EnumRef, *prql.Param:
		return
	case *prql.ColumnRef:
		if ex.Index >= 0 && ex.Index < len(needed) {
			needed[ex.Index] = true
		} else {
			*needAll = true
		}
	case *prql.ExcludedRef, *prql.RowRef:
		*needAll = true
	case *prql.Unary:
		collectReferencedCols(ex.Expr, needed, needAll)
	case *prql.IsNull:
		collectReferencedCols(ex.Expr, needed, needAll)
	case *prql.Binary:
		collectReferencedCols(ex.Left, needed, needAll)
		collectReferencedCols(ex.Right, needed, needAll)
	case *prql.Call:
		for _, a := range ex.Args {
			collectReferencedCols(a.Value, needed, needAll)
		}
	case *prql.FString:
		for _, p := range ex.Parts {
			collectReferencedCols(p.Expr, needed, needAll)
		}
	case *prql.Array:
		for _, it := range ex.Items {
			collectReferencedCols(it, needed, needAll)
		}
	case *prql.Tuple:
		for _, f := range ex.Fields {
			collectReferencedCols(f.Value, needed, needAll)
		}
	case *prql.Range:
		collectReferencedCols(ex.Start, needed, needAll)
		collectReferencedCols(ex.End, needed, needAll)
	case *prql.Case:
		for _, br := range ex.Branches {
			collectReferencedCols(br.Condition, needed, needAll)
			collectReferencedCols(br.Value, needed, needAll)
		}
	default:
		*needAll = true
	}
}

func detoastAllRow(
	ctx context.Context,
	rw pager.PageReadWriter,
	schema *record.Schema,
	vals []record.Value,
	maxValBytes uint32,
) ([]record.Value, error) {
	hasToast := false
	for _, v := range vals {
		if v.IsToast() {
			hasToast = true
			break
		}
	}
	if !hasToast {
		return vals, nil
	}
	out := append([]record.Value(nil), vals...)
	for i := range out {
		if !out[i].IsToast() {
			continue
		}
		resolved, err := record.DetoastValue(ctx, rw, schema.Column(i), out[i], maxValBytes)
		if err != nil {
			return nil, err
		}
		out[i] = resolved
	}
	return out, nil
}

func detoastSingleCol(
	ctx context.Context,
	rw pager.PageReadWriter,
	schema *record.Schema,
	colIdx int,
	val record.Value,
	maxValBytes uint32,
) (record.Value, error) {
	if !val.IsToast() {
		return val, nil
	}
	return record.DetoastValue(ctx, rw, schema.Column(colIdx), val, maxValBytes)
}

func extractIndexKeyAndInclude(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []prql.Column,
	idx *catalog.IndexDef,
	vals []record.Value,
) (keyBytes []byte, hasNull bool, includeBytes []byte, err error) {
	return extractIndexKeyAndIncludeInto(st, cat, tbl, tablePRQL, idx, vals, nil, nil)
}

func extractIndexKeyAndIncludeInto(
	st *execState,
	cat *catalog.Catalog,
	tbl *catalog.TableDef,
	tablePRQL []prql.Column,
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

	var detoastedRow []record.Value
	getDetoastedRow := func() ([]record.Value, error) {
		if detoastedRow != nil {
			return detoastedRow, nil
		}
		exprs := make([]prql.Expr, 0, len(idx.Keys))
		for _, k := range idx.Keys {
			if k.Expr != nil {
				exprs = append(exprs, k.Expr)
			}
		}
		dr, derr := detoastSliceIfReferenced(st.ctx, st.sctx.RW, recSchema, vals, exprs, st.maxValueBytes)
		if derr != nil {
			return nil, derr
		}
		detoastedRow = dr
		return detoastedRow, nil
	}

	for i, k := range idx.Keys {
		if k.Expr != nil {
			dr, derr := getDetoastedRow()
			if derr != nil {
				return nil, false, nil, derr
			}
			ev, kerr := exec.NewExprEvaluatorWithSchema(k.Expr, columnTypesFromPRQL(cat, tablePRQL), tablePRQL)
			if kerr != nil {
				return nil, false, nil, kerr
			}
			ectx := &exec.EvalContext{
				Row:              exec.SliceRowView(dr),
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
			return nil, false, nil, fmt.Errorf("%w: index %q column %q not found", ErrNotFound, idx.Name, segs[0])
		}
		cv, derr := detoastSingleCol(st.ctx, st.sctx.RW, recSchema, colIdx, vals[colIdx], st.maxValueBytes)
		if derr != nil {
			return nil, false, nil, derr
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
		incSpecs := make([]record.ColumnSpec, len(idx.Include))
		incVals := make([]record.Value, len(idx.Include))
		for i, incName := range idx.Include {
			_, colIdx, ok := tbl.Column(incName)
			if !ok {
				return nil, false, nil, fmt.Errorf("%w: index %q include %q not found", ErrNotFound, idx.Name, incName)
			}
			incSpecs[i] = recSchema.Column(colIdx)
			iv, derr := detoastSingleCol(st.ctx, st.sctx.RW, recSchema, colIdx, vals[colIdx], st.maxValueBytes)
			if derr != nil {
				return nil, false, nil, derr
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

type returningBuilder struct {
	st        *execState
	assigns   []prql.Assignment
	evals     []*exec.ExprEvaluator
	inPRQL    []prql.Column
	outSchema []exec.ColumnType
	isDynamic []bool
	rows      [][]record.Value
	chunks    []*exec.Chunk
}

func newReturningBuilder(
	st *execState,
	assigns []prql.Assignment,
	inPRQL []prql.Column,
) (*returningBuilder, error) {
	if len(assigns) == 0 {
		return nil, nil
	}
	inTypes := columnTypesFromPRQL(st.sctx.WCat.Current(), inPRQL)
	evals := make([]*exec.ExprEvaluator, len(assigns))
	outSchema := make([]exec.ColumnType, len(assigns))
	isDynamic := make([]bool, len(assigns))
	for i, a := range assigns {
		ev, err := exec.NewExprEvaluatorWithSchema(a.Value, inTypes, inPRQL)
		if err != nil {
			return nil, err
		}
		evals[i] = ev
		ct, dyn := sanitizeReturningType(ev.OutputType())
		isDynamic[i] = dyn
		outSchema[i] = ct
	}
	return &returningBuilder{
		st:        st,
		assigns:   assigns,
		evals:     evals,
		inPRQL:    inPRQL,
		outSchema: outSchema,
		isDynamic: isDynamic,
	}, nil
}

func (rb *returningBuilder) addRow(rowVals []record.Value) error {
	ectx := &exec.EvalContext{
		Row:    exec.SliceRowView(rowVals),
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
			if rb.isDynamic[i] {
				oldType := rb.outSchema[i].Type
				rb.outSchema[i] = columnTypeFromValue(v)
				if isConcreteValue(v) {
					rb.isDynamic[i] = false
				}
				if err := rb.rebuildFlushedChunks(i, oldType); err != nil {
					return err
				}
			} else if v.Type() == record.TypeInt && rb.outSchema[i].Type == record.TypeFloat {
				v = record.FloatValue(float64(v.Int64()))
			} else if v.Type() == record.TypeFloat && rb.outSchema[i].Type == record.TypeInt {
				oldType := rb.outSchema[i].Type
				rb.outSchema[i].Type = record.TypeFloat
				for _, r := range rb.rows {
					if !r[i].IsNull() && r[i].Type() == record.TypeInt {
						r[i] = record.FloatValue(float64(r[i].Int64()))
					}
				}
				if err := rb.rebuildFlushedChunks(i, oldType); err != nil {
					return err
				}
			}
		}
		outRow[i] = v
	}
	rb.rows = append(rb.rows, outRow)
	if len(rb.rows) >= exec.DefaultBatchSize {
		return rb.flushBatch()
	}
	return nil
}

func (rb *returningBuilder) rebuildFlushedChunks(colIdx int, oldType record.Type) error {
	for ci, ch := range rb.chunks {
		n := ch.LogicalLen()
		newCh, err := exec.NewChunkWithMemory(rb.outSchema, n, rb.st.mem)
		if err != nil {
			return err
		}
		tmp := make([]record.Value, len(rb.outSchema))
		for r := range n {
			if err := ch.GetRow(r, tmp); err != nil {
				newCh.Close()
				return err
			}
			if !tmp[colIdx].IsNull() && oldType == record.TypeInt && rb.outSchema[colIdx].Type == record.TypeFloat {
				tmp[colIdx] = record.FloatValue(float64(tmp[colIdx].Int64()))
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
	ch, err := exec.NewChunkWithMemory(rb.outSchema, len(rb.rows), rb.st.mem)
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
	rb.rows = rb.rows[:0]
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
	rb.rows = nil
}

type returningOp struct {
	schema []exec.ColumnType
	chunks []*exec.Chunk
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

func (o *returningOp) Next(ctx context.Context) (*exec.Chunk, error) {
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

func (o *returningOp) Schema() []exec.ColumnType {
	out := make([]exec.ColumnType, len(o.schema))
	copy(out, o.schema)
	return out
}

func (o *returningOp) Children() []exec.Operator { return nil }

func (o *returningOp) Explain() exec.ExplainNode {
	return exec.ExplainNode{Name: "Returning"}
}

func (o *returningOp) Stats() exec.OperatorStats { return o.stats }

func (o *returningOp) Rebind(params exec.Params) error {
	if len(params) > 0 {
		return fmt.Errorf("%w: returning operator cannot be rebound", ErrInvalidArgument)
	}
	o.idx = 0
	return nil
}

func columnTypesFromPRQL(cat *catalog.Catalog, cols []prql.Column) []exec.ColumnType {
	out := make([]exec.ColumnType, len(cols))
	for i, c := range cols {
		out[i] = prqlColToExecType(cat, c)
	}
	return out
}

func prqlColToExecType(cat *catalog.Catalog, c prql.Column) exec.ColumnType {
	rt, ok := prqlTypeToRecordType(c.Type)
	if !ok {
		return exec.ColumnType{Type: record.TypeBool, Nullable: true}
	}
	if rt == record.TypeStruct {
		fields := c.Fields
		if len(fields) == 0 && c.TypeName != "" && cat != nil {
			if cf, ok := cat.Composite(c.TypeName); ok {
				fields = cf
			}
		}
		if len(fields) == 0 {
			return exec.ColumnType{Type: record.TypeBool, Nullable: true}
		}
		return exec.ColumnType{
			Type:         record.TypeStruct,
			Nullable:     true,
			StructFields: columnTypesFromPRQL(cat, fields),
		}
	}
	return exec.ColumnType{
		Type:     rt,
		Nullable: true,
		EnumID:   c.EnumID,
	}
}

func sanitizeReturningType(ct exec.ColumnType) (exec.ColumnType, bool) {
	if ct.Type == record.TypeNull || !ct.Type.ValidColumnType() {
		return exec.ColumnType{Type: record.TypeBool, Nullable: true}, true
	}
	dynamic := false
	if ct.Type == record.TypeStruct {
		outFields := make([]exec.ColumnType, len(ct.StructFields))
		for i, sf := range ct.StructFields {
			var sd bool
			outFields[i], sd = sanitizeReturningType(sf)
			if sd {
				dynamic = true
			}
		}
		ct.StructFields = outFields
	}
	ct.Nullable = true
	return ct, dynamic
}

func isConcreteValue(v record.Value) bool {
	if v.IsNull() {
		return false
	}
	if v.Type() == record.TypeStruct {
		for _, f := range v.StructFields() {
			if !isConcreteValue(f) {
				return false
			}
		}
	}
	return true
}

func columnTypeFromValue(v record.Value) exec.ColumnType {
	if v.IsNull() {
		return exec.ColumnType{Type: record.TypeBool, Nullable: true}
	}
	if v.Type() == record.TypeStruct {
		fs := v.StructFields()
		sf := make([]exec.ColumnType, len(fs))
		for i, f := range fs {
			sf[i] = columnTypeFromValue(f)
		}
		return exec.ColumnType{Type: record.TypeStruct, Nullable: true, StructFields: sf}
	}
	return exec.ColumnType{Type: v.Type(), Nullable: true}
}
