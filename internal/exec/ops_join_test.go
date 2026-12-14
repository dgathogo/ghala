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
	"ghala.dev/internal/exec"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/plan"
	"ghala.dev/internal/prql"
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
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "name", Type: prql.TypeText, Nullable: false},
			{Name: "bio", Type: prql.TypeText, Nullable: true},
			{Name: "org_id", Type: prql.TypeInt, Nullable: false},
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
			{Name: "id", Type: prql.TypeInt, PrimaryKey: true, Nullable: false},
			{Name: "user_id", Type: prql.TypeInt, Nullable: true},
			{Name: "amount", Type: prql.TypeFloat, Nullable: false},
			{Name: "note", Type: prql.TypeText, Nullable: true},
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

func makeValuesNode(cols []prql.Column, rows [][]prql.Expr) *plan.PhysicalValues {
	proj := make([]uint16, len(cols))
	for i := range proj {
		proj[i] = uint16(i)
	}
	return &plan.PhysicalValues{Columns: cols, Rows: rows, ProjectedCols: proj}
}

func valRow(k record.Value, tag string) []prql.Expr {
	var kExpr prql.Expr
	if k.IsNull() {
		kExpr = &prql.Literal{Type: prql.TypeNull, Value: nil}
	} else if k.Type() == record.TypeInt {
		kExpr = &prql.Literal{Type: prql.TypeInt, Value: k.Int64()}
	} else {
		kExpr = &prql.Literal{Type: prql.TypeFloat, Value: k.Float64()}
	}
	return []prql.Expr{kExpr, &prql.Literal{Type: prql.TypeText, Value: tag}}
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
	lCols := []prql.Column{
		{Name: "lk", Type: prql.TypeInt},
		{Name: "ltag", Type: prql.TypeText},
	}
	rCols := []prql.Column{
		{Name: "rk", Type: prql.TypeFloat},
		{Name: "rtag", Type: prql.TypeText},
	}

	lRows := [][]prql.Expr{
		valRow(record.IntValue(42), "L42a"),
		valRow(record.IntValue(42), "L42b"),
		valRow(record.IntValue(0), "L0"),
		valRow(record.IntValue(99), "L99"),
		valRow(record.NullValue(), "Lnull"),
	}
	rRows := [][]prql.Expr{
		valRow(record.FloatValue(42.0), "R42_keep"),
		valRow(record.FloatValue(42.0), "R42_drop"),
		valRow(record.FloatValue(math.Copysign(0, -1)), "Rneg0"),
		valRow(record.FloatValue(77.0), "R77"),
		valRow(record.NullValue(), "Rnull"),
	}

	// Residual: rtag != "R42_drop" (rejects R42_drop equikey matches!).
	residual := &prql.Binary{
		Op:    token.TokenNeq,
		Left:  &prql.ColumnRef{Index: 3, Name: "rtag", Type: prql.TypeText},
		Right: &prql.Literal{Value: "R42_drop", Type: prql.TypeText},
		Type:  prql.TypeBool,
	}

	wantBySide := map[string][]string{
		prql.JoinInner: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
		},
		prql.JoinLeft: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
			"99|L99|NULL|NULL",
			"NULL|Lnull|NULL|NULL",
		},
		prql.JoinRight: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
			"NULL|NULL|42.0|R42_drop",
			"NULL|NULL|77.0|R77",
			"NULL|NULL|NULL|Rnull",
		},
		prql.JoinFull: {
			"0|L0|0.0|Rneg0",
			"42|L42a|42.0|R42_keep",
			"42|L42b|42.0|R42_keep",
			"99|L99|NULL|NULL",
			"NULL|Lnull|NULL|NULL",
			"NULL|NULL|42.0|R42_drop",
			"NULL|NULL|77.0|R77",
			"NULL|NULL|NULL|Rnull",
		},
		prql.JoinSemi: {
			"0|L0",
			"42|L42a",
			"42|L42b",
		},
		prql.JoinAnti: {
			"99|L99",
			"NULL|Lnull",
		},
	}

	for _, side := range []string{prql.JoinInner, prql.JoinLeft, prql.JoinRight, prql.JoinFull, prql.JoinSemi, prql.JoinAnti} {
		outCols := append(slices.Clone(lCols), rCols...)
		if side == prql.JoinSemi || side == prql.JoinAnti {
			outCols = slices.Clone(lCols)
		}

		// HashJoin
		hj := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lCols, lRows),
			Right: makeValuesNode(rCols, rRows),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &prql.ColumnRef{Index: 0, Name: "lk"},
				RightExpr: &prql.ColumnRef{Index: 0, Name: "rk"},
			}},
			Residual: residual,
			Columns:  outCols,
		}
		memHJ := exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil)
		gotHJ := formatRowsSorted(
			runPhysicalPlan(t, &plan.PhysicalPlan{Root: hj, Schema: outCols}, &exec.ExecContext{Mem: memHJ}),
		)
		if !slices.Equal(gotHJ, wantBySide[side]) {
			t.Fatalf("HashJoin(%s) got:\n%v\nwant:\n%v", side, gotHJ, wantBySide[side])
		}
		if memHJ.Used() != 0 {
			t.Fatalf("HashJoin(%s) leaked memory: %d", side, memHJ.Used())
		}

		if side == prql.JoinInner {
			hjLeft := *hj
			hjLeft.BuildLeft = true
			gotHJL := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: &hjLeft, Schema: outCols}, nil))
			if !slices.Equal(gotHJL, wantBySide[side]) {
				t.Fatalf("HashJoin(inner, BuildLeft) got:\n%v\nwant:\n%v", gotHJL, wantBySide[side])
			}
		}

		// NestedLoopJoin (with full combined condition: lk == rk && residual)
		nljCond := &prql.Binary{
			Op: token.TokenAnd,
			Left: &prql.Binary{
				Op:    token.TokenEq,
				Left:  &prql.ColumnRef{Index: 0, Name: "lk"},
				Right: &prql.ColumnRef{Index: 2, Name: "rk"},
				Type:  prql.TypeBool,
			},
			Right: residual,
			Type:  prql.TypeBool,
		}
		nlj := &plan.PhysicalNestedLoopJoin{
			Left:     makeValuesNode(lCols, lRows),
			Right:    makeValuesNode(rCols, rRows),
			Side:     side,
			Residual: nljCond,
			Columns:  outCols,
		}
		memNLJ := exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil)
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
	resReject42 := &prql.Binary{
		Op:    token.TokenNeq,
		Left:  &prql.ColumnRef{Index: 0, Name: "lk"},
		Right: &prql.Literal{Value: int64(42), Type: prql.TypeInt},
		Type:  prql.TypeBool,
	}
	lOne := [][]prql.Expr{valRow(record.IntValue(42), "L42")}
	rOne := [][]prql.Expr{valRow(record.FloatValue(42.0), "R42")}
	for _, side := range []string{prql.JoinLeft, prql.JoinRight, prql.JoinFull, prql.JoinSemi, prql.JoinAnti} {
		outCols := append(slices.Clone(lCols), rCols...)
		if side == prql.JoinSemi || side == prql.JoinAnti {
			outCols = slices.Clone(lCols)
		}
		hj := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lCols, lOne),
			Right: makeValuesNode(rCols, rOne),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &prql.ColumnRef{Index: 0, Name: "lk"},
				RightExpr: &prql.ColumnRef{Index: 0, Name: "rk"},
			}},
			Residual: resReject42,
			Columns:  outCols,
		}
		got := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hj, Schema: outCols}, nil))
		switch side {
		case prql.JoinLeft:
			if !slices.Equal(got, []string{"42|L42|NULL|NULL"}) {
				t.Fatalf("Left residual reject got %v", got)
			}
		case prql.JoinRight:
			if !slices.Equal(got, []string{"NULL|NULL|42.0|R42"}) {
				t.Fatalf("Right residual reject got %v", got)
			}
		case prql.JoinFull:
			if !slices.Equal(got, []string{"42|L42|NULL|NULL", "NULL|NULL|42.0|R42"}) {
				t.Fatalf("Full residual reject got %v", got)
			}
		case prql.JoinSemi:
			if len(got) != 0 {
				t.Fatalf("Semi residual reject got %v, want empty", got)
			}
		case prql.JoinAnti:
			if !slices.Equal(got, []string{"42|L42"}) {
				t.Fatalf("Anti residual reject got %v", got)
			}
		}
	}
}

func TestExecJoin_EmptySides(t *testing.T) {
	lCols := []prql.Column{{Name: "a", Type: prql.TypeInt}}
	rCols := []prql.Column{{Name: "b", Type: prql.TypeInt}}
	nonEmptyL := [][]prql.Expr{{&prql.Literal{Value: int64(1), Type: prql.TypeInt}}}
	nonEmptyR := [][]prql.Expr{{&prql.Literal{Value: int64(2), Type: prql.TypeInt}}}

	for _, side := range []string{prql.JoinInner, prql.JoinLeft, prql.JoinRight, prql.JoinFull, prql.JoinSemi, prql.JoinAnti} {
		outCols := append(slices.Clone(lCols), rCols...)
		if side == prql.JoinSemi || side == prql.JoinAnti {
			outCols = slices.Clone(lCols)
		}
		// Empty Left + NonEmpty Right.
		hjEmptyL := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lCols, nil),
			Right: makeValuesNode(rCols, nonEmptyR),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &prql.ColumnRef{Index: 0, Name: "a"},
				RightExpr: &prql.ColumnRef{Index: 0, Name: "b"},
			}},
			Columns: outCols,
		}
		gotEL := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hjEmptyL, Schema: outCols}, nil))
		wantEL := []string{}
		if side == prql.JoinRight || side == prql.JoinFull {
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
				LeftExpr:  &prql.ColumnRef{Index: 0, Name: "a"},
				RightExpr: &prql.ColumnRef{Index: 0, Name: "b"},
			}},
			Columns: outCols,
		}
		gotER := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hjEmptyR, Schema: outCols}, nil))
		wantER := []string{}
		switch side {
		case prql.JoinLeft, prql.JoinFull:
			wantER = []string{"1|NULL"}
		case prql.JoinAnti:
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
	lCols := []prql.Column{{Name: "id", Type: prql.TypeInt}, {Name: "pad", Type: prql.TypeText}}
	rCols := []prql.Column{{Name: "id", Type: prql.TypeInt}, {Name: "pad", Type: prql.TypeText}}
	var rows [][]prql.Expr
	bigPad := strings.Repeat("x", 512)
	for i := range 200 {
		rows = append(rows, []prql.Expr{
			&prql.Literal{Value: int64(i), Type: prql.TypeInt},
			&prql.Literal{Value: bigPad, Type: prql.TypeText},
		})
	}
	outCols := append(slices.Clone(lCols), rCols...)

	for _, useNLJ := range []bool{false, true} {
		var root plan.PhysicalNode
		if useNLJ {
			root = &plan.PhysicalNestedLoopJoin{
				Left:    makeValuesNode(lCols, rows[:5]),
				Right:   makeValuesNode(rCols, rows),
				Side:    prql.JoinInner,
				Columns: outCols,
			}
		} else {
			root = &plan.PhysicalHashJoin{
				Left:  makeValuesNode(lCols, rows[:5]),
				Right: makeValuesNode(rCols, rows),
				Side:  prql.JoinInner,
				EquiKeys: []plan.JoinKeyPair{{
					LeftExpr:  &prql.ColumnRef{Index: 0, Name: "id"},
					RightExpr: &prql.ColumnRef{Index: 0, Name: "id"},
				}},
				Columns: outCols,
			}
		}
		cp, err := exec.Build(&plan.PhysicalPlan{Root: root, Schema: outCols})
		if err != nil {
			t.Fatal(err)
		}
		tightMem := exec.NewMemoryAccount(4096, nil)
		op, err := cp.NewExecution(&exec.ExecContext{Mem: tightMem})
		if err != nil {
			t.Fatal(err)
		}
		err = op.Open(t.Context())
		if err == nil {
			_, err = op.Next(t.Context())
		}
		if !errors.Is(err, exec.ErrMemoryLimitExceeded) {
			t.Fatalf("useNLJ=%v: err = %v, want ErrMemoryLimitExceeded", useNLJ, err)
		}
		_ = op.Close()
		if tightMem.Used() != 0 {
			t.Fatalf("useNLJ=%v: tightMem.Used() = %d after error+Close, want 0", useNLJ, tightMem.Used())
		}

		// Also verify early Close() mid-run releases 100% of WorkMem.
		fullMem := exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil)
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
				mem := exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil)
				op, err := cp.NewExecution(&exec.ExecContext{
					PageReader: rtx,
					Catalog:    db.cat,
					Mem:        mem,
					Params:     exec.Params{record.FloatValue(thresh)},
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
				if err := op.Rebind(exec.Params{record.FloatValue(thresh + 10)}); err != nil {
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
	lCols := []prql.Column{{Name: "k1", Type: prql.TypeInt}, {Name: "k2", Type: prql.TypeText}}
	rCols := []prql.Column{{Name: "k1", Type: prql.TypeFloat}, {Name: "k2", Type: prql.TypeText}}

	var lRows, rRows [][]prql.Expr
	for i := range 600 {
		lRows = append(lRows, []prql.Expr{
			&prql.Literal{Value: int64(i % 20), Type: prql.TypeInt},
			&prql.Literal{Value: fmt.Sprintf("g%d", i%5), Type: prql.TypeText},
		})
	}
	for i := range 60 {
		rRows = append(rRows, []prql.Expr{
			&prql.Literal{Value: float64(i % 20), Type: prql.TypeFloat},
			&prql.Literal{Value: fmt.Sprintf("g%d", i%5), Type: prql.TypeText},
		})
	}
	outCols := append(slices.Clone(lCols), rCols...)

	hj := &plan.PhysicalHashJoin{
		Left:  makeValuesNode(lCols, lRows),
		Right: makeValuesNode(rCols, rRows),
		Side:  prql.JoinFull,
		EquiKeys: []plan.JoinKeyPair{
			{LeftExpr: &prql.ColumnRef{Index: 0}, RightExpr: &prql.ColumnRef{Index: 0}},
			{LeftExpr: &prql.ColumnRef{Index: 1}, RightExpr: &prql.ColumnRef{Index: 1}},
		},
		Columns: outCols,
	}
	mem := exec.NewMemoryAccount(exec.DefaultWorkMemBytes, nil)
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
	rows, _, phys := runQuery(t, db, qParamINLJ, exec.Params{record.FloatValue(40.0)})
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
	stdCoalescePipe := &prql.Pipeline{
		Source:  "users",
		Columns: uSchema,
		Transforms: []prql.Transform{
			&prql.Join{
				Table: "orders",
				Side:  prql.JoinLeft,
				On: &prql.Binary{
					Op:    token.TokenEq,
					Left:  &prql.ColumnRef{Index: 0, Name: "users.id", Type: prql.TypeInt},
					Right: &prql.ColumnRef{Index: 5, Name: "orders.user_id", Type: prql.TypeInt},
					Type:  prql.TypeBool,
				},
				Columns: oSchema,
			},
			&prql.Filter{
				Predicate: &prql.Call{
					Func: "std.coalesce",
					Type: prql.TypeBool,
					Args: []prql.CallArg{
						{
							Value: &prql.Binary{
								Op: token.TokenAnd,
								Left: &prql.Binary{
									Op:    token.TokenEq,
									Left:  &prql.ColumnRef{Index: 7, Name: "orders.note", Type: prql.TypeText},
									Right: &prql.Literal{Value: "ok", Type: prql.TypeText},
									Type:  prql.TypeBool,
								},
								Right: &prql.Binary{
									Op:    token.TokenEq,
									Left:  &prql.ColumnRef{Index: 0, Name: "users.id", Type: prql.TypeInt},
									Right: &prql.Literal{Value: int64(1), Type: prql.TypeInt},
									Type:  prql.TypeBool,
								},
								Type: prql.TypeBool,
							},
						},
						{Value: &prql.Literal{Value: true, Type: prql.TypeBool}},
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
	l1Cols := []prql.Column{{Name: "id", Type: prql.TypeInt}}
	r1Cols := []prql.Column{{Name: "uid", Type: prql.TypeInt}, {Name: "tag", Type: prql.TypeText}}
	stdOnPipe := &prql.Pipeline{
		Relation: &prql.Relation{
			Columns: l1Cols,
			Rows:    [][]prql.Expr{{&prql.Literal{Value: int64(1), Type: prql.TypeInt}}},
		},
		Columns: l1Cols,
		Transforms: []prql.Transform{
			&prql.Join{
				Side: prql.JoinLeft,
				Relation: &prql.Pipeline{
					Relation: &prql.Relation{
						Columns: r1Cols,
						Rows: [][]prql.Expr{{
							&prql.Literal{Type: prql.TypeNull, Value: nil},
							&prql.Literal{Value: "ok", Type: prql.TypeText},
						}},
					},
					Columns: r1Cols,
				},
				On: &prql.Call{
					Func: "std.coalesce",
					Type: prql.TypeBool,
					Args: []prql.CallArg{
						{
							Value: &prql.Binary{
								Op: token.TokenAnd,
								Left: &prql.Binary{
									Op:    token.TokenEq,
									Left:  &prql.ColumnRef{Index: 2, Name: "r.tag", Type: prql.TypeText},
									Right: &prql.Literal{Value: "ok", Type: prql.TypeText},
									Type:  prql.TypeBool,
								},
								Right: &prql.Binary{
									Op:    token.TokenEq,
									Left:  &prql.ColumnRef{Index: 0, Name: "l.id", Type: prql.TypeInt},
									Right: &prql.Literal{Value: int64(1), Type: prql.TypeInt},
									Type:  prql.TypeBool,
								},
								Type: prql.TypeBool,
							},
						},
						{Value: &prql.Literal{Value: true, Type: prql.TypeBool}},
					},
				},
				Columns: []prql.Column{
					{Name: "r.uid", Segments: []string{"r", "uid"}, Type: prql.TypeInt},
					{Name: "r.tag", Segments: []string{"r", "tag"}, Type: prql.TypeText},
				},
			},
			&prql.Filter{Predicate: &prql.IsNull{
				Expr: &prql.ColumnRef{Index: 1, Name: "r.uid", Type: prql.TypeInt},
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
	lStructCols := []prql.Column{{Name: "id", Type: prql.TypeInt}}
	rStructCols := []prql.Column{
		{Name: "uid", Type: prql.TypeInt},
		{
			Name: "meta",
			Type: prql.TypeComposite,
			Fields: []prql.Column{
				{Name: "code", Type: prql.TypeInt, FieldID: 10},
			},
		},
	}
	lStructRows := [][]prql.Expr{
		{&prql.Literal{Value: int64(1), Type: prql.TypeInt}},
		{&prql.Literal{Value: int64(2), Type: prql.TypeInt}},
	}
	rStructRows := [][]prql.Expr{
		{
			&prql.Literal{Value: int64(1), Type: prql.TypeInt},
			&prql.Tuple{
				Type: prql.TypeComposite,
				Fields: []prql.TupleField{
					{Name: "code", Value: &prql.Literal{Value: int64(99), Type: prql.TypeInt}, Type: prql.TypeInt},
				},
			},
		},
		{
			&prql.Literal{Value: int64(2), Type: prql.TypeInt},
			&prql.Tuple{
				Type: prql.TypeComposite,
				Fields: []prql.TupleField{
					{Name: "code", Value: &prql.Literal{Value: int64(7), Type: prql.TypeInt}, Type: prql.TypeInt},
				},
			},
		},
	}
	structResidual := &prql.Binary{
		Op:    token.TokenEq,
		Left:  &prql.ColumnRef{Index: 2, Path: []int{10}, Name: "meta.code", Type: prql.TypeInt},
		Right: &prql.Literal{Value: int64(99), Type: prql.TypeInt},
		Type:  prql.TypeBool,
	}
	for _, side := range []string{prql.JoinSemi, prql.JoinAnti} {
		hjStruct := &plan.PhysicalHashJoin{
			Left:  makeValuesNode(lStructCols, lStructRows),
			Right: makeValuesNode(rStructCols, rStructRows),
			Side:  side,
			EquiKeys: []plan.JoinKeyPair{{
				LeftExpr:  &prql.ColumnRef{Index: 0, Type: prql.TypeInt},
				RightExpr: &prql.ColumnRef{Index: 0, Type: prql.TypeInt},
			}},
			Residual: structResidual,
			Columns:  lStructCols,
		}
		gotHJ := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: hjStruct, Schema: lStructCols}, nil))
		want := []string{"1"}
		if side == prql.JoinAnti {
			want = []string{"2"}
		}
		if !slices.Equal(gotHJ, want) {
			t.Fatalf("HashJoin(%s) struct residual = %v, want %v", side, gotHJ, want)
		}

		nljStruct := &plan.PhysicalNestedLoopJoin{
			Left:  makeValuesNode(lStructCols, lStructRows),
			Right: makeValuesNode(rStructCols, rStructRows),
			Side:  side,
			Residual: &prql.Binary{
				Op: token.TokenAnd,
				Left: &prql.Binary{
					Op:    token.TokenEq,
					Left:  &prql.ColumnRef{Index: 0, Type: prql.TypeInt},
					Right: &prql.ColumnRef{Index: 1, Type: prql.TypeInt},
					Type:  prql.TypeBool,
				},
				Right: structResidual,
				Type:  prql.TypeBool,
			},
			Columns: lStructCols,
		}
		gotNLJ := formatRowsSorted(runPhysicalPlan(t, &plan.PhysicalPlan{Root: nljStruct, Schema: lStructCols}, nil))
		if !slices.Equal(gotNLJ, want) {
			t.Fatalf("NestedLoopJoin(%s) struct residual = %v, want %v", side, gotNLJ, want)
		}
	}

	// 3. Mismatched EnumID rejection in both HashJoin and NestedLoopJoin.
	lEnumCols := []prql.Column{{Name: "e1", Type: prql.TypeEnum, EnumID: 1}}
	rEnumCols := []prql.Column{{Name: "e2", Type: prql.TypeEnum, EnumID: 2}}
	lEnumRows := [][]prql.Expr{{&prql.EnumRef{EnumID: 1, Value: 1, Type: prql.TypeEnum}}}
	rEnumRows := [][]prql.Expr{{&prql.EnumRef{EnumID: 2, Value: 1, Type: prql.TypeEnum}}}
	outEnumCols := append(slices.Clone(lEnumCols), rEnumCols...)

	hjEnum := &plan.PhysicalHashJoin{
		Left:  makeValuesNode(lEnumCols, lEnumRows),
		Right: makeValuesNode(rEnumCols, rEnumRows),
		Side:  prql.JoinInner,
		EquiKeys: []plan.JoinKeyPair{{
			LeftExpr:    &prql.ColumnRef{Index: 0, Type: prql.TypeEnum, EnumID: 1},
			RightExpr:   &prql.ColumnRef{Index: 0, Type: prql.TypeEnum, EnumID: 2},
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
		Side:  prql.JoinInner,
		Residual: &prql.Binary{
			Op:    token.TokenEq,
			Left:  &prql.ColumnRef{Index: 0, Type: prql.TypeEnum, EnumID: 1},
			Right: &prql.ColumnRef{Index: 1, Type: prql.TypeEnum, EnumID: 2},
			Type:  prql.TypeBool,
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
