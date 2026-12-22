package sema

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

type v1Provider struct {
	tables      map[string][]ir.Column
	enums       map[string]ir.EnumType
	composites  map[string][]ir.Column
	constraints map[string][][]string
}

func (p *v1Provider) Schema(name string) ([]ir.Column, error) {
	cols, ok := p.tables[name]
	if !ok {
		return nil, fmt.Errorf("table not found: %s", name)
	}
	return cols, nil
}

func (p *v1Provider) UniqueConstraints(table string) ([][]string, bool) {
	c, ok := p.constraints[table]
	return c, ok
}

func (p *v1Provider) Enum(name string) (ir.EnumType, bool) {
	e, ok := p.enums[strings.ToLower(name)]
	return e, ok
}

func (p *v1Provider) Composite(name string) ([]ir.Column, bool) {
	c, ok := p.composites[strings.ToLower(name)]
	return c, ok
}

func richV1Provider() *v1Provider {
	addrFields := []ir.Column{
		{Name: "city", Type: ir.TypeText, FieldID: 1},
		{Name: "zip", Type: ir.TypeInt, FieldID: 2},
	}
	tierStructFields := []ir.Column{
		{Name: "code", Type: ir.TypeInt, FieldID: 1},
		{Name: "label", Type: ir.TypeText, FieldID: 2},
	}
	dateFields := []ir.Column{
		{Name: "now", Type: ir.TypeInt, FieldID: 1},
		{Name: "year", Type: ir.TypeInt, FieldID: 2},
	}
	return &v1Provider{
		tables: map[string][]ir.Column{
			"users": {
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "name", Type: ir.TypeText},
				{Name: "email", Type: ir.TypeText, Unique: true},
				{Name: "role", Type: ir.TypeEnum, TypeName: "userrole", EnumID: 10},
				{Name: "backup_role", Type: ir.TypeEnum, TypeName: "userrole", EnumID: 10},
				{Name: "ticket_state", Type: ir.TypeEnum, TypeName: "ticketstate", EnumID: 20},
				{Name: "addr", Type: ir.TypeComposite, TypeName: "address", Fields: addrFields},
				{Name: "shipping", Type: ir.TypeComposite, TypeName: "shippingaddr", Fields: addrFields},
				{Name: "uid", Type: ir.TypeUUID},
				{Name: "meta", Type: ir.TypeJSON},
				{Name: "raw", Type: ir.TypeBlob},
				{Name: "created_at", Type: ir.TypeTimestamp},
				{Name: "born_on", Type: ir.TypeDate},
				{Name: "wake_at", Type: ir.TypeTime},
			},
			"docs": {
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "title", Type: ir.TypeText},
				{Name: "body", Type: ir.TypeText},
			},
			"orders": {
				{Name: "tenant_id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "order_id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "sku", Type: ir.TypeText},
				{Name: "qty", Type: ir.TypeInt},
			},
			"csv_dots": {
				{Name: "a.b", Segments: []string{"a.b"}, Type: ir.TypeText},
				{Name: "a", Type: ir.TypeComposite, TypeName: "pair", Fields: []ir.Column{
					{Name: "b", Type: ir.TypeInt, FieldID: 1},
				}},
			},
			"shadow_cols": {
				{Name: "id", Type: ir.TypeInt},
				{Name: "tier", Type: ir.TypeComposite, TypeName: "tierstruct", Fields: tierStructFields},
				{Name: "date", Type: ir.TypeComposite, TypeName: "datestruct", Fields: dateFields},
			},
		},
		enums: map[string]ir.EnumType{
			"userrole": {
				ID: 10,
				Members: []ir.EnumMember{
					{Name: "admin", Value: 0},
					{Name: "member", Value: 1},
				},
			},
			"ticketstate": {
				ID: 20,
				Members: []ir.EnumMember{
					{Name: "open", Value: 0},
					{Name: "closed", Value: 1},
				},
			},
			"tier": {
				ID: 30,
				Members: []ir.EnumMember{
					{Name: "gold", Value: 1},
				},
			},
		},
		composites: map[string][]ir.Column{
			"address":      addrFields,
			"shippingaddr": addrFields,
			"tierstruct":   tierStructFields,
			"datestruct":   dateFields,
			"cycle_b": {
				{Name: "a", Type: ir.TypeComposite, TypeName: "cycle_a"},
			},
		},
		constraints: map[string][][]string{
			"users":  {{"id"}, {"email"}},
			"orders": {{"tenant_id", "order_id"}, {"tenant_id", "sku"}},
		},
	}
}

func TestV1MultiSegmentPathsAndRootQuoted(t *testing.T) {
	prov := richV1Provider()

	// 1. 1-segment quoted identifier `a.b` vs 2-segment composite a.b.
	stmt, err := syntax.ParsePipeline("from csv_dots | select { `a.b`, a.b }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err := Resolve(stmt, prov)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	sel := p.Transforms[0].(*ir.Select)
	ref0 := sel.Fields[0].(*ir.ColumnRef)
	if ref0.Index != 0 || len(ref0.Path) != 0 || ref0.Type != ir.TypeText {
		t.Errorf("`a.b` resolved to %+v, want index=0 path=[] text", ref0)
	}
	if len(ref0.Segments) != 1 || ref0.Segments[0] != "a.b" || ref0.RootQuoted {
		t.Errorf("`a.b` segments=%v rootQuoted=%v, want [a.b] false", ref0.Segments, ref0.RootQuoted)
	}
	ref1 := sel.Fields[1].(*ir.ColumnRef)
	if ref1.Index != 1 || len(ref1.Path) != 1 || ref1.Path[0] != 1 || ref1.Type != ir.TypeInt {
		t.Errorf("a.b resolved to %+v, want index=1 path=[1] int", ref1)
	}
	if len(ref1.Segments) != 2 || ref1.Segments[0] != "a" || ref1.Segments[1] != "b" {
		t.Errorf("a.b segments=%v, want [a b]", ref1.Segments)
	}

	// 2. Visible columns resolve BEFORE EnumRef & builtin nullary prefixes, and set RootQuoted.
	stmt, err = syntax.ParsePipeline("from shadow_cols | select { tier.code, date.now, `date`.year }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err = Resolve(stmt, prov)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	sel = p.Transforms[0].(*ir.Select)
	for i, wantRoot := range []string{"tier", "date", "date"} {
		cr, ok := sel.Fields[i].(*ir.ColumnRef)
		if !ok {
			t.Fatalf("field %d = %T, want *ir.ColumnRef", i, sel.Fields[i])
		}
		if !cr.RootQuoted {
			t.Errorf("field %d (%s) RootQuoted = false, want true", i, wantRoot)
		}
		if len(cr.Segments) != 2 || cr.Segments[0] != wantRoot {
			t.Errorf("field %d segments = %v, want root %s", i, cr.Segments, wantRoot)
		}
	}

	// 3. Visible composite column shadows enum member of same root name.
	stmt, err = syntax.ParsePipeline("from shadow_cols | select { tier.gold }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, prov); !errors.Is(err, ErrFieldNotFound) {
		t.Errorf("tier.gold when tier is composite column: err = %v, want ErrFieldNotFound", err)
	}

	// 4. Quoted `date`.now that does NOT match a column must not resolve to std.date.now.
	stmt, err = syntax.ParsePipeline("from users | select { `date`.now }")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, prov); !errors.Is(err, ErrColumnNotFound) {
		t.Errorf("quoted `date`.now without column: err = %v, want ErrColumnNotFound", err)
	}

	// 4b. Quoted declared enum `UserRole`.admin resolves after visible columns.
	stmt, err = syntax.ParsePipeline("from users | select { `UserRole`.admin }")
	if err != nil {
		t.Fatalf("parse quoted enum: %v", err)
	}
	pEnum, err := Resolve(stmt, prov)
	if err != nil {
		t.Fatalf("resolve quoted enum: %v", err)
	}
	if _, ok := pEnum.Transforms[0].(*ir.Select).Fields[0].(*ir.EnumRef); !ok {
		t.Errorf("quoted `UserRole`.admin resolved to %T, want *ir.EnumRef", pEnum.Transforms[0].(*ir.Select).Fields[0])
	}

	// 5. DML segments: InsertStmt.ColumnSegments, Assignment.Segments, AlterTableStmt segments.
	insAst, err := syntax.ParseStatement(`insert users [ { id = 1, addr.city = "NYC" } ]`)
	if err != nil {
		t.Fatalf("parse insert: %v", err)
	}
	insIR, err := LowerStatement(insAst, prov)
	if err != nil {
		t.Fatalf("lower insert: %v", err)
	}
	ins := insIR.(*ir.InsertStmt)
	if len(ins.ColumnSegments) != 2 {
		t.Fatalf("ColumnSegments = %v, want 2 entries", ins.ColumnSegments)
	}
	if strings.Join(ins.ColumnSegments[0], "|") != "addr|city" {
		t.Errorf("ColumnSegments[0] = %v, want [addr city]", ins.ColumnSegments[0])
	}

	altAst, err := syntax.ParseStatement(`alter table users rename column name to full_name`)
	if err != nil {
		t.Fatalf("parse alter: %v", err)
	}
	altIR, err := LowerStatement(altAst, prov)
	if err != nil {
		t.Fatalf("lower alter: %v", err)
	}
	alt := altIR.(*ir.AlterTableStmt)
	if len(alt.TableSegments) != 1 || alt.TableSegments[0] != "users" {
		t.Errorf("TableSegments = %v, want [users]", alt.TableSegments)
	}
	if alt.Rename == nil || len(alt.Rename.ColumnSegments) != 1 || len(alt.Rename.ToSegments) != 1 {
		t.Errorf("Rename segments = %+v", alt.Rename)
	}
}

func TestV1TypeIdentityPropagationAndMismatches(t *testing.T) {
	prov := richV1Provider()

	// Cross-enum comparison must fail with ErrTypeMismatch.
	for _, q := range []string{
		`from users | filter role == ticket_state`,
		`from users | filter role == ticketstate.open`,
		`from users | filter addr == shipping`,
	} {
		stmt, err := syntax.ParsePipeline(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		if _, err := Resolve(stmt, prov); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%q: err = %v, want ErrTypeMismatch", q, err)
		}
	}

	// Same-enum and same-composite comparisons succeed, and projections, tuples, + params carry TypeName/EnumID.
	stmt, err := syntax.ParsePipeline(
		`from users | filter role == backup_role | filter role == $1 | select { r = role, a = addr, tup = { r = role } }`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err := Resolve(stmt, prov)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	f1 := p.Transforms[1].(*ir.Filter).Predicate.(*ir.Binary)
	param := f1.Right.(*ir.Param)
	if param.Type != ir.TypeEnum || param.TypeName != "userrole" || param.EnumID != 10 {
		t.Errorf("param = %+v, want TypeEnum/userrole/10", param)
	}
	if len(p.Columns) != 3 || p.Columns[0].TypeName != "userrole" || p.Columns[0].EnumID != 10 {
		t.Errorf("projected enum column = %+v, want userrole/10", p.Columns[0])
	}
	if p.Columns[1].TypeName != "address" || len(p.Columns[1].Fields) != 2 {
		t.Errorf("projected composite column = %+v, want address with 2 fields", p.Columns[1])
	}
	sel := p.Transforms[2].(*ir.Select)
	tup := sel.Fields[2].(*ir.Tuple)
	if tup.Fields[0].Type != ir.TypeEnum || tup.Fields[0].TypeName != "userrole" || tup.Fields[0].EnumID != 10 {
		t.Errorf("TupleField = %+v, want TypeEnum/userrole/10", tup.Fields[0])
	}

	// Coerced enum text literal resolves directly to *ir.EnumRef at compile time.
	stmt, err = syntax.ParsePipeline(`from users | filter role == "admin"`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, err = Resolve(stmt, prov)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	bin := p.Transforms[0].(*ir.Filter).Predicate.(*ir.Binary)
	eref, ok := bin.Right.(*ir.EnumRef)
	if !ok || eref.EnumID != 10 || eref.Member != "admin" || eref.Value != 0 {
		t.Errorf("coerced right = %#v, want *ir.EnumRef{EnumID:10, Member:admin}", bin.Right)
	}

	// Invalid enum text literal fails.
	stmt, err = syntax.ParsePipeline(`from users | filter role == "superhero"`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Resolve(stmt, prov); err == nil {
		t.Error("expected error for unknown enum string literal")
	}

	// ExcludedRef carries TypeName/EnumID.
	insAst, err := syntax.ParseStatement(
		`insert users [ { id = 1, role = "member" } ] on conflict id do update { role = excluded.role }`,
	)
	if err != nil {
		t.Fatalf("parse insert: %v", err)
	}
	insIR, err := LowerStatement(insAst, prov)
	if err != nil {
		t.Fatalf("lower insert: %v", err)
	}
	ins := insIR.(*ir.InsertStmt)
	if _, ok := ins.Rows[0][1].(*ir.EnumRef); !ok {
		t.Errorf("insert coerced enum = %T, want *ir.EnumRef", ins.Rows[0][1])
	}
	exRef := ins.Conflict.Assignments[0].Value.(*ir.ExcludedRef)
	if exRef.Type != ir.TypeEnum || exRef.TypeName != "userrole" || exRef.EnumID != 10 {
		t.Errorf("ExcludedRef = %+v, want TypeEnum/userrole/10", exRef)
	}
}

func TestV1BlobLiteralsAndCoercions(t *testing.T) {
	prov := richV1Provider()

	// Hex blob literal lowers to *ir.BlobLit with exact binary bytes (including 0x00, 0xFF) and lowercase hex.
	insAst, err := syntax.ParseStatement(`insert users [ { id = 1, raw = x"00FFaB" } ]`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	insIR, err := LowerStatement(insAst, prov)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	ins := insIR.(*ir.InsertStmt)
	blob, ok := ins.Rows[0][1].(*ir.BlobLit)
	if !ok {
		t.Fatalf("raw expr = %T, want *ir.BlobLit", ins.Rows[0][1])
	}
	if blob.Type != ir.TypeBlob || blob.Hex != "00ffab" || !bytes.Equal(blob.Data, []byte{0x00, 0xff, 0xab}) {
		t.Errorf("BlobLit = %+v", blob)
	}

	// Valid UUID, JSON, Date, Time, Timestamp coercions (literals & params).
	valid := []string{
		`from users | filter uid == "550e8400-e29b-41d4-a716-446655440000"`,
		`from users | filter uid == $1`,
		`from users | filter meta == "{\"ok\":true}"`,
		`from users | filter meta == $1`,
		`from users | filter born_on == "2026-09-15"`,
		`from users | filter wake_at == "12:30:00"`,
		`from users | filter created_at == "2026-09-15T12:00:00Z"`,
	}
	for _, q := range valid {
		stmt, err := syntax.ParsePipeline(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		if _, err := Resolve(stmt, prov); err != nil {
			t.Errorf("%q failed: %v", q, err)
		}
	}

	// Invalid UUID, JSON, Date, Time, Timestamp literals rejected.
	invalid := []string{
		`from users | filter uid == "not-a-uuid"`,
		`from users | filter meta == "{not json"`,
		`from users | filter born_on == "not-a-date"`,
		`from users | filter wake_at == "25:99:99"`,
		`from users | filter created_at == "not-a-ts"`,
	}
	for _, q := range invalid {
		stmt, err := syntax.ParsePipeline(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		if _, err := Resolve(stmt, prov); !errors.Is(err, ErrInvalidLiteral) {
			t.Errorf("%q: err = %v, want ErrInvalidLiteral", q, err)
		}
	}
}

func TestV1CompositeOnConflictValidation(t *testing.T) {
	prov := richV1Provider()

	// Valid composite PK and composite unique constraint (any order).
	for _, q := range []string{
		`insert orders [ { tenant_id = 1, order_id = 2, sku = "A", qty = 3 } ] on conflict { tenant_id, order_id } do nothing`,
		`insert orders [ { tenant_id = 1, order_id = 2, sku = "A", qty = 3 } ] on conflict { sku, tenant_id } do update { qty = excluded.qty } filter excluded.qty > 0`,
	} {
		stmt, err := syntax.ParseStatement(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		out, err := LowerStatement(stmt, prov)
		if err != nil {
			t.Fatalf("lower %q: %v", q, err)
		}
		ins := out.(*ir.InsertStmt)
		if len(ins.Conflict.Targets) != 2 {
			t.Errorf("%q Targets = %v, want 2", q, ins.Conflict.Targets)
		}
	}

	// Non-unique composite target rejected.
	stmt, err := syntax.ParseStatement(
		`insert orders [ { tenant_id = 1, order_id = 2, sku = "A", qty = 3 } ] on conflict { order_id, sku } do nothing`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, prov); err == nil {
		t.Error("expected error for non-unique composite conflict target")
	}

	// Duplicate target column rejected.
	stmt, err = syntax.ParseStatement(
		`insert orders [ { tenant_id = 1, order_id = 2 } ] on conflict { tenant_id, tenant_id } do nothing`,
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := LowerStatement(stmt, prov); err == nil {
		t.Error("expected error for duplicate conflict target column")
	}
}

func TestV1LetInliningViewsJoinsSetOpsWindowsAndLimits(t *testing.T) {
	prov := richV1Provider()
	env := NewEnv()

	for _, decl := range []string{
		`let min_id = 10`,
		`let active_users = (from users | filter id >= min_id | select { id, name })`,
		`let top_users = n -> (from users | take n)`,
		`let running_sum = col -> sum col`,
		`let dbl = x -> x * 2`,
	} {
		stmt, err := syntax.ParseStatement(decl)
		if err != nil {
			t.Fatalf("parse %q: %v", decl, err)
		}
		if _, err := LowerStatementEnv(stmt, prov, env); err != nil {
			t.Fatalf("lower %q: %v", decl, err)
		}
	}

	// Create view inlines `let` relations, scalars, and functions completely, and preserves TypeName/EnumID.
	viewAst, err := syntax.ParseStatement(`create or replace view v_active = (
		from active_users
		| join side:semi (top_users 5) (==id)
		| append active_users
		| remove active_users
		| intersect active_users
		| sort { id }
		| window rolling:2 (derive { rt = (running_sum id) })
		| derive { d = (dbl id) }
	)`)
	if err != nil {
		t.Fatalf("parse view: %v", err)
	}
	viewIR, err := LowerStatementEnv(viewAst, prov, env)
	if err != nil {
		t.Fatalf("lower view: %v", err)
	}
	cv, ok := viewIR.(*ir.CreateViewStmt)
	if !ok || !cv.OrReplace || cv.IfNotExists || cv.Name != "v_active" {
		t.Fatalf("CreateViewStmt = %#v", viewIR)
	}
	if cv.Pipeline.Subquery == nil || cv.Pipeline.Subquery.Source != "users" {
		t.Errorf("view source subquery = %#v, want inlined users pipeline", cv.Pipeline.Subquery)
	}
	joinTr := cv.Pipeline.Transforms[0].(*ir.Join)
	if joinTr.Side != ir.JoinSemi || joinTr.Relation == nil || joinTr.Relation.Source != "users" {
		t.Errorf("view join = %#v, want semi join with inlined top_users", joinTr)
	}
	setTr := cv.Pipeline.Transforms[1].(*ir.SetOp)
	if setTr.Kind != "append" || setTr.Relation == nil || setTr.Relation.Source != "users" {
		t.Errorf("view setop = %#v, want append with inlined active_users", setTr)
	}
	remTr := cv.Pipeline.Transforms[2].(*ir.SetOp)
	if remTr.Kind != "remove" || remTr.Relation == nil || remTr.Relation.Source != "users" {
		t.Errorf("view remove = %#v, want remove with inlined active_users", remTr)
	}
	intTr := cv.Pipeline.Transforms[3].(*ir.SetOp)
	if intTr.Kind != "intersect" || intTr.Relation == nil || intTr.Relation.Source != "users" {
		t.Errorf("view intersect = %#v, want intersect with inlined active_users", intTr)
	}
	if cv.CanonicalQuery == "" || strings.Contains(cv.CanonicalQuery, "from active_users |") ||
		strings.Contains(cv.CanonicalQuery, "append active_users") ||
		strings.Contains(cv.CanonicalQuery, "top_users") || strings.Contains(cv.CanonicalQuery, "min_id") {
		t.Errorf("CreateViewStmt.CanonicalQuery not populated/inlined: %q", cv.CanonicalQuery)
	}
	// Window expression inlining produced an *ir.Window!
	hasWin := false
	for _, tr := range cv.Pipeline.Transforms {
		if _, ok := tr.(*ir.Window); ok {
			hasWin = true
		}
	}
	if !hasWin {
		t.Errorf("expected *ir.Window from inlined running_sum in transforms: %#v", cv.Pipeline.Transforms)
	}

	// View output schema preserves TypeName and EnumID.
	enumViewAst, err := syntax.ParseStatement(`create view v_roles = (from users | select { id, role })`)
	if err != nil {
		t.Fatalf("parse enum view: %v", err)
	}
	enumViewIR, err := LowerStatementEnv(enumViewAst, prov, env)
	if err != nil {
		t.Fatalf("lower enum view: %v", err)
	}
	ev := enumViewIR.(*ir.CreateViewStmt)
	if ev.Pipeline.Columns[1].TypeName != "userrole" || ev.Pipeline.Columns[1].EnumID != 10 {
		t.Errorf("view enum column = %+v, want userrole/10", ev.Pipeline.Columns[1])
	}

	// Exponential blowup DoS blocked by MaxInlineExpansions.
	dosEnv := NewEnv()
	decls := []string{`let f0 = x -> x + 1`}
	for i := 1; i <= 10; i++ {
		decls = append(decls, fmt.Sprintf(`let f%d = x -> (f%d x) + (f%d x)`, i, i-1, i-1))
	}
	for _, d := range decls {
		st, err := syntax.ParseStatement(d)
		if err != nil {
			t.Fatalf("parse %q: %v", d, err)
		}
		if _, err := LowerStatementEnv(st, prov, dosEnv); err != nil {
			t.Fatalf("lower %q: %v", d, err)
		}
	}
	dosStmt, err := syntax.ParseStatement(`from users | derive { y = (f10 id) }`)
	if err != nil {
		t.Fatalf("parse dos: %v", err)
	}
	if _, err := LowerStatementEnv(dosStmt, prov, dosEnv); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("exponential expansion err = %v, want ErrInvalidArgument", err)
	}
}

func TestV1SemiAntiJoinScopeAndSearchAndMatch(t *testing.T) {
	prov := richV1Provider()

	// Semi & anti joins do not expose right-hand columns downstream.
	for _, side := range []string{"semi", "anti"} {
		q := fmt.Sprintf(`from users | join side:%s docs (id == docs.id) | select { id, name }`, side)
		stmt, err := syntax.ParsePipeline(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		p, err := Resolve(stmt, prov)
		if err != nil {
			t.Fatalf("resolve %q: %v", q, err)
		}
		j := p.Transforms[0].(*ir.Join)
		if j.Side != side {
			t.Errorf("join side = %q, want %s", j.Side, side)
		}

		badQ := fmt.Sprintf(`from users | join side:%s docs (id == docs.id) | select { docs.title }`, side)
		badStmt, err := syntax.ParsePipeline(badQ)
		if err != nil {
			t.Fatalf("parse %q: %v", badQ, err)
		}
		if _, err := Resolve(badStmt, prov); !errors.Is(err, ErrColumnNotFound) {
			t.Errorf("%q: err = %v, want ErrColumnNotFound", badQ, err)
		}
	}

	// Search transform lowering + score column binding in downstream transforms.
	q := `from docs | search "golang" on:{title, body} weights:{title = 2.5, body = 1} score:rel index:idx_docs mode:strict | filter rel > 0.5 | sort {-rel} | select { id, rel }`
	stmt, err := syntax.ParsePipeline(q)
	if err != nil {
		t.Fatalf("parse search: %v", err)
	}
	p, err := Resolve(stmt, prov)
	if err != nil {
		t.Fatalf("resolve search: %v", err)
	}
	st, ok := p.Transforms[0].(*ir.SearchTransform)
	if !ok {
		t.Fatalf("transform 0 = %T, want *ir.SearchTransform", p.Transforms[0])
	}
	if len(st.On) != 2 || len(st.Weights) != 2 || st.Score != "rel" || st.Index != "idx_docs" || st.Mode != "strict" {
		t.Errorf("SearchTransform = %+v", st)
	}
	if len(p.Columns) != 2 || p.Columns[1].Name != "rel" || p.Columns[1].Type != ir.TypeFloat {
		t.Errorf("search downstream columns = %+v, want [id, rel:float]", p.Columns)
	}

	// Search validation errors: unknown column in `on:`, duplicate/unknown weights, invalid mode.
	for _, bad := range []string{
		`from docs | search "a" on:missing`,
		`from docs | search "a" on:{title, title}`,
		`from docs | search "a" on:title weights:{body = 1.0}`,
		`from docs | search "a" weights:{title = 1, title = 2}`,
		`from docs | search "a" weights:{missing = 1}`,
		`from docs | search "a" weights:{title = 0}`,
		`from docs | search "a" mode:bogus`,
		`from docs | search 123`,
	} {
		bst, err := syntax.ParsePipeline(bad)
		if err != nil {
			t.Fatalf("parse %q: %v", bad, err)
		}
		if _, err := Resolve(bst, prov); err == nil {
			t.Errorf("%q succeeded, want error", bad)
		}
	}

	// ~ and ~= typing: text ~ text -> bool, non-text rejected.
	stmt, err = syntax.ParsePipeline(`from docs | filter title ~ "go" && body ~= "^ghala"`)
	if err != nil {
		t.Fatalf("parse match: %v", err)
	}
	if _, err := Resolve(stmt, prov); err != nil {
		t.Errorf("valid match failed: %v", err)
	}
	for _, bad := range []string{
		`from docs | filter id ~ "1"`,
		`from docs | filter title ~ 1`,
		`from docs | filter id ~= "1"`,
	} {
		bst, err := syntax.ParsePipeline(bad)
		if err != nil {
			t.Fatalf("parse %q: %v", bad, err)
		}
		if _, err := Resolve(bst, prov); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%q: err = %v, want ErrTypeMismatch", bad, err)
		}
	}
}

func TestV1IndexViewAdminAndFrozenLimits(t *testing.T) {
	prov := richV1Provider()

	// Synthesized deterministic index name when omitted, expression key, include, text tokenizer.
	idxAst1, err := syntax.ParseStatement(`create index on users { email } include { name }`)
	if err != nil {
		t.Fatalf("parse idx1: %v", err)
	}
	idxIR1, err := LowerStatement(idxAst1, prov)
	if err != nil {
		t.Fatalf("lower idx1: %v", err)
	}
	idx1 := idxIR1.(*ir.CreateIndexStmt)
	if idx1.Name == "" || len(idx1.Include) != 1 || idx1.Include[0] != "name" {
		t.Errorf("idx1 = %+v", idx1)
	}

	idxAst2, err := syntax.ParseStatement(`create unique index on users { (text.lower email) }`)
	if err != nil {
		t.Fatalf("parse idx2: %v", err)
	}
	idxIR2, err := LowerStatement(idxAst2, prov)
	if err != nil {
		t.Fatalf("lower idx2: %v", err)
	}
	idx2 := idxIR2.(*ir.CreateIndexStmt)
	if idx2.Name == "" || !idx2.Unique || len(idx2.Keys) != 1 || idx2.Keys[0].Expr == nil ||
		idx2.Keys[0].ExprText != "text.lower email" {
		t.Errorf("idx2 = %+v, want ExprText=\"text.lower email\"", idx2)
	}

	tidxAst, err := syntax.ParseStatement(`create text index on docs { title, body } tokenizer:trigram`)
	if err != nil {
		t.Fatalf("parse tidx: %v", err)
	}
	tidxIR, err := LowerStatement(tidxAst, prov)
	if err != nil {
		t.Fatalf("lower tidx: %v", err)
	}
	tidx := tidxIR.(*ir.CreateIndexStmt)
	if tidx.Name == "" || !tidx.IsText || tidx.Tokenizer != "trigram" || len(tidx.Keys) != 2 {
		t.Errorf("tidx = %+v", tidx)
	}

	// Disallow aggregates, windows, subqueries, date.now, params in expression index keys.
	for _, bad := range []string{
		`create index on users { (sum id) }`,
		`create index on users { (row_number) }`,
		`create index on users { (from users) }`,
		`create index on users { (date.now) }`,
		`create index on users { ($1) }`,
	} {
		bst, err := syntax.ParseStatement(bad)
		if err != nil {
			t.Fatalf("parse %q: %v", bad, err)
		}
		if _, err := LowerStatement(bst, prov); err == nil {
			t.Errorf("%q succeeded, want error", bad)
		}
	}

	// Drop view, drop if exists, vacuum, begin read only, release.
	for _, src := range []string{
		`drop view if exists v_active`,
		`drop table if exists users`,
		`vacuum`,
		`begin read only`,
		`release savepoint sp1`,
	} {
		st, err := syntax.ParseStatement(src)
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		if _, err := LowerStatement(st, prov); err != nil {
			t.Errorf("lower %q failed: %v", src, err)
		}
	}

	// Frozen DDL limits: 2048 columns OK, 2049 columns rejected; recursive/cyclic create type rejected.
	cols2048 := make([]syntax.ColumnDef, 2048)
	for i := range cols2048 {
		cols2048[i] = syntax.ColumnDef{Name: fmt.Sprintf("c%d", i), Type: &syntax.NamedType{Name: "int"}}
	}
	if _, err := LowerStatement(&syntax.CreateTableStmt{Name: "wide", Columns: cols2048}, prov); err != nil {
		t.Errorf("2048 columns failed: %v", err)
	}
	cols2049 := append(cols2048, syntax.ColumnDef{Name: "c2048", Type: &syntax.NamedType{Name: "int"}})
	if _, err := LowerStatement(
		&syntax.CreateTableStmt{Name: "too_wide", Columns: cols2049},
		prov,
	); !errors.Is(
		err,
		ErrColumnLimitExceeded,
	) {
		t.Errorf("2049 columns err = %v, want ErrColumnLimitExceeded", err)
	}

	// Direct & transitive recursion in create type rejected.
	for _, badType := range []string{
		`create type self = { next = self }`,
		`create type cycle_a = { b = cycle_b }`,
		`create type dup = { a = int, A = text }`,
	} {
		st, err := syntax.ParseStatement(badType)
		if err != nil {
			t.Fatalf("parse %q: %v", badType, err)
		}
		if _, err := LowerStatement(st, prov); err == nil {
			t.Errorf("%q succeeded, want error", badType)
		}
	}

	// Alter table add exceeding MaxColumns rejected when schema known.
	wideCols := make([]ir.Column, MaxColumns)
	for i := range wideCols {
		wideCols[i] = ir.Column{Name: fmt.Sprintf("c%d", i), Type: ir.TypeInt}
	}
	prov.tables["full_tbl"] = wideCols
	altAdd, err := syntax.ParseStatement(`alter table full_tbl add extra = int`)
	if err != nil {
		t.Fatalf("parse alter add: %v", err)
	}
	if _, err := LowerStatement(altAdd, prov); !errors.Is(err, ErrColumnLimitExceeded) {
		t.Errorf("alter add on 2048-col table err = %v, want ErrColumnLimitExceeded", err)
	}

	// CHECK constraint validates enum identity.
	okCheck, err := syntax.ParseStatement(`create table roles_tbl { r = userrole check (r == "admin") }`)
	if err != nil {
		t.Fatalf("parse check: %v", err)
	}
	if _, err := LowerStatement(okCheck, prov); err != nil {
		t.Errorf("valid enum check failed: %v", err)
	}
	badCheck, err := syntax.ParseStatement(`create table roles_tbl { r = userrole check (r == ticketstate.open) }`)
	if err != nil {
		t.Fatalf("parse bad check: %v", err)
	}
	if _, err := LowerStatement(badCheck, prov); !errors.Is(err, ErrTypeMismatch) {
		t.Errorf("cross-enum check err = %v, want ErrTypeMismatch", err)
	}
}

type segConstraintProvider struct {
	*v1Provider
	segConstraints map[string][][][]string
}

func (p *segConstraintProvider) UniqueConstraintSegments(table string) ([][][]string, bool) {
	c, ok := p.segConstraints[table]
	return c, ok
}

func TestConflictTargetSegmentsDoNotCollide(t *testing.T) {
	base := &v1Provider{
		tables: map[string][]ir.Column{
			"t_seg": {
				{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
				{Name: "a", Type: ir.TypeComposite, Fields: []ir.Column{{Name: "b", Type: ir.TypeInt, FieldID: 1}}},
				{Name: "a.b", Type: ir.TypeInt},
			},
		},
		constraints: map[string][][]string{
			"t_seg": {{"id"}, {"a.b"}},
		},
	}
	prov := &segConstraintProvider{
		v1Provider: base,
		segConstraints: map[string][][][]string{
			"t_seg": {{{"id"}}, {{"a", "b"}}},
		},
	}
	// Targeting composite field a.b must succeed.
	okStmt, err := syntax.ParseStatement(
		"insert t_seg [ { id = 1, a = { b = 2 }, `a.b` = 3 } ] on conflict a.b do nothing",
	)
	if err != nil {
		t.Fatalf("parse okStmt: %v", err)
	}
	if _, err := LowerStatement(okStmt, prov); err != nil {
		t.Fatalf("expected composite conflict target a.b to match, got: %v", err)
	}
	// Targeting backtick column `a.b` must NOT match composite unique constraint a.b.
	badStmt, err := syntax.ParseStatement(
		"insert t_seg [ { id = 1, a = { b = 2 }, `a.b` = 3 } ] on conflict `a.b` do nothing",
	)
	if err != nil {
		t.Fatalf("parse badStmt: %v", err)
	}
	if _, err := LowerStatement(badStmt, prov); err == nil {
		t.Fatal("expected backtick conflict target `a.b` to fail against composite unique a.b")
	}
	// When UniqueConstraintSegments returns found=false for a table, fall back to UniqueConstraints.
	base.tables["fallback_tbl"] = []ir.Column{
		{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
		{Name: "code", Type: ir.TypeText},
	}
	base.constraints["fallback_tbl"] = [][]string{{"id"}, {"code"}}
	fbStmt, err := syntax.ParseStatement(
		`insert fallback_tbl [ { id = 1, code = "x" } ] on conflict code do nothing`,
	)
	if err != nil {
		t.Fatalf("parse fbStmt: %v", err)
	}
	if _, err := LowerStatement(fbStmt, prov); err != nil {
		t.Fatalf("expected fallback to UniqueConstraints for fallback_tbl, got: %v", err)
	}
}
