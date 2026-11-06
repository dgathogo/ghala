package sema

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
)

// resolveExternalSource lowers a pipeline whose head is a relation producer
// other than `from`. This slice implements `from_text` for inline CSV and JSON;
// the file-based `read_csv` / `read_json` readers are gated as unimplemented.
//
// The inline data is a compile-time constant, so it is parsed here into an
// ir.Relation and materialized by the existing values operator — no backend
// change is required. A file reader, by contrast, would need I/O the
// storage-free front-end cannot perform, so it stays gated.
func resolveExternalSource(
	call *ast.CallExpr,
	provider SchemaProvider,
	env *Env,
) (*ir.Pipeline, *scope, error) {
	fn, ok := lookupFunc(call.Func)
	if !ok {
		return nil, nil, unknownFunc(call.Func)
	}
	switch fn.Name {
	case "std.from_text":
		return resolveFromText(call, provider, env)
	case "std.read_csv", "std.read_json":
		return nil, nil, unimplemented(fn.Name + " (reads files; use from_text with inline data)")
	default:
		return nil, nil, unimplemented(fn.Name)
	}
}

// resolveFromText lowers `from_text format:<csv|json> "<data>"` into an inline
// relation.
func resolveFromText(
	call *ast.CallExpr,
	provider SchemaProvider,
	env *Env,
) (*ir.Pipeline, *scope, error) {
	format := ""
	data := ""
	haveData := false
	for i := range call.Args {
		a := &call.Args[i]
		switch a.Name {
		case "format":
			id, ok := a.Value.(*ast.IdentExpr)
			if !ok {
				return nil, nil, fmt.Errorf(
					"%w: from_text `format` must be an identifier (csv or json)",
					ErrInvalidArgument,
				)
			}
			format = strings.ToLower(id.Name)
		case "":
			s, ok := stringValue(a.Value)
			if !ok {
				return nil, nil, fmt.Errorf(
					"%w: from_text data must be a string literal",
					ErrInvalidArgument,
				)
			}
			if haveData {
				return nil, nil, fmt.Errorf("%w: from_text takes one data argument", ErrInvalidArgument)
			}
			data, haveData = s, true
		default:
			return nil, nil, fmt.Errorf("%w: unknown from_text parameter %q", ErrInvalidArgument, a.Name)
		}
	}
	if format == "" {
		return nil, nil, fmt.Errorf("%w: from_text requires `format`", ErrInvalidArgument)
	}
	if !haveData {
		return nil, nil, fmt.Errorf("%w: from_text requires a data string", ErrInvalidArgument)
	}

	var rel *ir.Relation
	var err error
	switch format {
	case "csv":
		rel, err = parseCSVRelation(data)
	case "json":
		rel, err = parseJSONRelation(data)
	default:
		return nil, nil, fmt.Errorf(
			"%w: unsupported from_text format %q (csv or json)",
			ErrInvalidArgument,
			format,
		)
	}
	if err != nil {
		return nil, nil, err
	}

	return &ir.Pipeline{Relation: rel, Columns: rel.Columns},
		&scope{provider: provider, env: env, columns: rel.Columns}, nil
}

// stringValue decodes a string literal expression to its value.
func stringValue(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.LiteralExpr)
	if !ok {
		return "", false
	}
	v, err := literal(lit)
	if err != nil {
		return "", false
	}
	l, ok := v.(*ir.Literal)
	if !ok {
		return "", false
	}
	s, ok := l.Value.(string)
	return s, ok
}

// parseCSVRelation parses a CSV document (first row is the header) into an
// inline relation, inferring each column's type from its values. An empty field
// is NULL.
func parseCSVRelation(text string) (*ir.Relation, error) {
	records, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%w: from_text csv: %w", ErrInvalidRelation, err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: from_text csv has no header row", ErrInvalidRelation)
	}
	header := records[0]
	rows := records[1:]

	types := make([]ir.Type, len(header))
	for i := range types {
		types[i] = ir.TypeInt
		seen := false
		for _, rec := range rows {
			if rec[i] == "" {
				continue
			}
			seen = true
			types[i] = inferScalarType(rec[i], types[i])
		}
		if !seen {
			types[i] = ir.TypeText
		}
	}

	rel := &ir.Relation{
		Columns: make([]ir.Column, len(header)),
		Rows:    make([][]ir.Expr, len(rows)),
	}
	for i, name := range header {
		rel.Columns[i] = ir.Column{Name: name, Type: types[i]}
	}
	for ri, rec := range rows {
		row := make([]ir.Expr, len(header))
		for ci := range header {
			v, err := csvValue(rec[ci], types[ci])
			if err != nil {
				return nil, fmt.Errorf(
					"%w: from_text csv row %d column %q: %w",
					ErrInvalidRelation, ri, header[ci], err,
				)
			}
			row[ci] = &ir.Literal{Value: v, Type: types[ci]}
		}
		rel.Rows[ri] = row
	}
	return rel, nil
}

// inferScalarType widens the running column type to accommodate s. The
// precedence is int > float > bool > text.
func inferScalarType(s string, cur ir.Type) ir.Type {
	if cur == ir.TypeText {
		return ir.TypeText
	}
	if cur == ir.TypeInt {
		if _, err := strconv.ParseInt(s, 10, 64); err == nil {
			return ir.TypeInt
		}
		cur = ir.TypeFloat
	}
	if cur == ir.TypeFloat {
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return ir.TypeFloat
		}
		cur = ir.TypeBool
	}
	if cur == ir.TypeBool {
		if _, err := strconv.ParseBool(s); err == nil {
			return ir.TypeBool
		}
	}
	return ir.TypeText
}

// csvValue decodes one CSV field to the column type; an empty field is NULL.
func csvValue(s string, typ ir.Type) (any, error) {
	if s == "" {
		return nil, nil
	}
	switch typ {
	case ir.TypeInt:
		return strconv.ParseInt(s, 10, 64)
	case ir.TypeFloat:
		return strconv.ParseFloat(s, 64)
	case ir.TypeBool:
		return strconv.ParseBool(s)
	default:
		return s, nil
	}
}

// parseJSONRelation parses a JSON array of objects into an inline relation.
// Columns appear in first-seen order across rows; a column's type is the union
// of its values' types, widened to text on a conflict.
func parseJSONRelation(text string) (*ir.Relation, error) {
	var raw []json.RawMessage
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%w: from_text json: %w", ErrInvalidRelation, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: from_text json array is empty", ErrInvalidRelation)
	}

	var order []string
	index := make(map[string]int)
	var types []ir.Type
	values := make([]map[string]any, len(raw))
	for ri, obj := range raw {
		keys, vals, err := decodeJSONObject(obj)
		if err != nil {
			return nil, fmt.Errorf("%w: from_text json row %d: %w", ErrInvalidRelation, ri, err)
		}
		values[ri] = vals
		for _, k := range keys {
			ci, ok := index[k]
			if !ok {
				ci = len(order)
				index[k] = ci
				order = append(order, k)
				types = append(types, ir.TypeUnknown)
			}
			vt, err := jsonValueType(vals[k])
			if err != nil {
				return nil, fmt.Errorf(
					"%w: from_text json column %q: %w", ErrInvalidRelation, k, err,
				)
			}
			types[ci] = combineJSONType(types[ci], vt)
		}
	}
	for i := range types {
		if types[i] == ir.TypeUnknown || types[i] == ir.TypeNull {
			types[i] = ir.TypeText
		}
	}

	rel := &ir.Relation{
		Columns: make([]ir.Column, len(order)),
		Rows:    make([][]ir.Expr, len(raw)),
	}
	for i, name := range order {
		rel.Columns[i] = ir.Column{Name: name, Type: types[i]}
	}
	for ri := range raw {
		row := make([]ir.Expr, len(order))
		for ci, name := range order {
			v, err := convertJSONValue(values[ri][name], types[ci])
			if err != nil {
				return nil, fmt.Errorf(
					"%w: from_text json row %d column %q: %w",
					ErrInvalidRelation, ri, name, err,
				)
			}
			row[ci] = &ir.Literal{Value: v, Type: types[ci]}
		}
		rel.Rows[ri] = row
	}
	return rel, nil
}

// decodeJSONObject decodes a JSON object preserving key order, with numbers as
// json.Number.
func decodeJSONObject(raw []byte) ([]string, map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, nil, errors.New("expected a JSON object")
	}
	var order []string
	vals := make(map[string]any)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		key, _ := keyTok.(string)
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		order = append(order, key)
		vals[key] = v
	}
	return order, vals, nil
}

// jsonValueType classifies a decoded JSON value. Nested objects and arrays are
// rejected: a nested value has no column encoding.
func jsonValueType(v any) (ir.Type, error) {
	switch x := v.(type) {
	case nil:
		return ir.TypeNull, nil
	case bool:
		return ir.TypeBool, nil
	case string:
		return ir.TypeText, nil
	case json.Number:
		if !strings.ContainsAny(string(x), ".eE") {
			if _, err := x.Int64(); err == nil {
				return ir.TypeInt, nil
			}
		}
		if _, err := x.Float64(); err == nil {
			return ir.TypeFloat, nil
		}
		return ir.TypeUnknown, fmt.Errorf("invalid number %q", x)
	default:
		return ir.TypeUnknown, errors.New("nested JSON values are not supported")
	}
}

// combineJSONType merges two column types: equal types stay, int+float widens to
// float, and any other conflict widens to text. A null is ignored.
func combineJSONType(a, b ir.Type) ir.Type {
	switch {
	case a == ir.TypeUnknown || a == ir.TypeNull:
		return b
	case b == ir.TypeUnknown || b == ir.TypeNull:
		return a
	case a == b:
		return a
	case (a == ir.TypeInt && b == ir.TypeFloat) || (a == ir.TypeFloat && b == ir.TypeInt):
		return ir.TypeFloat
	default:
		return ir.TypeText
	}
}

// convertJSONValue coerces a decoded JSON value to the column's type.
func convertJSONValue(v any, col ir.Type) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch col {
	case ir.TypeInt:
		n, ok := v.(json.Number)
		if !ok {
			return nil, fmt.Errorf("expected a number, got %T", v)
		}
		return n.Int64()
	case ir.TypeFloat:
		n, ok := v.(json.Number)
		if !ok {
			return nil, fmt.Errorf("expected a number, got %T", v)
		}
		return n.Float64()
	case ir.TypeBool:
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("expected a boolean, got %T", v)
		}
		return b, nil
	default:
		// A text column absorbs any scalar: a conflicting mix widens to text.
		if s, ok := v.(string); ok {
			return s, nil
		}
		return fmt.Sprint(v), nil
	}
}
