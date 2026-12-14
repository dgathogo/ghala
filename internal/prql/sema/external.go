package sema

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// csvSource is the parsed argument list of an import's `from_csv`/`from_text`
// source call.
type csvSource struct {
	text      string // file path (from_csv) or inline CSV document (from_text)
	format    string // from_text's `format` identifier; empty when not required
	separator rune
	noHeader  bool
}

func parseCSVSeparator(s string) (rune, error) {
	if s == "" {
		return ',', nil
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == 0 || r == utf8.RuneError || !utf8.ValidRune(r) || size != len(s) {
		return 0, fmt.Errorf("separator must be a single valid character, got %q", s)
	}
	if r == '"' || r == '\r' || r == '\n' {
		return 0, fmt.Errorf("separator %q is not allowed", r)
	}
	return r, nil
}

// parseCSVSource parses the arguments of an import's CSV source: one positional
// string (the path or document), an optional `sep` string, and an optional
// `header` boolean. `from_text` also passes withFormat to accept `format`.
func parseCSVSource(call *syntax.CallExpr, withFormat bool) (csvSource, error) {
	src := csvSource{}
	haveText := false
	for i := range call.Args {
		a := &call.Args[i]
		switch a.Name {
		case "format":
			if !withFormat {
				return csvSource{}, fmt.Errorf("%w: unknown parameter %q", ErrInvalidArgument, a.Name)
			}
			id, ok := a.Value.(*syntax.IdentExpr)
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
			sep, err := parseCSVSeparator(s)
			if err != nil {
				return csvSource{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
			}
			src.separator = sep
		case "header":
			b, ok := boolValue(a.Value)
			if !ok {
				return csvSource{}, fmt.Errorf("%w: `header` must be true or false", ErrInvalidArgument)
			}
			src.noHeader = !b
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
func lowerImportTable(st *syntax.ImportTableStmt) (ir.Statement, error) {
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

	sep := src.separator
	if sep == 0 {
		sep = ','
	}

	return &ir.ImportTableStmt{
		Name: st.Name,
		Source: ir.CSVSource{
			FromFile:  fromFile,
			Text:      src.text,
			Separator: sep,
			NoHeader:  src.noHeader,
		},
		IfNotExists: st.IfNotExists,
	}, nil
}

// stringValue decodes a string literal expression to its value.
func stringValue(e syntax.Expr) (string, bool) {
	lit, ok := e.(*syntax.LiteralExpr)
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
func boolValue(e syntax.Expr) (bool, bool) {
	lit, ok := e.(*syntax.LiteralExpr)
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
