package sema

import (
	"fmt"
	"strings"

	"github.com/dgathogo/zenithdb/internal/csvread"
	"github.com/dgathogo/zenithdb/internal/prql/ast"
	"github.com/dgathogo/zenithdb/internal/prql/ir"
)

// resolveExternalSource lowers a pipeline whose head is a relation producer
// other than `from`. Two CSV readers are supported:
//
//   - `from_text format:csv "<data>"` parses inline data at lowering time.
//   - `read_csv "<path>"` reads the file at lowering time.
//
// Both share the csvread companion package, parse into an inline ir.Relation,
// and are materialized by the existing values operator. `read_csv` is the only
// construct where the front-end touches the filesystem; the pipeline it produces
// is marked so the engine does not cache it (the file may change).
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
	case "std.read_csv":
		return resolveReadCSV(call, provider, env)
	case "std.read_json", "std.read_parquet":
		return nil, nil, unimplemented(fn.Name + " (only from_text format:csv and read_csv are supported)")
	default:
		return nil, nil, unimplemented(fn.Name)
	}
}

// csvSource is the parsed argument list of a `from_text`/`read_csv` call.
type csvSource struct {
	text   string // inline data (from_text) or file path (read_csv)
	format string // from_text's `format` identifier; empty when not required
	opts   csvread.Options
}

// parseCSVSource parses the shared arguments of the CSV readers: one positional
// string (the data or path), an optional `sep` string, and an optional `header`
// boolean. `from_text` also passes withFormat to accept `format`.
func parseCSVSource(call *ast.CallExpr, withFormat bool) (csvSource, error) {
	src := csvSource{}
	haveText := false
	for i := range call.Args {
		a := &call.Args[i]
		switch a.Name {
		case "format":
			if !withFormat {
				return csvSource{}, fmt.Errorf("%w: unknown parameter %q", ErrInvalidArgument, a.Name)
			}
			id, ok := a.Value.(*ast.IdentExpr)
			if !ok {
				return csvSource{}, fmt.Errorf(
					"%w: `format` must be an identifier (csv)", ErrInvalidArgument,
				)
			}
			src.format = strings.ToLower(id.Name)
		case "sep":
			s, ok := stringValue(a.Value)
			if !ok {
				return csvSource{}, fmt.Errorf("%w: `sep` must be a string", ErrInvalidArgument)
			}
			sep, err := csvread.ParseSeparator(s)
			if err != nil {
				return csvSource{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
			}
			src.opts.Separator = sep
		case "header":
			b, ok := boolValue(a.Value)
			if !ok {
				return csvSource{}, fmt.Errorf("%w: `header` must be true or false", ErrInvalidArgument)
			}
			src.opts.NoHeader = !b
		case "":
			if a.Alias != "" {
				return csvSource{}, fmt.Errorf("%w: unexpected aliased argument", ErrInvalidArgument)
			}
			s, ok := stringValue(a.Value)
			if !ok {
				return csvSource{}, fmt.Errorf("%w: expected a string literal", ErrInvalidArgument)
			}
			if haveText {
				return csvSource{}, fmt.Errorf("%w: takes a single string argument", ErrInvalidArgument)
			}
			src.text, haveText = s, true
		default:
			return csvSource{}, fmt.Errorf("%w: unknown parameter %q", ErrInvalidArgument, a.Name)
		}
	}
	if !haveText {
		return csvSource{}, fmt.Errorf("%w: requires a string argument", ErrInvalidArgument)
	}
	return src, nil
}

// lowerImportTable lowers a `create table … from_csv/from_text` statement. The
// front-end validates the source arguments only; the backend reads the source,
// infers the schema, and loads the rows at execution time.
func lowerImportTable(st *ast.ImportTableStmt) (ir.Statement, error) {
	fn, ok := lookupFunc(st.Source.Func)
	if !ok {
		return nil, unknownFunc(st.Source.Func)
	}
	var fromFile bool
	switch fn.Name {
	case "std.from_csv":
		fromFile = true
	case "std.from_text":
		fromFile = false
	default:
		return nil, fmt.Errorf(
			"%w: expected a CSV source (from_csv or from_text), got %q",
			ErrInvalidArgument,
			st.Source.Func,
		)
	}

	// from_text accepts (and requires) `format`; from_csv rejects it.
	src, err := parseCSVSource(st.Source, !fromFile)
	if err != nil {
		return nil, err
	}
	if !fromFile {
		if src.format == "" {
			return nil, fmt.Errorf("%w: from_text requires `format`", ErrInvalidArgument)
		}
		if src.format != "csv" {
			return nil, fmt.Errorf(
				"%w: from_text supports only format:csv, got %q",
				ErrInvalidArgument,
				src.format,
			)
		}
	}

	sep := src.opts.Separator
	if sep == 0 {
		sep = ','
	}

	return &ir.ImportTableStmt{
		Name: st.Name,
		Source: ir.CSVSource{
			FromFile:  fromFile,
			Text:      src.text,
			Separator: sep,
			NoHeader:  src.opts.NoHeader,
		},
		IfNotExists: st.IfNotExists,
	}, nil
}

func resolveFromText(call *ast.CallExpr, provider SchemaProvider, env *Env) (*ir.Pipeline, *scope, error) {
	src, err := parseCSVSource(call, true)
	if err != nil {
		return nil, nil, fmt.Errorf("from_text: %w", err)
	}
	if src.format == "" {
		return nil, nil, fmt.Errorf("%w: from_text requires `format`", ErrInvalidArgument)
	}
	if src.format != "csv" {
		return nil, nil, fmt.Errorf(
			"%w: from_text supports only format:csv, got %q", ErrInvalidArgument, src.format,
		)
	}
	tab, err := csvread.Read(strings.NewReader(src.text), src.opts)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: from_text csv: %w", ErrExternalData, err)
	}
	p, s := csvPipeline(tab, provider, env, false)
	return p, s, nil
}

func resolveReadCSV(call *ast.CallExpr, provider SchemaProvider, env *Env) (*ir.Pipeline, *scope, error) {
	src, err := parseCSVSource(call, false)
	if err != nil {
		return nil, nil, fmt.Errorf("read_csv: %w", err)
	}
	tab, err := csvread.ReadFile(src.text, src.opts)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: read_csv %q: %w", ErrExternalData, src.text, err)
	}
	p, s := csvPipeline(tab, provider, env, true)
	return p, s, nil
}

// csvPipeline maps a parsed CSV table to an inline relation pipeline. readsFile
// marks a pipeline whose content depends on a file read, so the engine can avoid
// caching it.
func csvPipeline(
	tab *csvread.Table,
	provider SchemaProvider,
	env *Env,
	readsFile bool,
) (*ir.Pipeline, *scope) {
	rel := &ir.Relation{
		Columns: make([]ir.Column, len(tab.Columns)),
		Rows:    make([][]ir.Expr, len(tab.Rows)),
	}
	for i, c := range tab.Columns {
		rel.Columns[i] = ir.Column{Name: c.Name, Type: csvKindType(c.Kind)}
	}
	for ri, row := range tab.Rows {
		r := make([]ir.Expr, len(row))
		for ci, v := range row {
			r[ci] = &ir.Literal{Value: v, Type: rel.Columns[ci].Type}
		}
		rel.Rows[ri] = r
	}
	p := &ir.Pipeline{Relation: rel, Columns: rel.Columns, ReadsFile: readsFile}
	return p, &scope{provider: provider, env: env, columns: rel.Columns}
}

// csvKindType maps an inferred CSV column type to the front-end type.
func csvKindType(k csvread.Kind) ir.Type {
	switch k {
	case csvread.KindInt:
		return ir.TypeInt
	case csvread.KindFloat:
		return ir.TypeFloat
	case csvread.KindBool:
		return ir.TypeBool
	default:
		return ir.TypeText
	}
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

// boolValue decodes a boolean literal expression to its value.
func boolValue(e ast.Expr) (bool, bool) {
	lit, ok := e.(*ast.LiteralExpr)
	if !ok {
		return false, false
	}
	v, err := literal(lit)
	if err != nil {
		return false, false
	}
	l, ok := v.(*ir.Literal)
	if !ok || l.Type != ir.TypeBool {
		return false, false
	}
	b, ok := l.Value.(bool)
	return b, ok
}
