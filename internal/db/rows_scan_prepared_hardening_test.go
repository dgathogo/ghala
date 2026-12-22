package db

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestMaterializedRows_EnforcesWorkMem(t *testing.T) {
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{PlanCacheSize: 8, WorkMemBytes: 48 * 1024})
	if _, err := eng.Exec(ctx, `create table t { id = int primary_key, payload = text };`); err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("z", 24)
	var b strings.Builder
	b.WriteString("insert t [")
	for i := range 2600 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{ id = %d, payload = %q }`, i+1, pad)
	}
	b.WriteString("];")
	if _, err := eng.Exec(ctx, b.String()); err != nil {
		t.Fatal(err)
	}
	// Warm plan cache.
	if rows, err := eng.Query(ctx, `from t`); err != nil {
		t.Fatal(err)
	} else {
		_ = rows.Close()
	}

	// WriteTx.Query on cached plan materializes chunks budgeted against WorkMemBytes.
	wtx, err := eng.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()
	if _, err := wtx.Query(ctx, `from t`); !errors.Is(err, ErrMemoryLimitExceeded) {
		t.Fatalf("WriteTx.Query materialized err = %v, want ErrMemoryLimitExceeded", err)
	}

	// WriteTx.Exec on cached plan streams instead of materializing discarded rows.
	if _, err := wtx.Exec(ctx, `from t`); err != nil {
		t.Fatalf("WriteTx.Exec cached pipeline failed (unexpected materialization?): %v", err)
	}
}

func TestScanDriverRow_CorruptJSONBAndNestedJSON(t *testing.T) {
	// 1. Interior-corrupt JSONB payload returns ErrCorrupt instead of panicking.
	validArr, err := jsonb.Encode([]byte(`[1]`))
	if err != nil {
		t.Fatal(err)
	}
	validArrVal, err := record.JSONBValue(validArr)
	if err != nil {
		t.Fatal(err)
	}
	chBad, err := eval.NewChunk([]eval.ColumnType{{Type: record.TypeJSON, Nullable: true}}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chBad.Close()
	if err := chBad.AppendRow([]record.Value{validArrVal}); err != nil {
		t.Fatal(err)
	}
	// Corrupt the interior element header after AppendRow (matching O(1) root validation).
	raw := chBad.Cols[0].BytesAt(0)
	// For JSONB array [1], byte 0 is array tag; byte 5+ holds element offset/tag bytes.
	raw[5] = 0xFF
	if len(raw) > 6 {
		raw[6] = 0xFF
	}
	rowsBad := newMaterializedRows(
		[]string{"j"},
		[]eval.ColumnType{{Type: record.TypeJSON, Nullable: true}},
		nil,
		[]*eval.Chunk{chBad},
	)
	if !rowsBad.Next() {
		t.Fatal("expected 1 row")
	}
	dst := make([]driver.Value, 1)
	if err := rowsBad.ScanDriverRow(dst); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("ScanDriverRow(corrupt JSONB) err = %v, want ErrCorrupt", err)
	}
	_ = rowsBad.Close()

	// 2. TypeStruct containing nested TypeJSON emits raw JSON, not double-encoded string.
	nestedJSON, err := jsonb.Encode([]byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	nestedJSONVal, err := record.JSONBValue(nestedJSON)
	if err != nil {
		t.Fatal(err)
	}
	structCT := eval.ColumnType{
		Type:     record.TypeStruct,
		Nullable: true,
		StructFields: []eval.ColumnType{
			{Type: record.TypeJSON, Nullable: true},
		},
	}
	chStruct, err := eval.NewChunk([]eval.ColumnType{structCT}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chStruct.Close()
	if err := chStruct.AppendRow([]record.Value{
		record.StructValue([]record.Value{nestedJSONVal}),
	}); err != nil {
		t.Fatal(err)
	}
	rowsStruct := newMaterializedRows([]string{"s"}, []eval.ColumnType{structCT}, nil, []*eval.Chunk{chStruct})
	if !rowsStruct.Next() {
		t.Fatal("expected 1 struct row")
	}
	if err := rowsStruct.ScanDriverRow(dst); err != nil {
		t.Fatalf("ScanDriverRow(nested JSON in struct): %v", err)
	}
	got, ok := dst[0].([]byte)
	if !ok || string(got) != `[{"a":1}]` {
		t.Fatalf("nested JSON in struct = %T(%s), want [{\"a\":1}]", dst[0], dst[0])
	}
	_ = rowsStruct.Close()
}

func TestScanStruct_SchemaKeySegmentsSelfRefAndEmbeddedPtr(t *testing.T) {
	// 1. writePRQLSchemaKey must distinguish flat dotted name vs nested segments.
	var b1, b2 strings.Builder
	writePRQLSchemaKey(&b1, []ir.Column{{Name: "a.b", Segments: []string{"a.b"}}})
	writePRQLSchemaKey(&b2, []ir.Column{{Name: "a.b", Segments: []string{"a", "b"}}})
	if b1.String() == b2.String() {
		t.Fatalf("schema keys collided: %q == %q", b1.String(), b2.String())
	}
	b1.Reset()
	b2.Reset()
	writePRQLSchemaKey(&b1, []ir.Column{{Name: "x", Segments: []string{"a.b", "c"}}})
	writePRQLSchemaKey(&b2, []ir.Column{{Name: "x", Segments: []string{"a", "b.c"}}})
	if b1.String() == b2.String() {
		t.Fatalf("schema keys collided: %q == %q", b1.String(), b2.String())
	}

	// 2. Self-referential struct must not stack overflow.
	type Node struct {
		ID   int64
		Next *Node
	}
	ctx := t.Context()
	eng := openInternalTestEngine(t, Options{})
	if _, err := eng.Exec(
		ctx,
		`create table nodes { id = int primary_key }; insert nodes [ { id = 42 } ];`,
	); err != nil {
		t.Fatal(err)
	}
	rows, err := eng.Query(ctx, `from nodes | select { id }`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("expected 1 row")
	}
	var node Node
	if err := rows.ScanStruct(&node); err != nil {
		t.Fatalf("ScanStruct(self-ref): %v", err)
	}
	if node.ID != 42 || node.Next != nil {
		t.Fatalf("node = %+v, want {ID:42 Next:nil}", node)
	}

	// 3. Cyclic pure pointer type fails cleanly instead of stack overflow.
	type P *P
	var pval P
	if _, err := buildFieldSpec(reflect.TypeOf(pval), nil, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("buildFieldSpec(cyclic ptr) err = %v, want ErrInvalidArgument", err)
	}

	// 4. Composite struct with NULL promoted fields into embedded pointer struct leaves pointer nil
	// (including reusing a populated struct), and mixed NULL non-pointer + non-NULL sibling fails
	// regardless of field order.
	type Inner struct {
		A int64
		B *int64
	}
	type Meta struct {
		*Inner
	}
	compCT := eval.ColumnType{
		Type:     record.TypeStruct,
		Nullable: true,
		StructFields: []eval.ColumnType{
			{Type: record.TypeInt, Nullable: true},
			{Type: record.TypeInt, Nullable: true},
		},
	}
	prqlCols := []ir.Column{{
		Name:   "m",
		Type:   ir.TypeComposite,
		Fields: []ir.Column{{Name: "a", Type: ir.TypeInt}, {Name: "b", Type: ir.TypeInt}},
	}}
	chComp, err := eval.NewChunk([]eval.ColumnType{compCT}, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chComp.Close()
	if err := chComp.AppendRow([]record.Value{
		record.StructValue([]record.Value{record.IntValue(7), record.IntValue(9)}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := chComp.AppendRow([]record.Value{
		record.StructValue([]record.Value{record.NullValue(), record.NullValue()}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := chComp.AppendRow([]record.Value{
		record.StructValue([]record.Value{record.NullValue(), record.IntValue(10)}),
	}); err != nil {
		t.Fatal(err)
	}
	type Wrap struct {
		M Meta
	}
	rowsComp := newMaterializedRows([]string{"m"}, []eval.ColumnType{compCT}, prqlCols, []*eval.Chunk{chComp})
	var w Wrap
	if !rowsComp.Next() {
		t.Fatal("expected comp row 0")
	}
	if err := rowsComp.ScanStruct(&w); err != nil {
		t.Fatalf("ScanStruct(row 0): %v", err)
	}
	if w.M.Inner == nil || w.M.A != 7 || w.M.B == nil || *w.M.B != 9 {
		t.Fatalf("row 0 = %+v, want {7, &9}", w.M.Inner)
	}
	if !rowsComp.Next() {
		t.Fatal("expected comp row 1")
	}
	if err := rowsComp.ScanStruct(&w); err != nil {
		t.Fatalf("ScanStruct(row 1 all-NULL): %v", err)
	}
	if w.M.Inner != nil {
		t.Fatalf("expected nil embedded pointer when all promoted fields are NULL, got %+v", w.M.Inner)
	}
	if !rowsComp.Next() {
		t.Fatal("expected comp row 2")
	}
	if err := rowsComp.ScanStruct(&w); err == nil {
		t.Fatal("expected error scanning NULL into non-pointer promoted field A with non-NULL sibling B")
	}
	_ = rowsComp.Close()

	// 5. Reusing a populated struct across non-NULL -> all-NULL dotted pointer row resets pointer to nil.
	type Addr struct {
		City *string
	}
	type User struct {
		Addr *Addr
	}
	chPtr, err := eval.NewChunk([]eval.ColumnType{{Type: record.TypeText, Nullable: true}}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chPtr.Close()
	if err := chPtr.AppendRow([]record.Value{record.TextValue("NYC")}); err != nil {
		t.Fatal(err)
	}
	if err := chPtr.AppendRow([]record.Value{record.NullValue()}); err != nil {
		t.Fatal(err)
	}
	ptrPRQL := []ir.Column{{Name: "city", Segments: []string{"addr", "city"}, Type: ir.TypeText}}
	rowsPtr := newMaterializedRows(
		[]string{"city"},
		[]eval.ColumnType{{Type: record.TypeText, Nullable: true}},
		ptrPRQL,
		[]*eval.Chunk{chPtr},
	)
	var u User
	if !rowsPtr.Next() {
		t.Fatal("expected row 0")
	}
	if err := rowsPtr.ScanStruct(&u); err != nil {
		t.Fatal(err)
	}
	if u.Addr == nil || u.Addr.City == nil || *u.Addr.City != "NYC" {
		t.Fatalf("row 0 u = %+v, want NYC", u)
	}
	if !rowsPtr.Next() {
		t.Fatal("expected row 1")
	}
	if err := rowsPtr.ScanStruct(&u); err != nil {
		t.Fatal(err)
	}
	if u.Addr != nil {
		t.Fatalf("row 1 reused u.Addr = %+v, want nil", u.Addr)
	}
	_ = rowsPtr.Close()
}

func TestPreparedStmt_CacheHitLazyParseBreakingDDLAndCrossEngine(t *testing.T) {
	ctx := t.Context()
	eng1 := openInternalTestEngine(t, Options{PlanCacheSize: 16})
	eng2 := openInternalTestEngine(t, Options{PlanCacheSize: 16})

	if _, err := eng1.Exec(ctx, `create table t { id = int primary_key, name = text };`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Exec(ctx, `insert t [ { id = 1, name = "a" } ];`); err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.Exec(ctx, `create table t { id = int primary_key, name = text };`); err != nil {
		t.Fatal(err)
	}

	// Warm planCache before Prepare so ps.parsed == nil.
	if rows, err := eng1.Query(ctx, `from t | select { id, name }`); err != nil {
		t.Fatal(err)
	} else {
		_ = rows.Close()
	}
	ps, err := eng1.Prepare(ctx, `from t | select { id, name }`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()
	if ps.parsed != nil {
		t.Fatal("expected planCache hit to leave ps.parsed == nil")
	}

	// Non-breaking DDL bumps epoch and exercises lazy re-parse + recompile.
	if _, err := eng1.Exec(ctx, `alter table t add extra = int default 0`); err != nil {
		t.Fatal(err)
	}
	rows, err := ps.Query(ctx)
	if err != nil {
		t.Fatalf("lazy re-parse after ADD COLUMN failed: %v", err)
	}
	_ = rows.Close()

	// Cross-engine tx rejection.
	rtx2, err := eng2.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx2.Close() }()
	if _, err := ps.QueryReadTx(ctx, rtx2); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("cross-engine QueryReadTx err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ps.QueryReadTx(ctx, &ReadTx{}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero-value ReadTx err = %v, want ErrInvalidArgument", err)
	}

	wtx2, err := eng2.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx2.Rollback() }()
	if _, err := ps.ExecWriteTx(ctx, wtx2); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("cross-engine ExecWriteTx err = %v, want ErrInvalidArgument", err)
	}

	// Breaking DDL causes clean recompile failure.
	if _, err := eng1.Exec(ctx, `alter table t drop column name`); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.Query(ctx); err == nil {
		t.Fatal("expected error after dropping referenced column name")
	}

	// Prepared DML rejected on ReadTx with ErrReadOnly; works with RETURNING on WriteTx.
	psDML, err := eng1.Prepare(ctx, `insert t [ { id = $1 } ] | returning { id }`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = psDML.Close() }()
	rtx1, err := eng1.BeginRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := psDML.QueryReadTx(ctx, rtx1, 2); !errors.Is(err, ErrReadOnly) {
		_ = rtx1.Close()
		t.Fatalf("DML on ReadTx err = %v, want ErrReadOnly", err)
	}
	_ = rtx1.Close()

	wtx1, err := eng1.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx1.Rollback() }()
	retRows, err := psDML.QueryWriteTx(ctx, wtx1, 2)
	if err != nil {
		t.Fatalf("QueryWriteTx DML RETURNING failed: %v", err)
	}
	if !retRows.Next() {
		_ = retRows.Close()
		t.Fatal("expected 1 returning row")
	}
	var gotID int64
	if err := retRows.Scan(&gotID); err != nil || gotID != 2 {
		_ = retRows.Close()
		t.Fatalf("returning id = (%d, %v), want (2, nil)", gotID, err)
	}
	_ = retRows.Close()

	if _, err := psDML.ExecWriteTx(ctx, wtx1, 3); err != nil {
		t.Fatalf("ExecWriteTx DML failed: %v", err)
	}
}
