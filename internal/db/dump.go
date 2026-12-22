package db

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

const (
	dumpWriterBufSize = 64 * 1024
	dumpBatchMaxRows  = 200
	dumpBatchMaxBytes = 256 * 1024
)

type dumpSchemaEnv struct {
	enumByID   map[int]*catalog.EnumDef
	enumByName map[string]*catalog.EnumDef
	compByName map[string]*catalog.CompositeDef
}

// Dump streams a deterministic PRQL schema + data script from a single ReadTx
// snapshot in bounded O(batch) memory.
func (e *Engine) Dump(ctx context.Context, w io.Writer) error {
	if err := e.checkOpen(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil {
		return fmt.Errorf("%w: nil writer", ErrInvalidArgument)
	}

	return e.View(ctx, func(rtx *ReadTx) error {
		bw := bufio.NewWriterSize(w, dumpWriterBufSize)
		cat := rtx.Catalog()
		env := newDumpSchemaEnv(cat)

		if _, err := bw.WriteString("# Ghala logical dump\n"); err != nil {
			return err
		}
		if err := dumpEnumsAndTypes(bw, cat); err != nil {
			return err
		}

		// 3. Tables (topological FK parent-before-child order, breaking multi-table cycles via deferred alters).
		tables, deferredFKCols := planTableDumpOrder(cat.Tables())
		deferredAdds, deferredUpdateTables, err := dumpTablesDDL(bw, cat, tables, deferredFKCols)
		if err != nil {
			return err
		}

		// 4. Batched table rows in the same FK-topological order, plus Pass-2 updates.
		maxSeqByTable := make(map[string]int64, len(tables))
		for _, tbl := range tables {
			omitCols := deferredUpdateTables[strings.ToLower(tbl.Name)]
			maxSeqVal, err := e.dumpTableRows(ctx, rtx, bw, tbl, omitCols, env)
			if err != nil {
				return err
			}
			maxSeqByTable[strings.ToLower(tbl.Name)] = maxSeqVal
		}
		for _, addDDL := range deferredAdds {
			if err := writeDumpStmt(bw, addDDL); err != nil {
				return err
			}
		}
		for _, tbl := range tables {
			defIdxs := deferredUpdateTables[strings.ToLower(tbl.Name)]
			if len(defIdxs) == 0 {
				continue
			}
			idCols := resolveRowIdentityCols(tbl)
			if len(idCols) == 0 {
				return NormalizeError(fmt.Errorf(
					"%w: cannot emit deferred FK updates for table %q without a PK or NOT NULL UNIQUE identity",
					catalog.ErrInvalidSchema,
					tbl.Name,
				))
			}
			if err := e.dumpRowColumnUpdates(ctx, rtx, bw, tbl, defIdxs, idCols, env); err != nil {
				return err
			}
		}

		if err := dumpSequenceWatermarks(ctx, rtx, bw, tables, maxSeqByTable); err != nil {
			return err
		}

		if err := dumpPostDataObjects(bw, cat, tables); err != nil {
			return err
		}

		return bw.Flush()
	})
}

// DumpSchema streams only schema DDL statements in topological dependency order
// from a single ReadTx snapshot in O(schema) time and memory.
func (e *Engine) DumpSchema(ctx context.Context, w io.Writer) error {
	if err := e.checkOpen(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil {
		return fmt.Errorf("%w: nil writer", ErrInvalidArgument)
	}

	return e.View(ctx, func(rtx *ReadTx) error {
		bw := bufio.NewWriterSize(w, dumpWriterBufSize)
		cat := rtx.Catalog()

		if err := dumpEnumsAndTypes(bw, cat); err != nil {
			return err
		}
		tables, deferredFKCols := planTableDumpOrder(cat.Tables())
		deferredAdds, _, err := dumpTablesDDL(bw, cat, tables, deferredFKCols)
		if err != nil {
			return err
		}
		for _, addDDL := range deferredAdds {
			if err := writeDumpStmt(bw, addDDL); err != nil {
				return err
			}
		}
		if err := dumpPostDataObjects(bw, cat, tables); err != nil {
			return err
		}
		return bw.Flush()
	})
}

func dumpEnumsAndTypes(bw *bufio.Writer, cat *catalog.Catalog) error {
	enums := slices.Clone(cat.Enums())
	slices.SortFunc(enums, func(a, b *catalog.EnumDef) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	for _, en := range enums {
		if err := writeDumpStmt(bw, en.CanonicalDDL()); err != nil {
			return err
		}
	}

	composites := sortCompositesTopo(cat.Types())
	for _, cp := range composites {
		if err := writeDumpStmt(bw, cp.CanonicalDDL()); err != nil {
			return err
		}
	}
	return nil
}

func dumpTablesDDL(
	bw *bufio.Writer,
	cat *catalog.Catalog,
	tables []*catalog.TableDef,
	deferredFKCols map[string]map[string]bool,
) ([]string, map[string]map[int]bool, error) {
	var deferredAdds []string
	deferredUpdateTables := make(map[string]map[int]bool)
	for _, tbl := range tables {
		defMap := deferredFKCols[strings.ToLower(tbl.Name)]
		if len(defMap) == 0 {
			if err := writeDumpStmt(bw, tbl.CanonicalDDL()); err != nil {
				return nil, nil, err
			}
			continue
		}
		createDDL, adds, err := catalog.FormatTableWithDeferredFKs(cat, tbl, defMap)
		if err != nil {
			return nil, nil, NormalizeError(err)
		}
		if err := writeDumpStmt(bw, createDDL); err != nil {
			return nil, nil, err
		}
		deferredAdds = append(deferredAdds, adds...)
		colIdxs := make(map[int]bool, len(defMap))
		for ci, c := range tbl.Columns {
			if defMap[strings.ToLower(c.Name)] {
				colIdxs[ci] = true
			}
		}
		deferredUpdateTables[strings.ToLower(tbl.Name)] = colIdxs
	}
	return deferredAdds, deferredUpdateTables, nil
}

func dumpSequenceWatermarks(
	ctx context.Context,
	rtx *ReadTx,
	bw *bufio.Writer,
	tables []*catalog.TableDef,
	maxSeqByTable map[string]int64,
) error {
	var wms map[string]int64
	hasSeqTbl := false
	for _, tbl := range tables {
		if tbl.SequenceCol != "" {
			hasSeqTbl = true
			break
		}
	}
	if hasSeqTbl {
		var err error
		wms, err = catalog.ReadAllSequenceWatermarks(ctx, rtx.tx)
		if err != nil {
			return NormalizeError(err)
		}
	}
	for _, tbl := range tables {
		if tbl.SequenceCol == "" {
			continue
		}
		wm, hasWM := wms[strings.ToLower(tbl.Name)]
		// Absent KindSequence rows (no sequence row persisted yet) skip emitting restart.
		if !hasWM || wm < 0 || wm == maxSeqByTable[strings.ToLower(tbl.Name)] {
			continue
		}
		// Clamping at math.MaxInt64 leaves the restored watermark at MaxInt64-1 when
		// the MaxInt64 row itself was deleted, because restart takes the next value.
		nextVal := int64(math.MaxInt64)
		if wm < math.MaxInt64 {
			nextVal = wm + 1
		}
		stmt := fmt.Sprintf("alter table %s restart %s = %d",
			ir.FormatIdent(tbl.Name), ir.FormatIdent(tbl.SequenceCol), nextVal)
		if err := writeDumpStmt(bw, stmt); err != nil {
			return err
		}
	}
	return nil
}

func dumpPostDataObjects(bw *bufio.Writer, cat *catalog.Catalog, tables []*catalog.TableDef) error {
	for _, tbl := range tables {
		autoUnique := findInlineUniqueBackingIndexes(tbl)
		idxs := slices.Clone(tbl.Indexes)
		slices.SortFunc(idxs, func(a, b catalog.IndexDef) int {
			return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
		for i := range idxs {
			if idxs[i].IsPKBacking || autoUnique[strings.ToLower(idxs[i].Name)] {
				continue
			}
			ddl, err := catalog.FormatIndexDDL(&idxs[i])
			if err != nil {
				return NormalizeError(err)
			}
			if err := writeDumpStmt(bw, ddl); err != nil {
				return err
			}
		}
		tidxs := slices.Clone(tbl.TextIndexes)
		slices.SortFunc(tidxs, func(a, b catalog.TextIndexDef) int {
			return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
		for i := range tidxs {
			ddl, err := catalog.FormatTextIndexDDL(&tidxs[i])
			if err != nil {
				return NormalizeError(err)
			}
			if err := writeDumpStmt(bw, ddl); err != nil {
				return err
			}
		}
	}

	views := sortViewsTopo(cat.Views())
	for _, v := range views {
		if err := writeDumpStmt(bw, v.CanonicalDDL()); err != nil {
			return err
		}
	}
	return nil
}

// Restore executes a streamed PRQL dump/script atomically inside a single WriteTx
// with memory bounded to O(statement).
func (e *Engine) Restore(ctx context.Context, r io.Reader) error {
	if err := e.checkOpen(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.readOnly {
		return ErrReadOnly
	}
	if r == nil {
		return fmt.Errorf("%w: nil reader", ErrInvalidArgument)
	}

	const minRestoreStmtBytes = 32 << 20
	maxVal := e.maxValueBytes
	if maxVal == 0 {
		maxVal = record.DefaultMaxValueBytes
	}
	// Account for 4x control-char escaping and multi-column TOAST rows up to
	// math.MaxInt32. This is a per-statement cap, not a preallocated buffer:
	// prql.NewStatementScanner grows incrementally in 8 KiB chunks.
	scaled := min(max(int64(maxVal)*8+int64(prql.MaxQueryBytes), minRestoreStmtBytes), math.MaxInt32)
	maxStmtBytes := int(scaled)

	return e.Update(ctx, func(wtx *WriteTx) error {
		scanner := prql.NewStatementScanner(r, maxStmtBytes)
		for scanner.Scan() {
			if err := ctx.Err(); err != nil {
				return err
			}
			stmt := strings.TrimSpace(scanner.Text())
			if stmt == "" {
				continue
			}
			parsed, err := prql.ParseStatementsWithLimit(stmt, maxStmtBytes)
			if err != nil {
				return NormalizeQueryError(err, stmt)
			}
			if len(parsed) == 0 {
				continue
			}
			rows, _, err := wtx.execStatements(ctx, stmt, parsed, parsedArgs{}, false)
			if rows != nil {
				_ = rows.Close()
			}
			if err != nil {
				return err
			}
		}
		if err := scanner.Err(); err != nil {
			return NormalizeQueryError(err, "")
		}
		return nil
	})
}

func findInlineUniqueBackingIndexes(tbl *catalog.TableDef) map[string]bool {
	out := make(map[string]bool)
	uniqueCols := make(map[string]bool)
	for _, col := range tbl.Columns {
		if !col.Unique || (len(tbl.PKColumns) == 1 && col.PrimaryKey) {
			continue
		}
		uniqueCols[strings.ToLower(col.Name)] = true
	}
	if len(uniqueCols) == 0 {
		return out
	}
	for _, idx := range tbl.Indexes {
		if idx.IsPKBacking || !idx.Unique || len(idx.Keys) != 1 || len(idx.Include) != 0 || idx.Keys[0].Expr != nil {
			continue
		}
		colKey := strings.ToLower(idx.Keys[0].ColumnName)
		if uniqueCols[colKey] && strings.HasPrefix(strings.ToLower(idx.Name), "uidx_") {
			out[strings.ToLower(idx.Name)] = true
			delete(uniqueCols, colKey)
		}
	}
	return out
}

func newDumpSchemaEnv(cat *catalog.Catalog) dumpSchemaEnv {
	enums := cat.Enums()
	types := cat.Types()
	env := dumpSchemaEnv{
		enumByID:   make(map[int]*catalog.EnumDef, len(enums)),
		enumByName: make(map[string]*catalog.EnumDef, len(enums)),
		compByName: make(map[string]*catalog.CompositeDef, len(types)),
	}
	for _, e := range enums {
		env.enumByID[e.ID] = e
		env.enumByName[strings.ToLower(e.Name)] = e
	}
	for _, t := range types {
		env.compByName[strings.ToLower(t.Name)] = t
	}
	return env
}

func writeDumpStmt(bw *bufio.Writer, ddl string) error {
	if ddl == "" {
		return nil
	}
	if _, err := bw.WriteString(ddl); err != nil {
		return err
	}
	if !strings.HasSuffix(ddl, ";") {
		if err := bw.WriteByte(';'); err != nil {
			return err
		}
	}
	return bw.WriteByte('\n')
}

func sortTopo[T any](items []T, nameFn func(T) string, depsFn func(T) []string) []T {
	n := len(items)
	if n <= 1 {
		return slices.Clone(items)
	}
	sorted := slices.Clone(items)
	slices.SortFunc(sorted, func(a, b T) int {
		return cmp.Compare(strings.ToLower(nameFn(a)), strings.ToLower(nameFn(b)))
	})
	idxByName := make(map[string]int, n)
	for i, it := range sorted {
		idxByName[strings.ToLower(nameFn(it))] = i
	}

	inDeg := make([]int, n)
	adj := make([][]int, n)
	for i, it := range sorted {
		seenDep := make(map[int]struct{})
		for _, depName := range depsFn(it) {
			depIdx, ok := idxByName[strings.ToLower(depName)]
			if !ok || depIdx == i {
				continue
			}
			if _, dup := seenDep[depIdx]; dup {
				continue
			}
			seenDep[depIdx] = struct{}{}
			adj[depIdx] = append(adj[depIdx], i)
			inDeg[i]++
		}
	}

	var ready []int
	for i := range n {
		if inDeg[i] == 0 {
			ready = append(ready, i)
		}
	}
	out := make([]T, 0, n)
	emitted := make([]bool, n)
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		emitted[cur] = true
		out = append(out, sorted[cur])
		for _, nxt := range adj[cur] {
			inDeg[nxt]--
			if inDeg[nxt] == 0 {
				ready = append(ready, nxt)
				slices.Sort(ready)
			}
		}
	}
	for i := range n {
		if !emitted[i] {
			out = append(out, sorted[i])
		}
	}
	return out
}

func sortCompositesTopo(types []*catalog.CompositeDef) []*catalog.CompositeDef {
	return sortTopo(
		types,
		func(d *catalog.CompositeDef) string { return d.Name },
		func(d *catalog.CompositeDef) []string {
			var deps []string
			for _, f := range d.Fields {
				if f.Type == ir.TypeComposite && f.TypeName != "" {
					deps = append(deps, f.TypeName)
				}
			}
			return deps
		},
	)
}

func planTableDumpOrder(tables []*catalog.TableDef) ([]*catalog.TableDef, map[string]map[string]bool) {
	n := len(tables)
	if n <= 1 {
		return slices.Clone(tables), nil
	}
	sorted := slices.Clone(tables)
	slices.SortFunc(sorted, func(a, b *catalog.TableDef) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	idxByName := make(map[string]int, n)
	for i, tbl := range sorted {
		idxByName[strings.ToLower(tbl.Name)] = i
	}

	deferred := make(map[string]map[string]bool)
	emitted := make([]bool, n)
	out := make([]*catalog.TableDef, 0, n)

	var referencedCols map[string]map[string]bool
	for len(out) < n {
		inDeg := make([]int, n)
		for i, tbl := range sorted {
			if emitted[i] {
				continue
			}
			seenDep := make(map[int]bool)
			defCols := deferred[strings.ToLower(tbl.Name)]
			for _, fk := range tbl.ForeignKeys {
				if defCols[strings.ToLower(fk.ColumnName)] {
					continue
				}
				depIdx, ok := idxByName[strings.ToLower(fk.ReferencedTable)]
				if !ok || depIdx == i || emitted[depIdx] || seenDep[depIdx] {
					continue
				}
				seenDep[depIdx] = true
				inDeg[i]++
			}
		}

		progressed := false
		for i, tbl := range sorted {
			if !emitted[i] && inDeg[i] == 0 {
				emitted[i] = true
				out = append(out, tbl)
				progressed = true
				break
			}
		}
		if progressed {
			continue
		}

		// Precompute columns targeted by any table's FK once so cycle-breaking
		// never defers a column referenced by another table.
		if referencedCols == nil {
			referencedCols = make(map[string]map[string]bool)
			for _, t := range sorted {
				for _, fk := range t.ForeignKeys {
					rt := strings.ToLower(fk.ReferencedTable)
					if referencedCols[rt] == nil {
						referencedCols[rt] = make(map[string]bool)
					}
					referencedCols[rt][strings.ToLower(fk.ReferencedColumn)] = true
				}
			}
		}

		// Break cross-table cycle by deferring nullable non-PK FKs pointing to unemitted tables.
		broke := false
		for i, tbl := range sorted {
			if emitted[i] || len(resolveRowIdentityCols(tbl)) == 0 {
				continue
			}
			tblKey := strings.ToLower(tbl.Name)
			for _, fk := range tbl.ForeignKeys {
				depIdx, ok := idxByName[strings.ToLower(fk.ReferencedTable)]
				if !ok || depIdx == i || emitted[depIdx] {
					continue
				}
				colKey := strings.ToLower(fk.ColumnName)
				if referencedCols[tblKey][colKey] {
					continue
				}
				col, _, colOK := tbl.Column(fk.ColumnName)
				if !colOK || !col.Nullable || col.PrimaryKey {
					continue
				}
				if deferred[tblKey] == nil {
					deferred[tblKey] = make(map[string]bool)
				}
				if !deferred[tblKey][colKey] {
					deferred[tblKey][colKey] = true
					broke = true
				}
			}
			if broke {
				break
			}
		}
		if !broke {
			for i, tbl := range sorted {
				if !emitted[i] {
					emitted[i] = true
					out = append(out, tbl)
				}
			}
		}
	}
	return out, deferred
}

func sortViewsTopo(views []*catalog.ViewDef) []*catalog.ViewDef {
	return sortTopo(
		views,
		func(v *catalog.ViewDef) string { return v.Name },
		func(v *catalog.ViewDef) []string { return v.ReferencedObjects },
	)
}

func resolveRowIdentityCols(tbl *catalog.TableDef) []int {
	if len(tbl.PKColumns) > 0 {
		idIdxs := make([]int, 0, len(tbl.PKColumns))
		for _, pkName := range tbl.PKColumns {
			_, idx, ok := tbl.Column(pkName)
			if !ok {
				return nil
			}
			idIdxs = append(idIdxs, idx)
		}
		return idIdxs
	}
	for ci, col := range tbl.Columns {
		if col.Unique && !col.Nullable {
			return []int{ci}
		}
	}
	for _, idx := range tbl.Indexes {
		if !idx.Unique || len(idx.Keys) == 0 {
			continue
		}
		cols := make([]int, 0, len(idx.Keys))
		usable := true
		for _, k := range idx.Keys {
			if k.Expr != nil || len(k.Segments) != 1 {
				usable = false
				break
			}
			col, ci, ok := tbl.Column(k.ColumnName)
			if !ok || col.Nullable {
				usable = false
				break
			}
			cols = append(cols, ci)
		}
		if usable {
			return cols
		}
	}
	return nil
}

func (e *Engine) dumpTableRows(
	ctx context.Context,
	rtx *ReadTx,
	bw *bufio.Writer,
	tbl *catalog.TableDef,
	omitCols map[int]bool,
	env dumpSchemaEnv,
) (int64, error) {
	if len(tbl.Columns) == 0 {
		return 0, nil
	}

	seqColIdx := -1
	if tbl.SequenceCol != "" {
		if _, idx, ok := tbl.Column(tbl.SequenceCol); ok {
			seqColIdx = idx
		}
	}

	idCols := resolveRowIdentityCols(tbl)
	selfFKCols := make(map[int]bool)
	if len(idCols) > 0 {
		for _, fk := range tbl.ForeignKeys {
			if strings.EqualFold(fk.ReferencedTable, tbl.Name) {
				if col, idx, ok := tbl.Column(fk.ColumnName); ok && col.Nullable && !omitCols[idx] {
					selfFKCols[idx] = true
				}
			}
		}
	}

	tblIdent := ir.FormatIdent(tbl.Name)
	colIdents := make([]string, len(tbl.Columns))
	for i, c := range tbl.Columns {
		colIdents[i] = ir.FormatIdent(c.Name)
	}

	recSchema := tbl.RecordSchema()
	bt := btree.Table{Root: tbl.RootPageID, MaxValueBytes: e.maxValueBytes}
	cur, err := bt.OpenCursor(ctx, rtx.tx)
	if err != nil {
		return 0, NormalizeError(err)
	}
	defer func() { _ = cur.Close() }()

	ok, err := cur.First(ctx)
	if err != nil {
		return 0, NormalizeError(err)
	}
	if !ok {
		return 0, nil
	}

	var batchBuf, rowBuf bytes.Buffer
	valsBuf := make([]record.Value, 0, recSchema.NumColumns())
	batchCount := 0
	flushBatch := func() error {
		if batchCount == 0 {
			return nil
		}
		batchBuf.WriteString(" ];\n")
		if _, werr := bw.Write(batchBuf.Bytes()); werr != nil {
			return werr
		}
		batchBuf.Reset()
		batchCount = 0
		return nil
	}

	var maxSeqVal int64
	needSelfFKPass2 := false
	for ok {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		rawRow, verr := cur.Value(ctx)
		if verr != nil {
			return 0, NormalizeError(verr)
		}
		vals, derr := record.DecodeRow(rawRow, recSchema, valsBuf[:0])
		if derr != nil {
			return 0, NormalizeError(derr)
		}
		valsBuf = vals
		if seqColIdx >= 0 && seqColIdx < len(vals) {
			if sv := vals[seqColIdx]; !sv.IsNull() && sv.Type() == record.TypeInt {
				if iv := sv.Int64(); iv > maxSeqVal {
					maxSeqVal = iv
				}
			}
		}

		rowBuf.Reset()
		rowBuf.WriteString("{ ")
		wroteField := false
		for ci, col := range tbl.Columns {
			if omitCols[ci] {
				continue
			}
			if wroteField {
				rowBuf.WriteString(", ")
			}
			wroteField = true
			rowBuf.WriteString(colIdents[ci])
			rowBuf.WriteString(" = ")
			v := vals[ci]
			if selfFKCols[ci] && !v.IsNull() {
				needSelfFKPass2 = true
				rowBuf.WriteString("null")
				continue
			}
			if v.IsToast() {
				var terr error
				v, terr = record.DetoastValue(ctx, rtx.tx, recSchema.Column(ci), v, e.maxValueBytes)
				if terr != nil {
					return 0, NormalizeError(terr)
				}
			}
			lit, ferr := formatDumpValue(v, col.Type, col.TypeName, col.EnumID, env)
			if ferr != nil {
				return 0, ferr
			}
			rowBuf.WriteString(lit)
		}
		rowBuf.WriteString(" }")

		// Pre-append capacity check keeps huge multi-column TOAST rows isolated to 1-row statements.
		if batchCount > 0 && (batchCount >= dumpBatchMaxRows || batchBuf.Len()+rowBuf.Len() >= dumpBatchMaxBytes) {
			if err := flushBatch(); err != nil {
				return 0, err
			}
		}
		if batchCount == 0 {
			batchBuf.WriteString("insert ")
			batchBuf.WriteString(tblIdent)
			batchBuf.WriteString(" [ ")
		} else {
			batchBuf.WriteString(", ")
		}
		batchBuf.Write(rowBuf.Bytes())
		batchCount++

		if batchCount >= dumpBatchMaxRows || batchBuf.Len() >= dumpBatchMaxBytes {
			if err := flushBatch(); err != nil {
				return 0, err
			}
		}
		ok, err = cur.Next(ctx)
		if err != nil {
			return 0, NormalizeError(err)
		}
	}
	if err := flushBatch(); err != nil {
		return 0, err
	}
	if err := cur.Close(); err != nil {
		return 0, NormalizeError(err)
	}

	if !needSelfFKPass2 || len(idCols) == 0 {
		return maxSeqVal, nil
	}
	if err := e.dumpRowColumnUpdates(ctx, rtx, bw, tbl, selfFKCols, idCols, env); err != nil {
		return 0, err
	}
	return maxSeqVal, nil
}

func (e *Engine) dumpRowColumnUpdates(
	ctx context.Context,
	rtx *ReadTx,
	bw *bufio.Writer,
	tbl *catalog.TableDef,
	targetCols map[int]bool,
	idCols []int,
	env dumpSchemaEnv,
) error {
	if len(idCols) == 0 || len(targetCols) == 0 {
		return nil
	}
	tblIdent := ir.FormatIdent(tbl.Name)
	colIdents := make([]string, len(tbl.Columns))
	for i, c := range tbl.Columns {
		colIdents[i] = ir.FormatIdent(c.Name)
	}

	recSchema := tbl.RecordSchema()
	bt := btree.Table{Root: tbl.RootPageID, MaxValueBytes: e.maxValueBytes}
	cur, err := bt.OpenCursor(ctx, rtx.tx)
	if err != nil {
		return NormalizeError(err)
	}
	defer func() { _ = cur.Close() }()

	ok, err := cur.First(ctx)
	if err != nil {
		return NormalizeError(err)
	}
	var line, setBuf bytes.Buffer
	valsBuf := make([]record.Value, 0, recSchema.NumColumns())
	for ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawRow, verr := cur.Value(ctx)
		if verr != nil {
			return NormalizeError(verr)
		}
		vals, derr := record.DecodeRow(rawRow, recSchema, valsBuf[:0])
		if derr != nil {
			return NormalizeError(derr)
		}
		valsBuf = vals

		hasTarget := false
		for ci := range tbl.Columns {
			if targetCols[ci] && !vals[ci].IsNull() {
				hasTarget = true
				break
			}
		}
		if hasTarget {
			setBuf.Reset()
			wroteSet := false
			for ci, col := range tbl.Columns {
				if !targetCols[ci] || vals[ci].IsNull() {
					continue
				}
				v := vals[ci]
				if v.IsToast() {
					var terr error
					v, terr = record.DetoastValue(ctx, rtx.tx, recSchema.Column(ci), v, e.maxValueBytes)
					if terr != nil {
						return NormalizeError(terr)
					}
				}
				lit, ferr := formatDumpValue(v, col.Type, col.TypeName, col.EnumID, env)
				if ferr != nil {
					return ferr
				}
				if wroteSet {
					setBuf.WriteString(", ")
				}
				wroteSet = true
				setBuf.WriteString(colIdents[ci])
				setBuf.WriteString(" = ")
				setBuf.WriteString(lit)
			}
			line.Reset()
			line.WriteString("from ")
			line.WriteString(tblIdent)
			line.WriteString(" | filter ")
			for pi, idx := range idCols {
				if pi > 0 {
					line.WriteString(" && ")
				}
				pcol := tbl.Columns[idx]
				pv := vals[idx]
				if pv.IsToast() {
					var terr error
					pv, terr = record.DetoastValue(ctx, rtx.tx, recSchema.Column(idx), pv, e.maxValueBytes)
					if terr != nil {
						return NormalizeError(terr)
					}
				}
				plit, ferr := formatDumpValue(pv, pcol.Type, pcol.TypeName, pcol.EnumID, env)
				if ferr != nil {
					return ferr
				}
				line.WriteString(colIdents[idx])
				line.WriteString(" == ")
				line.WriteString(plit)
			}
			line.WriteString(" | update { ")
			line.Write(setBuf.Bytes())
			line.WriteString(" };\n")
			if _, werr := bw.Write(line.Bytes()); werr != nil {
				return werr
			}
		}
		ok, err = cur.Next(ctx)
		if err != nil {
			return NormalizeError(err)
		}
	}
	return nil
}

func formatDumpValue(
	v record.Value,
	prqlTyp ir.Type,
	typeName string,
	enumID int,
	env dumpSchemaEnv,
) (string, error) {
	if v.IsNull() || v.Type() == record.TypeNull {
		return "null", nil
	}
	switch v.Type() {
	case record.TypeBool:
		return strconv.FormatBool(v.Bool()), nil
	case record.TypeInt:
		return strconv.FormatInt(v.Int64(), 10), nil
	case record.TypeFloat:
		f := v.Float64()
		switch {
		case math.IsNaN(f):
			return "(math.sqrt (-1.0))", nil
		case math.IsInf(f, 1):
			return "(1e308 * 10.0)", nil
		case math.IsInf(f, -1):
			return "(-1e308 * 10.0)", nil
		default:
			return ir.FormatExpr(&ir.Literal{Type: ir.TypeFloat, Value: f})
		}
	case record.TypeText:
		return ir.FormatExpr(&ir.Literal{Type: ir.TypeText, Value: v.Text()})
	case record.TypeBlob:
		return ir.FormatExpr(&ir.BlobLit{Data: v.Bytes()})
	case record.TypeDate:
		s := time.Unix(int64(v.DateDays())*record.SecondsPerDay, 0).UTC().Format("2006-01-02")
		return ir.FormatExpr(&ir.Literal{Type: ir.TypeText, Value: s})
	case record.TypeTime:
		s := formatTimeNanos(v.TimeNanos())
		return ir.FormatExpr(&ir.Literal{Type: ir.TypeText, Value: s})
	case record.TypeTimestamp:
		sec, nsec := v.Timestamp()
		s := time.Unix(sec, int64(nsec)).UTC().Format(time.RFC3339Nano)
		return ir.FormatExpr(&ir.Literal{Type: ir.TypeText, Value: s})
	case record.TypeUUID:
		u := v.UUID()
		s := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
		return ir.FormatExpr(&ir.Literal{Type: ir.TypeText, Value: s})
	case record.TypeJSON:
		s, err := jsonb.ToJSONString(v.Bytes())
		if err != nil {
			return "", NormalizeError(err)
		}
		return ir.FormatExpr(&ir.Literal{Type: ir.TypeText, Value: s})
	case record.TypeEnum:
		en := env.enumByID[enumID]
		if en == nil && typeName != "" {
			en = env.enumByName[strings.ToLower(typeName)]
		}
		if en == nil {
			return "", fmt.Errorf("%w: enum %q (id=%d) missing for dump", ErrCorrupt, typeName, enumID)
		}
		ord := int64(v.Enum())
		for _, m := range en.Members {
			if m.Value == ord {
				return ir.FormatIdent(en.Name) + "." + ir.FormatIdent(m.Name), nil
			}
		}
		return "", fmt.Errorf("%w: enum %q ordinal %d not found", ErrCorrupt, en.Name, ord)
	case record.TypeStruct:
		comp := env.compByName[strings.ToLower(typeName)]
		if comp == nil {
			return "", fmt.Errorf("%w: composite %q missing for dump", ErrCorrupt, typeName)
		}
		fields := v.StructFields()
		if len(fields) != len(comp.Fields) {
			return "", fmt.Errorf("%w: composite %q field count mismatch", ErrCorrupt, typeName)
		}
		var b strings.Builder
		b.WriteString("{ ")
		for i, f := range comp.Fields {
			if i > 0 {
				b.WriteString(", ")
			}
			lit, err := formatDumpValue(fields[i], f.Type, f.TypeName, f.EnumID, env)
			if err != nil {
				return "", err
			}
			b.WriteString(ir.FormatIdent(f.Name))
			b.WriteString(" = ")
			b.WriteString(lit)
		}
		b.WriteString(" }")
		return b.String(), nil
	default:
		_ = prqlTyp
		return "", fmt.Errorf("%w: unsupported dump value type %v", ErrCorrupt, v.Type())
	}
}
