// Package format provides canonical PRQL formatting and unparsing for
// identifiers, expressions, pipelines, and persistent DDL statements.
package format

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
)

const maxFormatDepth = 128

// ErrNotDDL is returned by FormatCanonicalDDL when given a statement that is
// not a persistent canonical DDL declaration.
var ErrNotDDL = errors.New("format: statement is not a canonical DDL declaration")

// contextualKeywords lists unquoted words that carry special syntactic meaning
// in parser identifier positions and therefore require backtick quoting to
// round-trip unambiguously as identifiers.
var contextualKeywords = map[string]bool{
	"analyze":  true,
	"column":   true,
	"do":       true,
	"flush":    true,
	"import":   true,
	"internal": true,
	"into":     true,
	"module":   true,
	"on":       true,
	"to":       true,
}

// FormatIdent formats an identifier preserving declared case, backtick-quoting
// when required for lossless round-tripping through the PRQL lexer and parser.
//
//nolint:revive // matches prql facade and canonical API naming
func FormatIdent(ident string) string {
	if needsIdentQuoting(ident) {
		return "`" + ident + "`"
	}
	return ident
}

func needsIdentQuoting(ident string) bool {
	if ident == "" {
		return true
	}
	first := ident[0]
	if first >= '0' && first <= '9' {
		return true
	}
	for i := range len(ident) {
		c := ident[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return true
		}
	}
	if token.LookupKeyword(ident) != token.TokenIdentifier {
		return true
	}
	return contextualKeywords[ident]
}

func isBuiltinPrefix(name string) bool {
	switch strings.ToLower(name) {
	case "date", "math", "prql", "std":
		return true
	default:
		return false
	}
}

func formatIdentChecked(ident string) (string, error) {
	if ident == "" {
		return "", errors.New("format: empty identifier")
	}
	if strings.ContainsRune(ident, '`') {
		return "", fmt.Errorf("format: identifier %q contains unsupported backtick", ident)
	}
	return FormatIdent(ident), nil
}

func formatSegmentsChecked(segs []string, rootQuoted bool) (string, error) {
	if len(segs) == 0 {
		return "", errors.New("format: empty identifier path")
	}
	var b strings.Builder
	for i, seg := range segs {
		if i > 0 {
			b.WriteByte('.')
		}
		if seg == "" {
			return "", errors.New("format: empty identifier segment")
		}
		if strings.ContainsRune(seg, '`') {
			return "", fmt.Errorf("format: identifier %q contains unsupported backtick", seg)
		}
		if i == 0 && rootQuoted {
			b.WriteByte('`')
			b.WriteString(seg)
			b.WriteByte('`')
		} else {
			b.WriteString(FormatIdent(seg))
		}
	}
	return b.String(), nil
}

// FormatCanonicalDDL formats a persistent DDL statement into canonical PRQL DDL.
//
//nolint:revive // matches prql facade and canonical API naming
func FormatCanonicalDDL(stmt ir.Statement) (string, error) {
	if stmt == nil {
		return "", fmt.Errorf("%w: nil statement", ErrNotDDL)
	}
	var b strings.Builder
	switch st := stmt.(type) {
	case *ir.CreateEnumStmt:
		if err := formatCreateEnum(&b, st); err != nil {
			return "", err
		}
	case *ir.CreateTypeStmt:
		if err := formatCreateType(&b, st); err != nil {
			return "", err
		}
	case *ir.CreateTableStmt:
		if err := formatCreateTable(&b, st); err != nil {
			return "", err
		}
	case *ir.CreateIndexStmt:
		if err := formatCreateIndex(&b, st); err != nil {
			return "", err
		}
	case *ir.CreateViewStmt:
		if err := formatCreateView(&b, st); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("%w: %T", ErrNotDDL, stmt)
	}
	return b.String(), nil
}

func formatCreateEnum(b *strings.Builder, st *ir.CreateEnumStmt) error {
	name, err := formatIdentChecked(st.Name)
	if err != nil {
		return fmt.Errorf("format: create enum name: %w", err)
	}
	if len(st.Members) == 0 {
		return errors.New("format: create enum requires at least one member")
	}
	b.WriteString("create enum ")
	b.WriteString(name)
	b.WriteString(" { ")
	for i, m := range st.Members {
		if i > 0 {
			b.WriteString(", ")
		}
		mName, err := formatIdentChecked(m.Name)
		if err != nil {
			return fmt.Errorf("format: enum member name: %w", err)
		}
		b.WriteString(mName)
		b.WriteString(" = ")
		b.WriteString(strconv.FormatInt(m.Value, 10))
	}
	b.WriteString(" }")
	return nil
}

func formatCreateType(b *strings.Builder, st *ir.CreateTypeStmt) error {
	name, err := formatIdentChecked(st.Name)
	if err != nil {
		return fmt.Errorf("format: create type name: %w", err)
	}
	if len(st.Fields) == 0 {
		return errors.New("format: create type requires at least one field")
	}
	b.WriteString("create type ")
	b.WriteString(name)
	b.WriteString(" = { ")
	for i, f := range st.Fields {
		if i > 0 {
			b.WriteString(", ")
		}
		fName, err := formatIdentChecked(f.Name)
		if err != nil {
			return fmt.Errorf("format: type field name: %w", err)
		}
		tName, err := formatTypeName(f.TypeName, f.Type)
		if err != nil {
			return err
		}
		b.WriteString(fName)
		b.WriteString(" = ")
		b.WriteString(tName)
	}
	b.WriteString(" }")
	return nil
}

func formatTypeName(typeName string, typ ir.Type) (string, error) {
	if typeName != "" {
		return formatIdentChecked(typeName)
	}
	return typ.String(), nil
}

func formatCreateTable(b *strings.Builder, st *ir.CreateTableStmt) error {
	name, err := formatIdentChecked(st.Name)
	if err != nil {
		return fmt.Errorf("format: create table name: %w", err)
	}
	if len(st.Columns) == 0 {
		return errors.New("format: create table requires at least one column")
	}

	pkSegs := resolveTablePKSegments(st)
	inlinePKCol := ""
	if len(pkSegs) == 1 && len(pkSegs[0]) == 1 {
		inlinePKCol = pkSegs[0][0]
	}

	b.WriteString("create table ")
	b.WriteString(name)
	b.WriteString(" { ")
	for i, col := range st.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		isInlinePK := inlinePKCol != "" && strings.EqualFold(col.Name, inlinePKCol)
		if err := formatColumnDef(b, col, isInlinePK); err != nil {
			return err
		}
	}
	if len(pkSegs) > 1 || (len(pkSegs) == 1 && len(pkSegs[0]) > 1) {
		b.WriteString(", primary_key { ")
		for i, segs := range pkSegs {
			if i > 0 {
				b.WriteString(", ")
			}
			pkStr, err := formatSegmentsChecked(segs, false)
			if err != nil {
				return err
			}
			b.WriteString(pkStr)
		}
		b.WriteString(" }")
	}
	b.WriteString(" }")
	return nil
}

func resolveTablePKSegments(st *ir.CreateTableStmt) [][]string {
	if len(st.PrimaryKeySegments) > 0 {
		return st.PrimaryKeySegments
	}
	var pk [][]string
	for _, col := range st.Columns {
		if col.PrimaryKey {
			pk = append(pk, []string{col.Name})
		}
	}
	return pk
}

func formatColumnDef(b *strings.Builder, col ir.ColumnDef, inlinePK bool) error {
	colName, err := formatIdentChecked(col.Name)
	if err != nil {
		return fmt.Errorf("format: column name: %w", err)
	}
	typeName, err := formatTypeName(col.TypeName, col.Type)
	if err != nil {
		return err
	}
	b.WriteString(colName)
	b.WriteString(" = ")
	b.WriteString(typeName)
	if col.NotNull {
		b.WriteString(" not_null")
	}
	if inlinePK {
		b.WriteString(" primary_key")
	}
	if col.AutoIncrement {
		b.WriteString(" autoincrement")
	}
	if col.Unique {
		b.WriteString(" unique")
	}
	if col.Default != nil {
		b.WriteString(" default (")
		if err := formatExpr(b, col.Default, precLowest, 0); err != nil {
			return err
		}
		b.WriteByte(')')
	}
	if col.References != nil {
		b.WriteString(" references ")
		tblSegs := col.References.TableSegments
		if len(tblSegs) == 0 && col.References.Table != "" {
			tblSegs = []string{col.References.Table}
		}
		tblStr, err := formatSegmentsChecked(tblSegs, false)
		if err != nil {
			return err
		}
		b.WriteString(tblStr)
		b.WriteByte('(')
		colSegs := col.References.ColumnSegments
		if len(colSegs) == 0 && col.References.Column != "" {
			colSegs = []string{col.References.Column}
		}
		colStr, err := formatSegmentsChecked(colSegs, false)
		if err != nil {
			return err
		}
		b.WriteString(colStr)
		b.WriteByte(')')
		if action := strings.ToLower(col.References.OnDelete); action != "" && action != "no action" {
			b.WriteString(" on delete ")
			b.WriteString(action)
		}
	}
	if col.CheckText != "" {
		b.WriteString(" check (")
		b.WriteString(col.CheckText)
		b.WriteByte(')')
	}
	return nil
}

func formatCreateIndex(b *strings.Builder, st *ir.CreateIndexStmt) error {
	idxName, err := formatIdentChecked(st.Name)
	if err != nil {
		return fmt.Errorf("format: index name: %w", err)
	}
	if st.Table == "" && len(st.TableSegments) == 0 {
		return errors.New("format: create index requires a table name")
	}
	b.WriteString("create ")
	if st.IsText {
		b.WriteString("text ")
	} else if st.Unique {
		b.WriteString("unique ")
	}
	b.WriteString("index ")
	b.WriteString(idxName)
	b.WriteString(" on ")
	tblSegs := st.TableSegments
	if len(tblSegs) == 0 {
		tblSegs = []string{st.Table}
	}
	tblStr, err := formatSegmentsChecked(tblSegs, false)
	if err != nil {
		return err
	}
	b.WriteString(tblStr)
	b.WriteString(" { ")

	if err := formatIndexKeys(b, st); err != nil {
		return err
	}
	b.WriteString(" }")

	if !st.IsText && (len(st.IncludeSegments) > 0 || len(st.Include) > 0) {
		b.WriteString(" include { ")
		if len(st.IncludeSegments) > 0 {
			for i, segs := range st.IncludeSegments {
				if i > 0 {
					b.WriteString(", ")
				}
				incStr, err := formatSegmentsChecked(segs, false)
				if err != nil {
					return err
				}
				b.WriteString(incStr)
			}
		} else {
			for i, col := range st.Include {
				if i > 0 {
					b.WriteString(", ")
				}
				incStr, err := formatIdentChecked(col)
				if err != nil {
					return err
				}
				b.WriteString(incStr)
			}
		}
		b.WriteString(" }")
	}
	if st.IsText && st.Tokenizer != "" {
		b.WriteString(" tokenizer:")
		b.WriteString(st.Tokenizer)
	}
	return nil
}

func formatIndexKeys(b *strings.Builder, st *ir.CreateIndexStmt) error {
	if len(st.Keys) > 0 {
		for i, k := range st.Keys {
			if i > 0 {
				b.WriteString(", ")
			}
			switch {
			case k.ExprText != "":
				b.WriteByte('(')
				b.WriteString(k.ExprText)
				b.WriteByte(')')
			case k.Expr != nil:
				b.WriteByte('(')
				if err := formatExpr(b, k.Expr, precLowest, 0); err != nil {
					return err
				}
				b.WriteByte(')')
			case len(k.Segments) > 0:
				kStr, err := formatSegmentsChecked(k.Segments, false)
				if err != nil {
					return err
				}
				b.WriteString(kStr)
			case k.Column != "":
				kStr, err := formatIdentChecked(k.Column)
				if err != nil {
					return err
				}
				b.WriteString(kStr)
			default:
				return errors.New("format: empty index key")
			}
		}
		return nil
	}
	if len(st.Columns) == 0 {
		return errors.New("format: create index requires at least one key")
	}
	for i, col := range st.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		kStr, err := formatIdentChecked(col)
		if err != nil {
			return err
		}
		b.WriteString(kStr)
	}
	return nil
}

func formatCreateView(b *strings.Builder, st *ir.CreateViewStmt) error {
	name, err := formatIdentChecked(st.Name)
	if err != nil {
		return fmt.Errorf("format: view name: %w", err)
	}
	query := st.CanonicalQuery
	if query == "" {
		if st.Pipeline == nil {
			return errors.New("format: create view requires CanonicalQuery or Pipeline")
		}
		query, err = FormatPipeline(st.Pipeline)
		if err != nil {
			return err
		}
	}
	b.WriteString("create view ")
	b.WriteString(name)
	b.WriteString(" = (")
	b.WriteString(query)
	b.WriteByte(')')
	return nil
}
