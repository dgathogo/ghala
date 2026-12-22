package exec_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/catalog"
	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
)

func buildJoinExecDB(t *testing.T, cacheSizeBytes int64, numUsers int, toastBody bool) *testDB {
	t.Helper()
	ctx := t.Context()
	p := openTestPager(t, cacheSizeBytes)

	var usersTblRoot, usersOrgAgeRoot page.ID
	var ordersTblRoot, ordersUIDRoot page.ID

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		ut, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		usersTblRoot = ut.Root

		uoa, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		usersOrgAgeRoot = uoa.Root

		ot, err := btree.CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		ordersTblRoot = ot.Root

		oui, err := btree.CreateIndex(ctx, rw, false)
		if err != nil {
			return err
		}
		ordersUIDRoot = oui.Root
		return nil
	}); err != nil {
		t.Fatalf("create btrees: %v", err)
	}

	b := catalog.NewBuilder(1, page.ID(1))
	if err := b.AddTable(catalog.TableDef{
		Name:        "users",
		RootPageID:  usersTblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: ir.TypeText, Nullable: false},
			{Name: "bio", Type: ir.TypeText, Nullable: true},
			{Name: "org_id", Type: ir.TypeInt, Nullable: false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_users_org",
		TableName:  "users",
		RootPageID: usersOrgAgeRoot,
		Unique:     false,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "org_id"}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := b.AddTable(catalog.TableDef{
		Name:        "orders",
		RootPageID:  ordersTblRoot,
		ClusteredPK: true,
		PKColumns:   []string{"id"},
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "user_id", Type: ir.TypeInt, Nullable: true},
			{Name: "amount", Type: ir.TypeFloat, Nullable: false},
			{Name: "note", Type: ir.TypeText, Nullable: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddIndex(catalog.IndexDef{
		Name:       "idx_orders_uid",
		TableName:  "orders",
		RootPageID: ordersUIDRoot,
		Unique:     false,
		Keys:       []catalog.IndexKeyDef{{ColumnName: "user_id"}},
	}); err != nil {
		t.Fatal(err)
	}

	cat, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}

	uDef, _ := cat.Table("users")
	oDef, _ := cat.Table("orders")

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		ut := btree.Table{Root: usersTblRoot}
		uoa := btree.Index{Root: usersOrgAgeRoot, Unique: false}
		ot := btree.Table{Root: ordersTblRoot}
		oui := btree.Index{Root: ordersUIDRoot, Unique: false}

		for i := 1; i <= numUsers; i++ {
			bio := fmt.Sprintf("bio-%04d", i)
			if toastBody {
				bio = fmt.Sprintf("bio-%04d-", i) + strings.Repeat("t", 18000)
			}
			orgID := int64((i % 7) + 1)
			rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, uDef.RecordSchema(), []record.Value{
				record.IntValue(int64(i)),
				record.TextValue(fmt.Sprintf("user-%04d", i)),
				record.TextValue(bio),
				record.IntValue(orgID),
			}, record.DefaultInlineTargetBytes, nil)
			if err != nil {
				return err
			}
			if err := ut.Insert(ctx, rw, int64(i), rb); err != nil {
				return err
			}
			kb, err := record.EncodeKey(
				nil,
				[]record.KeyColumnSpec{{Type: record.TypeInt}},
				[]record.Value{record.IntValue(orgID)},
			)
			if err != nil {
				return err
			}
			if err := uoa.Insert(ctx, rw, kb, false, int64(i), nil); err != nil {
				return err
			}
		}

		// Insert orders for even user_ids + 2 orders per even user + 2 NULL user_id orders + 1 orphan user_id=numUsers+99.
		oid := int64(1)
		for i := 2; i <= numUsers; i += 2 {
			for rep := range 2 {
				note := fmt.Sprintf("note-%d-%d", i, rep)
				if toastBody {
					note = fmt.Sprintf("note-%d-%d-", i, rep) + strings.Repeat("n", 18000)
				}
				rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, oDef.RecordSchema(), []record.Value{
					record.IntValue(oid),
					record.IntValue(int64(i)),
					record.FloatValue(float64(i*10 + rep)),
					record.TextValue(note),
				}, record.DefaultInlineTargetBytes, nil)
				if err != nil {
					return err
				}
				if err := ot.Insert(ctx, rw, oid, rb); err != nil {
					return err
				}
				kb, err := record.EncodeKey(
					nil,
					[]record.KeyColumnSpec{{Type: record.TypeInt}},
					[]record.Value{record.IntValue(int64(i))},
				)
				if err != nil {
					return err
				}
				if err := oui.Insert(ctx, rw, kb, false, oid, nil); err != nil {
					return err
				}
				oid++
			}
		}
		for _, uid := range []record.Value{record.NullValue(), record.NullValue(), record.IntValue(int64(numUsers + 99))} {
			rb, _, err := record.EncodeRowWithTOASTTo(ctx, rw, oDef.RecordSchema(), []record.Value{
				record.IntValue(oid),
				uid,
				record.FloatValue(99.5),
				record.TextValue("special"),
			}, record.DefaultInlineTargetBytes, nil)
			if err != nil {
				return err
			}
			if err := ot.Insert(ctx, rw, oid, rb); err != nil {
				return err
			}
			kb, err := record.EncodeKey(nil, []record.KeyColumnSpec{{Type: record.TypeInt}}, []record.Value{uid})
			if err != nil {
				return err
			}
			if err := oui.Insert(ctx, rw, kb, false, oid, nil); err != nil {
				return err
			}
			oid++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return &testDB{pager: p, cat: cat}
}

func makeValuesNode(cols []ir.Column, rows [][]ir.Expr) *plan.PhysicalValues {
	proj := make([]uint16, len(cols))
	for i := range proj {
		proj[i] = uint16(i)
	}
	return &plan.PhysicalValues{Columns: cols, Rows: rows, ProjectedCols: proj}
}

func valRow(k record.Value, tag string) []ir.Expr {
	var kExpr ir.Expr
	if k.IsNull() {
		kExpr = &ir.Literal{Type: ir.TypeNull, Value: nil}
	} else if k.Type() == record.TypeInt {
		kExpr = &ir.Literal{Type: ir.TypeInt, Value: k.Int64()}
	} else {
		kExpr = &ir.Literal{Type: ir.TypeFloat, Value: k.Float64()}
	}
	return []ir.Expr{kExpr, &ir.Literal{Type: ir.TypeText, Value: tag}}
}

func runPhysicalPlan(t *testing.T, phys *plan.PhysicalPlan, ectx *exec.ExecContext) [][]record.Value {
	t.Helper()
	cp, err := exec.Build(phys)
	if err != nil {
		t.Fatalf("exec.Build: %v", err)
	}
	op, err := cp.NewExecution(ectx)
	if err != nil {
		t.Fatalf("NewExecution: %v", err)
	}
	return collectAllRows(t, op)
}

func formatRowsSorted(rows [][]record.Value) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		parts := make([]string, len(r))
		for j, v := range r {
			if v.IsNull() {
				parts[j] = "NULL"
			} else {
				switch v.Type() {
				case record.TypeInt:
					parts[j] = strconv.FormatInt(v.Int64(), 10)
				case record.TypeFloat:
					parts[j] = fmt.Sprintf("%.1f", v.Float64())
				case record.TypeText:
					parts[j] = v.Text()
				case record.TypeBool:
					parts[j] = strconv.FormatBool(v.Bool())
				default:
					parts[j] = v.Type().String()
				}
			}
		}
		out[i] = strings.Join(parts, "|")
	}
	sort.Strings(out)
	return out
}

func TestExecJoin_AllModesMatrix(t *testing.T) {
	// Test all 6 join modes across HashJoin (both BuildLeft=false and BuildLeft=true for inner)
	// and NestedLoopJoin, including:
	// - duplicates, NULL keys, true mixed-type int64(42) == float64(42.0)
	// - Residual rejecting equikey matches on outer/semi/anti!
	lCols := []ir.Column{
		{Name: "lk", Type: ir.TypeInt},
		{Name: "ltag", Type: ir.TypeText},
	}
	rCols := []ir.Column{
		{Name: "rk", Type: ir.TypeFloat},
		{Name: "rtag", Type: ir.TypeText},
	}

	lRows := [][]ir.Expr{
		valRow(record.IntValue(42), "L42a"),
		valRow(record.IntValue(42), "L42b"),
		valRow(record.IntValue(0), "L0"),
		valRow(record.IntValue(99), "L99"),
		valRow(record.NullValue(), "Lnull"),
	}
	rRows := [][]ir.Expr{
		valRow(record.FloatValue(42.0), "R42_keep"),
		valRow(record.FloatValue(42.0), "R42_drop"),
		valRow(record.FloatValue(math.Copysign(0, -1)), "Rneg0"),
		valRow(record.FloatValue(77.0), "R77"),
		valRow(record.NullValue(), "Rnull"),
	}

	// Residual: rtag != "R42_drop" (rejects R42_drop equikey matches!).
	residual := &ir.Binary{
		Op:    token.TokenNeq,
		Left:  &ir.ColumnRef{Index: 3, Name: "rtag", Type: ir.TypeText},
		Right: &ir.Literal{Value: "R42_drop", Type: ir.TypeText},
		Type:  ir.TypeBool,
	}

	wantBySide := map[string][]string{
		ir.JoinInner: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
		},
		ir.JoinLeft: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
			"99|L99|NULL|NULL",
			"NULL|Lnull|NULL|NULL",
		},
		ir.JoinRight: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
			"NULL|NULL|42.0|R42_drop",
			"NULL|NULL|77.0|R77",
			"NULL|NULL|NULL|Rnull",
		},
		ir.JoinFull: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
			"99|L99|NULL|NULL",
			"NULL|Lnull|NULL|NULL",
			"NULL|NULL|42.0|R42_drop",
			"NULL|NULL|77.0|R77",
			"NULL|NULL|NULL|Rnull",
		},
		ir.JoinSemi: {
			"0|L0",
			"42|L42a",
			"42|L42b",
		},
		ir.JoinAnti: {
			"99|L99",
			"NULL|Lnull",
		},
	}

	for _, side := range []string{ir.JoinInner, ir.JoinLeft, ir.JoinRight, ir.JoinFull, ir.JoinSemi, ir.JoinAnti} {
		outCols := append(slices.Clone(lCols), rCols...)
		if side == ir.JoinSemi || side == ir.JoinAnti {
			outCols = slices.Clone(lCols)
		}

		// HashJoin
		hj := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lCols, lRows),
			Right: makeValuesNode(rCols, rRows),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &ir.ColumnRef{Index: 0, Name: "lk"},
				RightExpr: &ir.ColumnRef{Index: 0, Name: "rk"},
			}},
			Residual: residual,
			Columns:  outCols,
		}
		memHJ := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		gotHJ := formatRowsSorted(
			runPhysicalPlan(t, &plan.PhysicalPlan{Root: hj, Schema: outCols}, &exec.ExecContext{Mem: memHJ}),
		)
		if !slices.Equal(gotHJ, wantBySide[side]) {
			t.Fatalf("HashJoin(%s) got:\n%v\nwant:\n%v", side, gotHJ, wantBySide[side])
		}
		if memHJ.Used() != 0 {
			t.Fatalf("HashJoin(%s) leaked memory: %d", side, memHJ.Used())
		}

		if side == ir.JoinInner {
			hjLeft := *hj
			hjLeft.BuildLeft = true
			gotHJL := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: &hjLeft, Schema: outCols}, nil))
			if !slices.Equal(gotHJL, wantBySide[side]) {
				t.Fatalf("HashJoin(inner, BuildLeft) got:\n%v\nwant:\n%v", gotHJL, wantBySide[side])
			}
		}

		// NestedLoopJoin (with full combined condition: lk == rk && residual)
		nljCond := &ir.Binary{
			Op: token.TokenAnd,
			Left: &ir.Binary{
				Op:    token.TokenEq,
				Left:  &ir.ColumnRef{Index: 0, Name: "lk"},
				Right: &ir.ColumnRef{Index: 2, Name: "rk"},
				Type:  ir.TypeBool,
			},
			Right: residual,
			Type:  ir.TypeBool,
		}
		nlj := &plan.PhysicalNestedLoopJoin{
			Left:     makeValuesNode(lCols, lRows),
			Right:    makeValuesNode(rCols, rRows),
			Side:     side,
			Residual: nljCond,
			Columns:  outCols,
		}
		memNLJ := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		gotNLJ := formatRowsSorted(
			runPhysicalPlan(t, &plan.PhysicalPlan{Root: nlj, Schema: outCols}, &exec.ExecContext{Mem: memNLJ}),
		)
		if !slices.Equal(gotNLJ, wantBySide[side]) {
			t.Fatalf("NestedLoopJoin(%s) got:\n%v\nwant:\n%v", side, gotNLJ, wantBySide[side])
		}
		if memNLJ.Used() != 0 {
			t.Fatalf("NestedLoopJoin(%s) leaked memory: %d", side, memNLJ.Used())
		}
	}

	// Residual-rejecting-ALL-matches edge case on LEFT/RIGHT/FULL/SEMI/ANTI:
	// equikey 42 == 42.0 matches, but Residual is false for 42!
	resReject42 := &ir.Binary{
		Op:    token.TokenNeq,
		Left:  &ir.ColumnRef{Index: 0, Name: "lk"},
		Right: &ir.Literal{Value: int64(42), Type: ir.TypeInt},
		Type:  ir.TypeBool,
	}
	lOne := [][]ir.Expr{valRow(record.IntValue(42), "L42")}
	rOne := [][]ir.Expr{valRow(record.FloatValue(42.0), "R42")}
	for _, side := range []string{ir.JoinLeft, ir.JoinRight, ir.JoinFull, ir.JoinSemi, ir.JoinAnti} {
		outCols := append(slices.Clone(lCols), rCols...)
		if side == ir.JoinSemi || side == ir.JoinAnti {
			outCols = slices.Clone(lCols)
		}
		hj := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lCols, lOne),
			Right: makeValuesNode(rCols, rOne),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &ir.ColumnRef{Index: 0, Name: "lk"},
				RightExpr: &ir.ColumnRef{Index: 0, Name: "rk"},
			}},
			Residual: resReject42,
			Columns:  outCols,
		}
		got := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hj, Schema: outCols}, nil))
		switch side {
		case ir.JoinLeft:
			if !slices.Equal(got, []string{"42|L42|NULL|NULL"}) {
				t.Fatalf("Left residual reject got %v", got)
			}
		case ir.JoinRight:
			if !slices.Equal(got, []string{"NULL|NULL|42.0|R42"}) {
				t.Fatalf("Right residual reject got %v", got)
			}
		case ir.JoinFull:
			if !slices.Equal(got, []string{"42|L42|NULL|NULL", "NULL|NULL|42.0|R42"}) {
				t.Fatalf("Full residual reject got %v", got)
			}
		case ir.JoinSemi:
			if len(got) != 0 {
				t.Fatalf("Semi residual reject got %v, want empty", got)
			}
		case ir.JoinAnti:
			if !slices.Equal(got, []string{"42|L42"}) {
				t.Fatalf("Anti residual reject got %v", got)
			}
		}
	}
}

func TestExecJoin_EmptySides(t *testing.T) {
	lCols := []ir.Column{{Name: "a", Type: ir.TypeInt}}
	rCols := []ir.Column{{Name: "b", Type: ir.TypeInt}}
	nonEmptyL := [][]ir.Expr{{&ir.Literal{Value: int64(1), Type: ir.TypeInt}}}
	nonEmptyR := [][]ir.Expr{{&ir.Literal{Value: int64(2), Type: ir.TypeInt}}}

	for _, side := range []string{ir.JoinInner, ir.JoinLeft, ir.JoinRight, ir.JoinFull, ir.JoinSemi, ir.JoinAnti} {
		outCols := append(slices.Clone(lCols), rCols...)
		if side == ir.JoinSemi || side == ir.JoinAnti {
			outCols = slices.Clone(lCols)
		}
		// Empty Left + NonEmpty Right.
		hjEmptyL := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lCols, nil),
			Right: makeValuesNode(rCols, nonEmptyR),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &ir.ColumnRef{Index: 0, Name: "a"},
				RightExpr: &ir.ColumnRef{Index: 0, Name: "b"},
			}},
			Columns: outCols,
		}
		gotEL := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hjEmptyL, Schema: outCols}, nil))
		wantEL := []string{}
		if side == ir.JoinRight || side == ir.JoinFull {
			wantEL = []string{"NULL|2"}
		}
		if !slices.Equal(gotEL, wantEL) {
			t.Fatalf("EmptyLeft HashJoin(%s) = %v, want %v", side, gotEL, wantEL)
		}

		// NonEmpty Left + Empty Right.
		hjEmptyR := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lCols, nonEmptyL),
			Right: makeValuesNode(rCols, nil),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &ir.ColumnRef{Index: 0, Name: "a"},
				RightExpr: &ir.ColumnRef{Index: 0, Name: "b"},
			}},
			Columns: outCols,
		}
		gotER := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hjEmptyR, Schema: outCols}, nil))
		wantER := []string{}
		switch side {
		case ir.JoinLeft, ir.JoinFull:
			wantER = []string{"1|NULL"}
		case ir.JoinAnti:
			wantER = []string{"1"}
		}
		if !slices.Equal(gotER, wantER) {
			t.Fatalf("EmptyRight HashJoin(%s) = %v, want %v", side, gotER, wantER)
		}
	}
}

func sumOpPagesRead(op exec.Operator) int64 {
	total := op.Stats().PagesRead
	for _, ch := range op.Children() {
		total += sumOpPagesRead(ch)
	}
	return total
}

func TestExecJoin_IndexNestedLoopAnd16FramePool(t *testing.T) {
	// 16-frame buffer pool (16 * 8192 = 128 KiB) with 400 users + TOASTed bio/note!
	const numUsers = 400
	db := buildJoinExecDB(t, int64(pager.MinCacheFrames)*page.PageSize, numUsers, true)

	// 1. INLJ via secondary index idx_orders_uid across all 400 users (INNER, LEFT, SEMI, ANTI).
	qInner := `from users | join orders (users.id == orders.user_id) | select { users.id, orders.id }`
	rowsInner, _, physInner := runQuery(t, db, qInner, nil)
	if !strings.Contains(physInner.Explain(), "IndexNestedLoopJoin") {
		t.Fatalf("expected IndexNestedLoopJoin, got:\n%s", physInner.Explain())
	}
	// Even users 2..400 each have 2 orders = 400 rows.
	if len(rowsInner) != 400 {
		t.Fatalf("16-frame INLJ inner got %d rows, want 400", len(rowsInner))
	}

	qLeft := `from users | join side:left orders (users.id == orders.user_id && orders.amount > 100.0) | select { users.id, orders.id }`
	rowsLeft, _, physLeft := runQuery(t, db, qLeft, nil)
	if !strings.Contains(physLeft.Explain(), "IndexNestedLoopJoin") {
		t.Fatalf("expected IndexNestedLoopJoin for left join, got:\n%s", physLeft.Explain())
	}
	if len(rowsLeft) < numUsers {
		t.Fatalf("16-frame INLJ left got %d rows, want >= %d", len(rowsLeft), numUsers)
	}

	qSemi := `from users | join side:semi orders (users.id == orders.user_id) | select { users.id }`
	rowsSemi, _, physSemi := runQuery(t, db, qSemi, nil)
	if !strings.Contains(physSemi.Explain(), "IndexNestedLoopJoin") {
		t.Fatalf("expected IndexNestedLoopJoin for semi join, got:\n%s", physSemi.Explain())
	}
	if len(rowsSemi) != 200 {
		t.Fatalf("16-frame INLJ semi got %d rows, want 200", len(rowsSemi))
	}

	qAnti := `from users | join side:left orders (users.id == orders.user_id) | filter orders.id == null | select { users.id }`
	rowsAnti, _, physAnti := runQuery(t, db, qAnti, nil)
	if !strings.Contains(physAnti.Explain(), "side=anti") ||
		!strings.Contains(physAnti.Explain(), "IndexNestedLoopJoin") {
		t.Fatalf("expected anti IndexNestedLoopJoin, got:\n%s", physAnti.Explain())
	}
	if len(rowsAnti) != 200 {
		t.Fatalf("16-frame INLJ anti got %d rows, want 200", len(rowsAnti))
	}

	// 2. TOAST-skipping join column pruning: unprojected bio & note read ZERO TOAST overflow pages!
	_, opPruned, _ := runQuery(
		t,
		db,
		`from orders | filter orders.id <= 10 | join users (orders.user_id == users.id) | select { orders.id, users.name }`,
		nil,
	)
	_, opWithBio, _ := runQuery(
		t,
		db,
		`from orders | filter orders.id <= 10 | join users (orders.user_id == users.id) | select { orders.id, users.bio, orders.note }`,
		nil,
	)
	prunedPages := sumOpPagesRead(opPruned)
	toastPages := sumOpPagesRead(opWithBio)
	if toastPages <= prunedPages+20 {
		t.Fatalf("expected TOAST pruning to skip overflow pages: pruned=%d, withToast=%d",
			prunedPages, toastPages)
	}
}

func TestExecJoin_WorkMemAndConcurrency(t *testing.T) {
	// 1. Tight WorkMem on HashJoin & NestedLoopJoin returns ErrMemoryLimitExceeded and releases 100% of memory.
	lCols := []ir.Column{{Name: "id", Type: ir.TypeInt}, {Name: "pad", Type: ir.TypeText}}
	rCols := []ir.Column{{Name: "id", Type: ir.TypeInt}, {Name: "pad", Type: ir.TypeText}}
	var rows [][]ir.Expr
	bigPad := strings.Repeat("x", 512)
	for i := range 200 {
		rows = append(rows, []ir.Expr{
			&ir.Literal{Value: int64(i), Type: ir.TypeInt},
			&ir.Literal{Value: bigPad, Type: ir.TypeText},
		})
	}
	outCols := append(slices.Clone(lCols), rCols...)

	for _, useNLJ := range []bool{false, true} {
		var root plan.PhysicalNode
		if useNLJ {
			root = &plan.PhysicalNestedLoopJoin{
				Left:    makeValuesNode(lCols, rows[:5]),
				Right:   makeValuesNode(rCols, rows),
				Side:    ir.JoinInner,
				Columns: outCols,
			}
		} else {
			root = &plan.PhysicalHashJoin{
				Left:  makeValuesNode(lCols, rows[:5]),
				Right: makeValuesNode(rCols, rows),
				Side:  ir.JoinInner,
				EquiKeys: []plan.JoinKeyPair{{
					LeftExpr:  &ir.ColumnRef{Index: 0, Name: "id"},
					RightExpr: &ir.ColumnRef{Index: 0, Name: "id"},
				}},
				Columns: outCols,
			}
		}
		cp, err := exec.Build(&plan.PhysicalPlan{Root: root, Schema: outCols})
		if err != nil {
			t.Fatal(err)
		}
		tightMem := eval.NewMemoryAccount(4096, nil)
		op, err := cp.NewExecution(&exec.ExecContext{Mem: tightMem})
		if err != nil {
			t.Fatal(err)
		}
		err = op.Open(t.Context())
		if err == nil {
			_, err = op.Next(t.Context())
		}
		if !errors.Is(err, eval.ErrMemoryLimitExceeded) {
			t.Fatalf("useNLJ=%v: err = %v, want ErrMemoryLimitExceeded", useNLJ, err)
		}
		_ = op.Close()
		if tightMem.Used() != 0 {
			t.Fatalf("useNLJ=%v: tightMem.Used() = %d after error+Close, want 0", useNLJ, tightMem.Used())
		}

		// Also verify early Close() mid-run releases 100% of WorkMem.
		fullMem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
		opEarly, err := cp.NewExecution(&exec.ExecContext{Mem: fullMem})
		if err != nil {
			t.Fatal(err)
		}
		if err := opEarly.Open(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := opEarly.Next(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := opEarly.Close(); err != nil {
			t.Fatal(err)
		}
		if fullMem.Used() != 0 {
			t.Fatalf("useNLJ=%v: fullMem.Used() = %d after early Close, want 0", useNLJ, fullMem.Used())
		}
	}

	// 2. Concurrent execution sharing ONE *CompiledPlan under -race (plus Rebind).
	db := buildJoinExecDB(t, 4*1024*1024, 30, false)
	cp, _ := compileAndBuild(
		t,
		db.cat,
		`from users | join orders (users.id == orders.user_id) | filter orders.amount > $1 | select { users.id, orders.amount }`,
	)

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			thresh := float64((gid%3)*50 + 10)
			if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
				mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
				op, err := cp.NewExecution(&exec.ExecContext{
					PageReader: rtx,
					Catalog:    db.cat,
					Mem:        mem,
					Params:     eval.Params{record.FloatValue(thresh)},
				})
				if err != nil {
					return err
				}
				if err := op.Open(context.Background()); err != nil {
					return err
				}
				// Read 1 batch then Rebind & Close!
				_, err = op.Next(context.Background())
				if err != nil {
					_ = op.Close()
					return err
				}
				if err := op.Rebind(eval.Params{record.FloatValue(thresh + 10)}); err != nil {
					_ = op.Close()
					return err
				}
				if err := op.Open(context.Background()); err != nil {
					_ = op.Close()
					return err
				}
				for {
					ch, err := op.Next(context.Background())
					if err != nil {
						_ = op.Close()
						return err
					}
					if ch == nil {
						break
					}
				}
				if err := op.Close(); err != nil {
					return err
				}
				if mem.Used() != 0 {
					return fmt.Errorf("mem leak: %d", mem.Used())
				}
				return nil
			}); err != nil {
				t.Errorf("goroutine %d: %v", gid, err)
			}
		}(g)
	}
	wg.Wait()
}

func TestExecJoin_MultiBatchCompositeAndParamINLJ(t *testing.T) {
	// 1. > DefaultBatchSize (1024) output rows across HashJoin & NestedLoopJoin (tests multi-chunk pause/resume).
	lCols := []ir.Column{{Name: "k1", Type: ir.TypeInt}, {Name: "k2", Type: ir.TypeText}}
	rCols := []ir.Column{{Name: "k1", Type: ir.TypeFloat}, {Name: "k2", Type: ir.TypeText}}

	var lRows, rRows [][]ir.Expr
	for i := range 600 {
		lRows = append(lRows, []ir.Expr{
			&ir.Literal{Value: int64(i % 20), Type: ir.TypeInt},
			&ir.Literal{Value: fmt.Sprintf("g%d", i%5), Type: ir.TypeText},
		})
	}
	for i := range 60 {
		rRows = append(rRows, []ir.Expr{
			&ir.Literal{Value: float64(i % 20), Type: ir.TypeFloat},
			&ir.Literal{Value: fmt.Sprintf("g%d", i%5), Type: ir.TypeText},
		})
	}
	outCols := append(slices.Clone(lCols), rCols...)

	hj := &plan.PhysicalHashJoin{
		Left:  makeValuesNode(lCols, lRows),
		Right: makeValuesNode(rCols, rRows),
		Side:  ir.JoinFull,
		EquiKeys: []plan.JoinKeyPair{
			{LeftExpr: &ir.ColumnRef{Index: 0}, RightExpr: &ir.ColumnRef{Index: 0}},
			{LeftExpr: &ir.ColumnRef{Index: 1}, RightExpr: &ir.ColumnRef{Index: 1}},
		},
		Columns: outCols,
	}
	mem := eval.NewMemoryAccount(eval.DefaultWorkMemBytes, nil)
	gotHJ := runPhysicalPlan(t, &plan.PhysicalPlan{Root: hj, Schema: outCols}, &exec.ExecContext{Mem: mem})
	// Each (i%20, i%5) matches 3 rows in rRows (since 20 and 5 have lcm 20: 60/20 = 3) -> 600 * 3 = 1800 rows!
	if len(gotHJ) != 1800 {
		t.Fatalf("multi-batch composite HashJoin got %d rows, want 1800", len(gotHJ))
	}
	if mem.Used() != 0 {
		t.Fatalf("mem leak: %d", mem.Used())
	}

	// 2. INLJ with user parameter $1 pushed into Right filter (ParamOffset > 0) + Left HasSel filter!
	db := buildJoinExecDB(t, 4*1024*1024, 20, false)
	qParamINLJ := `from users | filter users.id <= 6 | join orders (users.id == orders.user_id && orders.amount > $1) | select { users.id, orders.amount }`
	rows, _, phys := runQuery(t, db, qParamINLJ, eval.Params{record.FloatValue(40.0)})
	if !strings.Contains(phys.Explain(), "IndexNestedLoopJoin") {
		t.Fatalf("expected IndexNestedLoopJoin, got:\n%s", phys.Explain())
	}
	// Users 2, 4, 6 have orders: user 2 (20,21), user 4 (40,41 -> 41>40), user 6 (60,61 -> both>40) => 3 rows!
	if len(rows) != 3 {
		t.Fatalf("param INLJ got %d rows (%v), want 3", len(rows), formatRowsSorted(rows))
	}
}

func TestExecJoin_RegressionsCoalesceSemiStructEnumAndFullEmpty(t *testing.T) {
	// 1. Coalesce null-rejection bug end-to-end: unmatched user id=1 MUST be preserved in LEFT JOIN,
	// and `join side:left logs (coalesce ... true) | filter logs.user_id == null` MUST preserve user 1
	// matched against a log row with user_id=NULL (must NOT become JoinAnti!).
	db := buildJoinExecDB(t, 4*1024*1024, 3, false)
	// User 1 has NO orders; User 2 has 2 orders; orders also has 2 rows with user_id=NULL.
	qCoalesce1 := `from users | join side:left orders (users.id == orders.user_id) | filter (coalesce (orders.note == "ok" && users.id == 1) true) | select { users.id }`
	rowsC1, _, physC1 := runQuery(t, db, qCoalesce1, nil)
	if !strings.Contains(physC1.Explain(), "side=left") {
		t.Fatalf("expected side=left, got:\n%s", physC1.Explain())
	}
	// User 1 has no orders -> NULL && true -> NULL -> coalesce(NULL, true) = true (preserved!).
	// Users 2, 3 evaluate orders.note=="ok" && false -> false -> coalesce(false, true) = false.
	if len(rowsC1) != 1 || rowsC1[0][0].Int64() != 1 {
		t.Fatalf("coalesce LEFT JOIN got %v, want [1]", formatRowsSorted(rowsC1))
	}

	qCoalesce2 := `from users | join side:left orders (users.id == orders.user_id) | filter (coalesce (orders.note | in ["a", "b"]) true) | select { users.id }`
	rowsC2, _, physC2 := runQuery(t, db, qCoalesce2, nil)
	if !strings.Contains(physC2.Explain(), "side=left") {
		t.Fatalf("expected side=left for `in`, got:\n%s", physC2.Explain())
	}
	// Users 1 and 3 have NULL orders.note -> coalesce(NULL, true) = true!
	if got := formatRowsSorted(rowsC2); !slices.Equal(got, []string{"1", "3"}) {
		t.Fatalf("coalesce `in` LEFT JOIN got %v, want [1 3]", got)
	}

	// Direct Call("std.coalesce") end-to-end verification (must preserve user 1!).
	uSchema, _ := db.cat.Schema("users")
	oSchema, _ := db.cat.Schema("orders")
	stdCoalescePipe := &ir.Pipeline{
		Source:  "users",
		Columns: uSchema,
		Transforms: []ir.Transform{
			&ir.Join{
				Table: "orders",
				Side:  ir.JoinLeft,
				On: &ir.Binary{
					Op:    token.TokenEq,
					Left:  &ir.ColumnRef{Index: 0, Name: "users.id", Type: ir.TypeInt},
					Right: &ir.ColumnRef{Index: 5, Name: "orders.user_id", Type: ir.TypeInt},
					Type:  ir.TypeBool,
				},
				Columns: oSchema,
			},
			&ir.Filter{
				Predicate: &ir.Call{
					Func: "std.coalesce",
					Type: ir.TypeBool,
					Args: []ir.CallArg{
						{
							Value: &ir.Binary{
								Op: token.TokenAnd,
								Left: &ir.Binary{
									Op:    token.TokenEq,
									Left:  &ir.ColumnRef{Index: 7, Name: "orders.note", Type: ir.TypeText},
									Right: &ir.Literal{Value: "ok", Type: ir.TypeText},
									Type:  ir.TypeBool,
								},
								Right: &ir.Binary{
									Op:    token.TokenEq,
									Left:  &ir.ColumnRef{Index: 0, Name: "users.id", Type: ir.TypeInt},
									Right: &ir.Literal{Value: int64(1), Type: ir.TypeInt},
									Type:  ir.TypeBool,
								},
								Type: ir.TypeBool,
							},
						},
						{Value: &ir.Literal{Value: true, Type: ir.TypeBool}},
					},
				},
			},
		},
	}
	physStdC, err := plan.OptimizeQuery(
		stdCoalescePipe,
		plan.OptimizeOptions{Catalog: db.cat, Folder: execPlanFolder{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(physStdC.Explain(), "side=left") {
		t.Fatalf("std.coalesce MUST keep side=left, got:\n%s", physStdC.Explain())
	}
	var stdRows [][]record.Value
	if err := db.pager.View(t.Context(), func(rtx *pager.ReadTx) error {
		stdRows = runPhysicalPlan(t, physStdC, &exec.ExecContext{PageReader: rtx, Catalog: db.cat})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(stdRows) != 1 || stdRows[0][0].Int64() != 1 {
		t.Fatalf("std.coalesce LEFT JOIN got %v, want user 1", formatRowsSorted(stdRows))
	}

	qCoalesceAnti := `from users | filter users.id == 1 | join side:left orders (coalesce (orders.note == "ok" && users.id == 1) true) | filter orders.user_id == null | select { users.id }`
	rowsAnti, _, physAnti := runQuery(t, db, qCoalesceAnti, nil)
	if strings.Contains(physAnti.Explain(), "side=anti") {
		t.Fatalf("MUST NOT rewrite to side=anti:\n%s", physAnti.Explain())
	}
	// All orders rows have non-null note != "ok" -> coalesce(false, true)=false -> 1 NULL-padded row for user 1.
	if len(rowsAnti) != 1 || rowsAnti[0][0].Int64() != 1 {
		t.Fatalf("coalesce On + user_id==null got %v, want [1]", formatRowsSorted(rowsAnti))
	}

	// Direct Call("std.coalesce") in join On with a matching right row whose uid is NULL:
	// JoinLeft preserves (1, NULL, "ok") -> filter r.uid == null returns 1 row (whereas unsound JoinAnti would return 0!).
	l1Cols := []ir.Column{{Name: "id", Type: ir.TypeInt}}
	r1Cols := []ir.Column{{Name: "uid", Type: ir.TypeInt}, {Name: "tag", Type: ir.TypeText}}
	stdOnPipe := &ir.Pipeline{
		Relation: &ir.Relation{
			Columns: l1Cols,
			Rows:    [][]ir.Expr{{&ir.Literal{Value: int64(1), Type: ir.TypeInt}}},
		},
		Columns: l1Cols,
		Transforms: []ir.Transform{
			&ir.Join{
				Side: ir.JoinLeft,
				Relation: &ir.Pipeline{
					Relation: &ir.Relation{
						Columns: r1Cols,
						Rows: [][]ir.Expr{{
							&ir.Literal{Type: ir.TypeNull, Value: nil},
							&ir.Literal{Value: "ok", Type: ir.TypeText},
						}},
					},
					Columns: r1Cols,
				},
				On: &ir.Call{
					Func: "std.coalesce",
					Type: ir.TypeBool,
					Args: []ir.CallArg{
						{
							Value: &ir.Binary{
								Op: token.TokenAnd,
								Left: &ir.Binary{
									Op:    token.TokenEq,
									Left:  &ir.ColumnRef{Index: 2, Name: "r.tag", Type: ir.TypeText},
									Right: &ir.Literal{Value: "ok", Type: ir.TypeText},
									Type:  ir.TypeBool,
								},
								Right: &ir.Binary{
									Op:    token.TokenEq,
									Left:  &ir.ColumnRef{Index: 0, Name: "l.id", Type: ir.TypeInt},
									Right: &ir.Literal{Value: int64(1), Type: ir.TypeInt},
									Type:  ir.TypeBool,
								},
								Type: ir.TypeBool,
							},
						},
						{Value: &ir.Literal{Value: true, Type: ir.TypeBool}},
					},
				},
				Columns: []ir.Column{
					{Name: "r.uid", Segments: []string{"r", "uid"}, Type: ir.TypeInt},
					{Name: "r.tag", Segments: []string{"r", "tag"}, Type: ir.TypeText},
				},
			},
			&ir.Filter{Predicate: &ir.IsNull{
				Expr: &ir.ColumnRef{Index: 1, Name: "r.uid", Type: ir.TypeInt},
			}},
		},
	}
	physStdOn, err := plan.OptimizeQuery(stdOnPipe, plan.OptimizeOptions{Folder: execPlanFolder{}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(physStdOn.Explain(), "side=anti") {
		t.Fatalf("std.coalesce in On MUST NOT rewrite to side=anti:\n%s", physStdOn.Explain())
	}
	gotStdOn := runPhysicalPlan(t, physStdOn, nil)
	if len(gotStdOn) != 1 || gotStdOn[0][0].Int64() != 1 || gotStdOn[0][2].Text() != "ok" {
		t.Fatalf("std.coalesce On + uid==null got %v, want [(1, NULL, ok)]", formatRowsSorted(gotStdOn))
	}

	// 2. SEMI/ANTI join Residual referencing right-side TypeComposite struct field (FieldID).
	lStructCols := []ir.Column{{Name: "id", Type: ir.TypeInt}}
	rStructCols := []ir.Column{
		{Name: "uid", Type: ir.TypeInt},
		{
			Name: "meta",
			Type: ir.TypeComposite,
			Fields: []ir.Column{
				{Name: "code", Type: ir.TypeInt, FieldID: 10},
			},
		},
	}
	lStructRows := [][]ir.Expr{
		{&ir.Literal{Value: int64(1), Type: ir.TypeInt}},
		{&ir.Literal{Value: int64(2), Type: ir.TypeInt}},
	}
	rStructRows := [][]ir.Expr{
		{
			&ir.Literal{Value: int64(1), Type: ir.TypeInt},
			&ir.Tuple{
				Type: ir.TypeComposite,
				Fields: []ir.TupleField{
					{Name: "code", Value: &ir.Literal{Value: int64(99), Type: ir.TypeInt}, Type: ir.TypeInt},
				},
			},
		},
		{
			&ir.Literal{Value: int64(2), Type: ir.TypeInt},
			&ir.Tuple{
				Type: ir.TypeComposite,
				Fields: []ir.TupleField{
					{Name: "code", Value: &ir.Literal{Value: int64(7), Type: ir.TypeInt}, Type: ir.TypeInt},
				},
			},
		},
	}
	structResidual := &ir.Binary{
		Op:    token.TokenEq,
		Left:  &ir.ColumnRef{Index: 2, Path: []int{10}, Name: "meta.code", Type: ir.TypeInt},
		Right: &ir.Literal{Value: int64(99), Type: ir.TypeInt},
		Type:  ir.TypeBool,
	}
	for _, side := range []string{ir.JoinSemi, ir.JoinAnti} {
		hjStruct := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lStructCols, lStructRows),
			Right: makeValuesNode(rStructCols, rStructRows),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
				RightExpr: &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
			}},
			Residual: structResidual,
			Columns:  lStructCols,
		}
		gotHJ := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hjStruct, Schema: lStructCols}, nil))
		want := []string{"1"}
		if side == ir.JoinAnti {
			want = []string{"2"}
		}
		if !slices.Equal(gotHJ, want) {
			t.Fatalf("HashJoin(%s) struct residual = %v, want %v", side, gotHJ, want)
		}

		nljStruct := &plan.PhysicalNestedLoopJoin{
			Left:  makeValuesNode(lStructCols, lStructRows),
			Right: makeValuesNode(rStructCols, rStructRows),
			Side:  side,
			Residual: &ir.Binary{
				Op: token.TokenAnd,
				Left: &ir.Binary{
					Op:    token.TokenEq,
					Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeInt},
					Right: &ir.ColumnRef{Index: 1, Type: ir.TypeInt},
					Type:  ir.TypeBool,
				},
				Right: structResidual,
				Type:  ir.TypeBool,
			},
			Columns: lStructCols,
		}
		gotNLJ := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: nljStruct, Schema: lStructCols}, nil))
		if !slices.Equal(gotNLJ, want) {
			t.Fatalf("NestedLoopJoin(%s) struct residual = %v, want %v", side, gotNLJ, want)
		}
	}

	// 3. Mismatched EnumID rejection in both HashJoin and NestedLoopJoin.
	lEnumCols := []ir.Column{{Name: "e1", Type: ir.TypeEnum, EnumID: 1}}
	rEnumCols := []ir.Column{{Name: "e2", Type: ir.TypeEnum, EnumID: 2}}
	lEnumRows := [][]ir.Expr{{&ir.EnumRef{EnumID: 1, Value: 1, Type: ir.TypeEnum}}}
	rEnumRows := [][]ir.Expr{{&ir.EnumRef{EnumID: 2, Value: 1, Type: ir.TypeEnum}}}
	outEnumCols := append(slices.Clone(lEnumCols), rEnumCols...)

	hjEnum := &plan.PhysicalHashJoin{
		Left:  makeValuesNode(lEnumCols, lEnumRows),
		Right: makeValuesNode(rEnumCols, rEnumRows),
		Side:  ir.JoinInner,
		EquiKeys: []plan.JoinKeyPair{{
			LeftExpr:    &ir.ColumnRef{Index: 0, Type: ir.TypeEnum, EnumID: 1},
			RightExpr:   &ir.ColumnRef{Index: 0, Type: ir.TypeEnum, EnumID: 2},
			LeftEnumID:  1,
			RightEnumID: 2,
		}},
		Columns: outEnumCols,
	}
	cpEnumHJ, err := exec.Build(&plan.PhysicalPlan{Root: hjEnum, Schema: outEnumCols})
	if err != nil {
		t.Fatal(err)
	}
	opEnumHJ, err := cpEnumHJ.NewExecution(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := opEnumHJ.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := opEnumHJ.Next(t.Context()); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("HashJoin mismatched EnumID err = %v, want ErrTypeMismatch", err)
	}
	_ = opEnumHJ.Close()

	nljEnum := &plan.PhysicalNestedLoopJoin{
		Left:  makeValuesNode(lEnumCols, lEnumRows),
		Right: makeValuesNode(rEnumCols, rEnumRows),
		Side:  ir.JoinInner,
		Residual: &ir.Binary{
			Op:    token.TokenEq,
			Left:  &ir.ColumnRef{Index: 0, Type: ir.TypeEnum, EnumID: 1},
			Right: &ir.ColumnRef{Index: 1, Type: ir.TypeEnum, EnumID: 2},
			Type:  ir.TypeBool,
		},
		Columns: outEnumCols,
	}
	cpEnumNLJ, err := exec.Build(&plan.PhysicalPlan{Root: nljEnum, Schema: outEnumCols})
	if err != nil {
		t.Fatal(err)
	}
	opEnumNLJ, err := cpEnumNLJ.NewExecution(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := opEnumNLJ.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := opEnumNLJ.Next(t.Context()); !errors.Is(err, record.ErrTypeMismatch) {
		t.Fatalf("NestedLoopJoin mismatched EnumID err = %v, want ErrTypeMismatch", err)
	}
	_ = opEnumNLJ.Close()
}

func TestExecJoin_FullJoinNullRejectingFilters(t *testing.T) {
	db := buildJoinExecDB(t, 4*1024*1024, 3, false)
	// Users: 1 (no orders), 2 (2 orders), 3 (no orders).
	// Orders: 2 for user 2, 2 with user_id=NULL, 1 orphan with user_id=102.

	// (a) Right-only null-rejecting filter simplifies FULL -> RIGHT and preserves unmatched right rows.
	qRight := `from users | join side:full orders (users.id == orders.user_id) | filter orders.id > 0 | select { users.id, orders.id }`
	rowsR, _, physR := runQuery(t, db, qRight, nil)
	if !strings.Contains(physR.Explain(), "side=right") {
		t.Fatalf("FULL+right filter expected side=right, got:\n%s", physR.Explain())
	}
	if len(rowsR) != 5 {
		t.Fatalf("FULL+right filter got %d rows (%v), want 5", len(rowsR), formatRowsSorted(rowsR))
	}
	unmatchedRight := 0
	for _, r := range rowsR {
		if r[0].IsNull() && !r[1].IsNull() {
			unmatchedRight++
		}
	}
	if unmatchedRight != 3 {
		t.Fatalf("FULL+right filter unmatched right rows = %d, want 3", unmatchedRight)
	}

	// (b) Left-only null-rejecting filter simplifies FULL -> LEFT and preserves unmatched left rows.
	qLeft := `from users | join side:full orders (users.id == orders.user_id) | filter users.id > 0 | select { users.id, orders.id }`
	rowsL, _, physL := runQuery(t, db, qLeft, nil)
	if !strings.Contains(physL.Explain(), "side=left") {
		t.Fatalf("FULL+left filter expected side=left, got:\n%s", physL.Explain())
	}
	if len(rowsL) != 4 {
		t.Fatalf("FULL+left filter got %d rows (%v), want 4", len(rowsL), formatRowsSorted(rowsL))
	}
	unmatchedLeft := 0
	for _, r := range rowsL {
		if !r[0].IsNull() && r[1].IsNull() {
			unmatchedLeft++
		}
	}
	if unmatchedLeft != 2 {
		t.Fatalf("FULL+left filter unmatched left rows = %d, want 2", unmatchedLeft)
	}

	// (c) Both null-rejecting simplifies FULL -> INNER and keeps only matched rows.
	qInner := `from users | join side:full orders (users.id == orders.user_id) | filter (users.id > 0 && orders.id > 0) | select { users.id, orders.id }`
	rowsI, _, physI := runQuery(t, db, qInner, nil)
	if !strings.Contains(physI.Explain(), "side=inner") {
		t.Fatalf("FULL+both filter expected side=inner, got:\n%s", physI.Explain())
	}
	if len(rowsI) != 2 {
		t.Fatalf("FULL+both filter got %d rows (%v), want 2", len(rowsI), formatRowsSorted(rowsI))
	}
}
