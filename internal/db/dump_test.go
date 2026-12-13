package db_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/vfs"
)

func TestDB_DumpRestoreFullRoundTripAllTypesTopoFKsViewsFTSAndMultiBatch(t *testing.T) {
	ctx := t.Context()
	src, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer func() { _ = src.Close() }()

	// Deliberately declare tables/views with child alphabetically before parent (a_child -> z_parent),
	// self-referencing FK cycle, nested composites, explicit negative/positive enums, TOAST, FTS,
	// expression + INCLUDE + composite-PK + autoincrement sequence watermarks.
	if _, err := src.Exec(ctx, `
		create enum Status { unknown = -1, pending = 1, active = 2 };
		create type Inner = { note = text, rank = int };
		create type Outer = { st = Status, inner = Inner };

		create table z_parent {
			pid = int primary_key autoincrement,
			label = text unique not_null,
			big_blob = blob,
			all_ok = bool
		};
		create table a_child {
			cid = int primary_key,
			p_id = int references z_parent(pid) on delete cascade,
			d = date,
			tm = time,
			ts = timestamp,
			u = uuid,
			j = json,
			meta = Outer,
			f = float,
			note = text,
			big_txt = text
		};
		create table emp {
			eid = int primary_key,
			name = text not_null,
			mgr_id = int references emp(eid)
		};
		create table items {
			tenant = text,
			code = text,
			qty = int not_null,
			primary_key { tenant, code }
		};

		create index idx_child_expr on a_child { (text.lower note) };
		create index idx_child_inc on a_child { p_id } include { big_txt };
		create text index fts_child_w on a_child { big_txt } tokenizer:words;
		create text index fts_child_t on a_child { big_txt } tokenizer:trigram;

		create view v_base = (from z_parent | select { pid, label });
		create view v_top = (from v_base | sort pid);
	`); err != nil {
		t.Fatalf("setup schema: %v", err)
	}

	bigTxt := strings.Repeat("dump-restore-toast-word-", 420)
	bigBlob := bytes.Repeat([]byte{0x00, 0x7f, 0x80, 0xff}, 2500)

	if _, err := src.Exec(ctx, `
		insert z_parent [
			{ pid = 5, label = "parent \"five\" \n\t\\", big_blob = x"", all_ok = true },
			{ pid = 10, label = "parent ten", big_blob = $bb, all_ok = false }
		];
		insert a_child [{
			cid = 1,
			p_id = 10,
			d = "1969-12-31",
			tm = "23:59:59.123456789",
			ts = "2026-05-01T12:30:00.5Z",
			u = "01020304-0506-0708-090a-0b0c0d0e0f10",
			j = "{\"k\":\"v\\\"q\",\"arr\":[1,true,null]}",
			meta = { st = Status.unknown, inner = { note = "line1\nline2", rank = -7 } },
			f = -42.0,
			note = "HELLO-1",
			big_txt = $bt
		}, {
			cid = 2,
			p_id = 5,
			d = null,
			tm = null,
			ts = null,
			u = null,
			j = null,
			meta = { st = Status.active, inner = null },
			f = 3.25,
			note = "WORLD-2",
			big_txt = "short-term-match"
		}];
		# Self-referencing cycle 1 -> 2 -> 1 inserted validly in reverse order.
		insert emp [{ eid = 2, name = "Bob", mgr_id = null }];
		insert emp [{ eid = 1, name = "Alice", mgr_id = 2 }];
		from emp | filter eid == 2 | update { mgr_id = 1 };

		insert items [{ tenant = "acme", code = "B", qty = 7 }, { tenant = "acme", code = "A", qty = 3 }];
	`, db.NamedParam{Name: "bb", Value: bigBlob}, db.NamedParam{Name: "bt", Value: bigTxt}); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	// Stream > 250 rows to exercise multi-batch O(batch) emission.
	for batchStart := 100; batchStart < 360; batchStart += 50 {
		var sb strings.Builder
		sb.WriteString("insert z_parent [")
		for j := range 50 {
			if j > 0 {
				sb.WriteString(", ")
			}
			id := batchStart + j
			fmt.Fprintf(&sb, `{ pid = %d, label = "bulk-%d", big_blob = x"ab%02x", all_ok = true }`, id, id, id%255)
		}
		sb.WriteString("]")
		if _, err := src.Exec(ctx, sb.String()); err != nil {
			t.Fatalf("bulk seed %d: %v", batchStart, err)
		}
	}

	var dump1, dump2 bytes.Buffer
	if err := src.Dump(ctx, &dump1); err != nil {
		t.Fatalf("Dump 1: %v", err)
	}
	if err := src.Dump(ctx, &dump2); err != nil {
		t.Fatalf("Dump 2: %v", err)
	}
	if !bytes.Equal(dump1.Bytes(), dump2.Bytes()) {
		t.Fatalf("Dump output is non-deterministic")
	}
	dumpText := dump1.String()
	if strings.Count(dumpText, "insert z_parent [") < 2 {
		t.Fatalf("expected multi-batch insert emission for z_parent, got:\n%s", dumpText[:min(len(dumpText), 800)])
	}
	if !strings.Contains(dumpText, `x"`) {
		t.Fatalf("expected x\"...\" blob hex literal in dump")
	}

	// Restore into a fresh DB on MemFS.
	dst, err := db.Open(ctx, "restored.db", db.Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()
	if err := dst.Restore(ctx, bytes.NewReader(dump1.Bytes())); err != nil {
		t.Fatalf("Restore: %v\nDump:\n%s", err, dumpText[:min(len(dumpText), 2500)])
	}

	if _, err := dst.Verify(ctx, db.VerifyOptions{}); err != nil {
		t.Fatalf("dst.Verify: %v", err)
	}

	// Verify all types & values on a_child row 1.
	rows, err := dst.Query(
		ctx,
		`from a_child | filter cid == 1 | select { cid, p_id, d, tm, ts, u, j, meta.st, f, big_txt }`,
	)
	if err != nil {
		t.Fatalf("query restored a_child: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("missing restored a_child row 1")
	}
	var (
		cid, pid    int64
		d, ts       time.Time
		tmAny, uAny any
		j           []byte
		stVal       int64
		f           float64
		bt          string
	)
	if err := rows.Scan(&cid, &pid, &d, &tmAny, &ts, &uAny, &j, &stVal, &f, &bt); err != nil {
		t.Fatalf("Scan a_child: %v", err)
	}
	if cid != 1 || pid != 10 || d.UTC().Format("2006-01-02") != "1969-12-31" ||
		ts.UTC().Format(time.RFC3339Nano) != "2026-05-01T12:30:00.5Z" ||
		stVal != -1 || math.Abs(f-(-42.0)) > 1e-9 || bt != bigTxt {
		t.Fatalf("restored a_child mismatch: cid=%d pid=%d d=%v tm=%v ts=%v u=%v st=%d f=%v btLen=%d",
			cid, pid, d, tmAny, ts, uAny, stVal, f, len(bt))
	}
	if tmStr := fmt.Sprint(tmAny); !strings.Contains(tmStr, "23:59:59.123456789") &&
		tmStr != "23h59m59.123456789s" {
		t.Fatalf("restored tm = %v", tmAny)
	}
	if uBytes, ok := uAny.([16]byte); !ok || hex.EncodeToString(uBytes[:]) != "0102030405060708090a0b0c0d0e0f10" {
		t.Fatalf("restored uuid = %#v", uAny)
	}
	jStr, jErr := jsonb.ToJSONString(j)
	if jErr != nil || jStr != `{"arr": [1, true, null], "k": "v\"q"}` {
		t.Fatalf("restored json = %q err=%v", jStr, jErr)
	}

	// Verify self-referencing cycle emp(1->2->1), view, FTS search, INCLUDE scan, and autoincrement watermark!
	empRows, err := dst.Query(ctx, `from emp | sort eid | select { eid, mgr_id }`)
	if err != nil {
		t.Fatalf("query emp: %v", err)
	}
	var mgrs []int64
	for empRows.Next() {
		var eid, mgr int64
		if err := empRows.Scan(&eid, &mgr); err != nil {
			t.Fatalf("scan emp: %v", err)
		}
		mgrs = append(mgrs, mgr)
	}
	_ = empRows.Close()
	if len(mgrs) != 2 || mgrs[0] != 2 || mgrs[1] != 1 {
		t.Fatalf("self-ref cycle mgrs = %v, want [2 1]", mgrs)
	}

	vRows, err := dst.Query(ctx, `from v_top | take 1 | select { pid, label }`)
	if err != nil {
		t.Fatalf("query v_top: %v", err)
	}
	_ = vRows.Close()

	ftsRows, err := dst.Query(ctx, `from a_child | search "short"`)
	if err != nil {
		t.Fatalf("FTS search after Restore: %v", err)
	}
	if !ftsRows.Next() {
		_ = ftsRows.Close()
		t.Fatal("expected FTS hit after Restore")
	}
	_ = ftsRows.Close()

	// Next autoincrement insert on z_parent MUST continue above max restored id (399 -> 400)!
	res, err := dst.Exec(ctx, `insert z_parent [{ label = "after-restore", big_blob = x"", all_ok = true }]`)
	if err != nil {
		t.Fatalf("post-restore insert: %v", err)
	}
	if res.LastInsertID != 400 {
		t.Fatalf("post-restore LastInsertID = %d, want 400", res.LastInsertID)
	}
}

func TestDB_DumpAndRestoreAtomicityErrorsAndGuards(t *testing.T) {
	ctx := t.Context()
	eng, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.Dump(ctx, nil); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("Dump(nil) = %v, want ErrInvalidArgument", err)
	}
	if err := eng.Restore(ctx, nil); !errors.Is(err, db.ErrInvalidArgument) {
		t.Fatalf("Restore(nil) = %v, want ErrInvalidArgument", err)
	}

	// Empty DB round-trip.
	var emptyDump bytes.Buffer
	if err := eng.Dump(ctx, &emptyDump); err != nil {
		t.Fatalf("Dump empty: %v", err)
	}
	if err := eng.Restore(ctx, bytes.NewReader(emptyDump.Bytes())); err != nil {
		t.Fatalf("Restore empty: %v", err)
	}

	// Atomic Restore rollback on mid-stream failure.
	if _, err := eng.Exec(ctx, `create table keep { id = int primary_key }; insert keep [{ id = 1 }];`); err != nil {
		t.Fatalf("seed keep: %v", err)
	}
	badStream := "create table transient { id = int primary_key };\ninsert transient [{ id = 1 }];\nfrom missing_tbl;\n"
	if err := eng.Restore(ctx, strings.NewReader(badStream)); err == nil {
		t.Fatal("expected Restore error on missing_tbl")
	}
	if _, ok := eng.Catalog().Table("transient"); ok {
		t.Fatal("atomic Restore leaked transient table after failure")
	}
	// Reject invalid UTF-8 stream cleanly.
	if err := eng.Restore(ctx, bytes.NewReader([]byte{0xff, 0xfe, ';'})); err == nil {
		t.Fatal("expected invalid UTF-8 error")
	}

	// Canceled ctx & ReadOnly & Closed guards.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := eng.Dump(cctx, &emptyDump); !errors.Is(err, context.Canceled) {
		t.Fatalf("Dump canceled = %v, want Canceled", err)
	}
	if err := eng.Restore(cctx, strings.NewReader("")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore canceled = %v, want Canceled", err)
	}

	roFS := vfs.NewMemFS()
	rwEng, err := db.Open(ctx, "ro.db", db.Options{FS: roFS})
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	_, _ = rwEng.Exec(ctx, `create table r { id = int primary_key }; insert r [{ id = 7 }];`)
	_ = rwEng.Close()
	roEng, err := db.Open(ctx, "ro.db", db.Options{FS: roFS, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open ro: %v", err)
	}
	var roDump bytes.Buffer
	if err := roEng.Dump(ctx, &roDump); err != nil {
		_ = roEng.Close()
		t.Fatalf("ro Dump: %v", err)
	}
	if err := roEng.Restore(ctx, strings.NewReader("create table x { id = int primary_key }")); !errors.Is(
		err, db.ErrReadOnly,
	) {
		_ = roEng.Close()
		t.Fatalf("ro Restore = %v, want ErrReadOnly", err)
	}
	_ = roEng.Close()
	if err := roEng.Dump(ctx, &roDump); !errors.Is(err, db.ErrClosed) {
		t.Fatalf("closed Dump = %v, want ErrClosed", err)
	}
}

func TestDB_DumpRestoreFKCyclesNonFiniteFloatsPKLessSelfFKAndSchemaEvolution(t *testing.T) {
	ctx := t.Context()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	fs := vfs.NewMemFS()
	src, err := db.Open(ctx, "cyc.db", db.Options{
		FS:            fs,
		EncryptionKey: key,
		MaxValueBytes: 1 << 20, // 1 MiB cap per value
	})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer func() { _ = src.Close() }()

	if _, err := src.Exec(ctx, `
		create type vec_t = { score = float };

		# Cross-table FK cycle via alter table add + secondary index on deferred FK column.
		create table a { id = int primary_key, name = text };
		create table b { id = int primary_key, a_id = int references a(id) on delete cascade };
		alter table a add b_id = int references b(id);
		create index idx_a_bid on a { b_id };

		# Non-finite floats (scalar + inside composite).
		create table floats_t { id = int primary_key, val = float, comp = vec_t };

		# PK-less NOT NULL UNIQUE table with nullable self-FK cycle + 2 self-FK columns.
		create table nodes {
			nid = int not_null unique,
			parent = int references nodes(nid),
			backup_parent = int references nodes(nid)
		};

		# Post-alter table (add/drop/rename) & quoted keyword identifiers.
		create table `+"`select`"+` { id = int primary_key, `+"`Order Col`"+` = int, drop_me = text };
		alter table `+"`select`"+` drop column drop_me;
		alter table `+"`select`"+` add tag = text not_null default "dflt";
		alter table `+"`select`"+` rename column tag to lbl;
	`); err != nil {
		t.Fatalf("DDL setup: %v", err)
	}

	if _, err := src.Exec(ctx, `
		insert a [{ id = 1, name = "A1", b_id = null }];
		insert b [{ id = 10, a_id = 1 }];
		from a | filter id == 1 | update { b_id = 10 };

		insert floats_t [
			{ id = 1, val = $nan, comp = { score = $pinf } },
			{ id = 2, val = $ninf, comp = { score = $nan } }
		];

		insert nodes [
			{ nid = 2, parent = null, backup_parent = null },
			{ nid = 1, parent = 2, backup_parent = 2 }
		];
		from nodes | filter nid == 2 | update { parent = 1, backup_parent = 1 };

		insert `+"`select`"+` [{ id = 7, `+"`Order Col`"+` = 99 }];
	`,
		db.NamedParam{Name: "nan", Value: math.NaN()},
		db.NamedParam{Name: "pinf", Value: math.Inf(1)},
		db.NamedParam{Name: "ninf", Value: math.Inf(-1)},
	); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	var d1, d2 bytes.Buffer
	if err := src.Dump(ctx, &d1); err != nil {
		t.Fatalf("Dump 1: %v", err)
	}
	if err := src.Dump(ctx, &d2); err != nil {
		t.Fatalf("Dump 2: %v", err)
	}
	if !bytes.Equal(d1.Bytes(), d2.Bytes()) {
		t.Fatal("Dump with 2 self-FK cols + cycles is non-deterministic")
	}

	dst, err := db.Open(ctx, "cyc_restored.db", db.Options{
		FS:            fs,
		EncryptionKey: key,
		MaxValueBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()
	if err := dst.Restore(ctx, bytes.NewReader(d1.Bytes())); err != nil {
		t.Fatalf("Restore cycle/floats/nodes: %v\nDump:\n%s", err, d1.String())
	}
	if _, err := dst.Verify(ctx, db.VerifyOptions{}); err != nil {
		t.Fatalf("Verify restored encrypted DB: %v", err)
	}

	// Verify mutual FK row & constraint still enforced.
	var abID int64
	rowsA, err := dst.Query(ctx, `from a | filter id == 1 | select { b_id }`)
	if err != nil {
		t.Fatalf("query a: %v", err)
	}
	if rowsA.Next() {
		_ = rowsA.Scan(&abID)
	}
	_ = rowsA.Close()
	if abID != 10 {
		t.Fatalf("restored a.b_id = %d, want 10", abID)
	}

	// Verify non-finite floats.
	fRows, err := dst.Query(ctx, `from floats_t | sort id | select { val, comp.score }`)
	if err != nil {
		t.Fatalf("query floats_t: %v", err)
	}
	var gotF [4]float64
	idxF := 0
	for fRows.Next() {
		var a, b float64
		if err := fRows.Scan(&a, &b); err != nil {
			t.Fatalf("Scan float: %v", err)
		}
		gotF[idxF], gotF[idxF+1] = a, b
		idxF += 2
	}
	_ = fRows.Close()
	if !math.IsNaN(gotF[0]) || !math.IsInf(gotF[1], 1) || !math.IsInf(gotF[2], -1) || !math.IsNaN(gotF[3]) {
		t.Fatalf("non-finite floats mismatch: %v", gotF)
	}

	// Verify PK-less unique self-FK cycle survived!
	nRows, err := dst.Query(ctx, `from nodes | sort nid | select { nid, parent, backup_parent }`)
	if err != nil {
		t.Fatalf("query nodes: %v", err)
	}
	var p1, bp1, p2, bp2 int64
	if nRows.Next() {
		_ = nRows.Scan(new(int64), &p1, &bp1)
	}
	if nRows.Next() {
		_ = nRows.Scan(new(int64), &p2, &bp2)
	}
	_ = nRows.Close()
	if p1 != 2 || bp1 != 2 || p2 != 1 || bp2 != 1 {
		t.Fatalf("PK-less self-FK parents = (%d,%d,%d,%d), want (2,2,1,1)", p1, bp1, p2, bp2)
	}

	// Verify quoted identifiers & alter table column default survived!
	sRows, err := dst.Query(ctx, "from `select` | select { `Order Col`, lbl }")
	if err != nil {
		t.Fatalf("query quoted table: %v", err)
	}
	var oc int64
	var lbl string
	if sRows.Next() {
		_ = sRows.Scan(&oc, &lbl)
	}
	_ = sRows.Close()
	if oc != 99 || lbl != "dflt" {
		t.Fatalf("altered quoted table = (%d, %q), want (99, dflt)", oc, lbl)
	}

	// Restore scanner UTF-8 / unclosed bracket errors & forbidden tx statements.
	for _, bad := range []struct {
		name string
		data []byte
		syn  bool
	}{
		{"invalid_utf8", []byte{0xff, 0xfe, ';'}, true},
		{"unclosed_bracket", []byte("insert a [ { id = 2 "), true},
	} {
		err := dst.Restore(ctx, bytes.NewReader(bad.data))
		if !errors.Is(err, db.ErrInvalidArgument) {
			t.Fatalf("%s err = %v, want ErrInvalidArgument", bad.name, err)
		}
		if bad.syn {
			if _, ok := errors.AsType[*db.SyntaxError](err); !ok {
				t.Fatalf("%s err = %T (%v), want *db.SyntaxError", bad.name, err, err)
			}
		}
	}
	for _, txStmt := range []string{"begin", "vacuum", "checkpoint"} {
		if err := dst.Restore(ctx, strings.NewReader(txStmt)); !errors.Is(err, db.ErrTxState) {
			t.Fatalf("Restore(%q) = %v, want ErrTxState", txStmt, err)
		}
	}
}

func TestDB_DumpRestoreMultiColTOASTAndEscapedControlSizing(t *testing.T) {
	ctx := t.Context()
	// MaxValueBytes = 1 MiB, so one row with two 700 KiB blobs + 400 KiB escaped \x01 text formats > 4.4 MiB,
	// testing Restore's scaled maxStmtBytes headroom (must exceed 2*MaxValueBytes).
	src, err := db.Open(ctx, ":memory:", db.Options{MaxValueBytes: 1 << 20})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer func() { _ = src.Close() }()
	if _, err := src.Exec(
		ctx,
		`create table wide { id = int primary_key, b1 = blob, b2 = blob, txt = text }`,
	); err != nil {
		t.Fatalf("DDL: %v", err)
	}
	b1 := bytes.Repeat([]byte{0xab}, 700*1024)
	b2 := bytes.Repeat([]byte{0xcd}, 700*1024)
	ctrl := strings.Repeat("\x01", 400*1024)
	if _, err := src.Exec(ctx, `insert wide [{ id = 1, b1 = $b1, b2 = $b2, txt = $t }]`,
		db.NamedParam{Name: "b1", Value: b1},
		db.NamedParam{Name: "b2", Value: b2},
		db.NamedParam{Name: "t", Value: ctrl},
	); err != nil {
		t.Fatalf("insert wide: %v", err)
	}

	var buf bytes.Buffer
	if err := src.Dump(ctx, &buf); err != nil {
		t.Fatalf("Dump wide: %v", err)
	}
	dst, err := db.Open(ctx, ":memory:", db.Options{MaxValueBytes: 1 << 20})
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()
	if err := dst.Restore(ctx, &buf); err != nil {
		t.Fatalf("Restore wide: %v", err)
	}
	r, err := dst.Query(ctx, `from wide | filter id == 1 | select { txt }`)
	if err != nil {
		t.Fatalf("query wide: %v", err)
	}
	var gotCtrl string
	if r.Next() {
		_ = r.Scan(&gotCtrl)
	}
	_ = r.Close()
	if len(gotCtrl) != len(ctrl) {
		t.Fatalf("restored ctrl len = %d, want %d", len(gotCtrl), len(ctrl))
	}
}

func TestDumpRestore_NegativeZeroNULTextAndTrigram(t *testing.T) {
	ctx := t.Context()
	src, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer func() { _ = src.Close() }()

	if _, err := src.Exec(ctx, `
		create table edge_docs {
			id = int primary_key,
			val = float,
			body = text
		};
		create text index idx_edge_tri on edge_docs { body } tokenizer:trigram;
	`); err != nil {
		t.Fatalf("DDL: %v", err)
	}
	negZero := math.Copysign(0, -1)
	nulText := "alpha\x00beta_substring_gamma"
	if _, err := src.Exec(ctx, `insert edge_docs [{ id = 1, val = $1, body = $2 }]`, negZero, nulText); err != nil {
		t.Fatalf("insert edge row: %v", err)
	}

	var buf bytes.Buffer
	if err := src.Dump(ctx, &buf); err != nil {
		t.Fatalf("Dump: %v", err)
	}

	dst, err := db.Open(ctx, ":memory:", db.Options{})
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()
	if err := dst.Restore(ctx, &buf); err != nil {
		t.Fatalf("Restore: %v\ndump:\n%s", err, buf.String())
	}

	r, err := dst.Query(ctx, `from edge_docs | filter id == 1 | select { val, body }`)
	if err != nil {
		t.Fatalf("query restored: %v", err)
	}
	var gotVal float64
	var gotBody string
	if !r.Next() {
		_ = r.Close()
		t.Fatal("missing restored row")
	}
	if err := r.Scan(&gotVal, &gotBody); err != nil {
		_ = r.Close()
		t.Fatalf("Scan: %v", err)
	}
	_ = r.Close()
	if gotVal != 0 || math.Signbit(gotVal) {
		t.Fatalf("restored val = %v (signbit=%v), want canonical 0.0", gotVal, math.Signbit(gotVal))
	}
	if gotBody != nulText {
		t.Fatalf("restored body = %q, want %q", gotBody, nulText)
	}

	// Verify restored trigram text index matches substring query via ~.
	tr, err := dst.Query(ctx, `from edge_docs | filter (body ~ "substring") | select { id }`)
	if err != nil {
		t.Fatalf("trigram ~ query: %v", err)
	}
	var hitID int64
	if !tr.Next() {
		_ = tr.Close()
		t.Fatal("expected trigram ~ match on restored index")
	}
	if err := tr.Scan(&hitID); err != nil || hitID != 1 {
		_ = tr.Close()
		t.Fatalf("trigram hit = (%d, %v), want (1, nil)", hitID, err)
	}
	_ = tr.Close()
}

func TestDumpRestore_AutoincrementWatermarkPreserved(t *testing.T) {
	ctx := t.Context()

	t.Run("trailing deletes preserve high water mark", func(t *testing.T) {
		src, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open src: %v", err)
		}
		defer func() { _ = src.Close() }()

		if _, err := src.Exec(ctx, `
			create table items {
				id = int primary_key autoincrement,
				label = text not_null
			};
		`); err != nil {
			t.Fatalf("create table: %v", err)
		}
		for i := 1; i <= 10; i++ {
			if _, err := src.Exec(ctx, `insert items [{ label = $1 }]`, fmt.Sprintf("item-%d", i)); err != nil {
				t.Fatalf("insert %d: %v", i, err)
			}
		}
		if _, err := src.Exec(ctx, `from items | filter id >= 6 | delete`); err != nil {
			t.Fatalf("delete 6..10: %v", err)
		}

		var dumpBuf bytes.Buffer
		if err := src.Dump(ctx, &dumpBuf); err != nil {
			t.Fatalf("Dump: %v", err)
		}
		dumpStr := dumpBuf.String()
		if !strings.Contains(dumpStr, "alter table items restart id = 11;") {
			t.Fatalf("dump missing restart statement:\n%s", dumpStr)
		}

		// DumpSchema must omit runtime sequence watermarks.
		var schemaBuf bytes.Buffer
		if err := src.DumpSchema(ctx, &schemaBuf); err != nil {
			t.Fatalf("DumpSchema: %v", err)
		}
		if strings.Contains(schemaBuf.String(), "restart") {
			t.Fatalf("DumpSchema should not include runtime sequence restart:\n%s", schemaBuf.String())
		}

		dst, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open dst: %v", err)
		}
		defer func() { _ = dst.Close() }()
		if err := dst.Restore(ctx, &dumpBuf); err != nil {
			t.Fatalf("Restore: %v\ndump:\n%s", err, dumpStr)
		}

		res, err := dst.Exec(ctx, `insert items [{ label = "next" }]`)
		if err != nil {
			t.Fatalf("post-restore insert: %v", err)
		}
		if res.LastInsertID != 11 {
			t.Fatalf("post-restore LastInsertID = %d, want 11", res.LastInsertID)
		}
	})

	t.Run("all rows deleted preserves watermark", func(t *testing.T) {
		src, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open src: %v", err)
		}
		defer func() { _ = src.Close() }()

		if _, err := src.Exec(
			ctx,
			`create table items { id = int primary_key autoincrement, label = text };`,
		); err != nil {
			t.Fatalf("DDL: %v", err)
		}
		for i := 1; i <= 5; i++ {
			if _, err := src.Exec(ctx, `insert items [{ label = "x" }]`); err != nil {
				t.Fatalf("insert %d: %v", i, err)
			}
		}
		if _, err := src.Exec(ctx, `from items | delete`); err != nil {
			t.Fatalf("delete all: %v", err)
		}

		var dumpBuf bytes.Buffer
		if err := src.Dump(ctx, &dumpBuf); err != nil {
			t.Fatalf("Dump: %v", err)
		}

		dst, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open dst: %v", err)
		}
		defer func() { _ = dst.Close() }()
		if err := dst.Restore(ctx, &dumpBuf); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		res, err := dst.Exec(ctx, `insert items [{ label = "after-empty" }]`)
		if err != nil {
			t.Fatalf("insert: %v", err)
		}
		if res.LastInsertID != 6 {
			t.Fatalf("post-restore LastInsertID = %d, want 6", res.LastInsertID)
		}
	})

	t.Run("no redundant restart when max row equals watermark", func(t *testing.T) {
		src, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open src: %v", err)
		}
		defer func() { _ = src.Close() }()

		if _, err := src.Exec(
			ctx,
			`create table items { id = int primary_key autoincrement, label = text };`,
		); err != nil {
			t.Fatalf("DDL: %v", err)
		}
		for i := 1; i <= 5; i++ {
			if _, err := src.Exec(ctx, `insert items [{ label = "x" }]`); err != nil {
				t.Fatalf("insert %d: %v", i, err)
			}
		}

		var dumpBuf bytes.Buffer
		if err := src.Dump(ctx, &dumpBuf); err != nil {
			t.Fatalf("Dump: %v", err)
		}
		if strings.Contains(dumpBuf.String(), "restart") {
			t.Fatalf("unexpected restart statement in dump:\n%s", dumpBuf.String())
		}

		dst, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open dst: %v", err)
		}
		defer func() { _ = dst.Close() }()
		if err := dst.Restore(ctx, &dumpBuf); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		res, err := dst.Exec(ctx, `insert items [{ label = "sixth" }]`)
		if err != nil {
			t.Fatalf("insert: %v", err)
		}
		if res.LastInsertID != 6 {
			t.Fatalf("LastInsertID = %d, want 6", res.LastInsertID)
		}
	})

	t.Run("savepoint rollback undoes restart", func(t *testing.T) {
		d, err := db.Open(ctx, ":memory:", db.Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = d.Close() }()

		if _, err := d.Exec(ctx, `
			create table items { id = int primary_key autoincrement, label = text };
			insert items [{ label = "one" }];
		`); err != nil {
			t.Fatalf("setup: %v", err)
		}

		err = d.Update(ctx, func(wtx *db.WriteTx) error {
			if _, err := wtx.Exec(ctx, `savepoint sp`); err != nil {
				return err
			}
			if _, err := wtx.Exec(ctx, `alter table items restart id = 500`); err != nil {
				return err
			}
			if _, err := wtx.Exec(ctx, `rollback to sp`); err != nil {
				return err
			}
			res, err := wtx.Exec(ctx, `insert items [{ label = "two" }]`)
			if err != nil {
				return err
			}
			if res.LastInsertID != 2 {
				return fmt.Errorf("LastInsertID = %d, want 2", res.LastInsertID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Update savepoint: %v", err)
		}
	})

	t.Run("downward restart below max row id is preserved", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			restart int64
			wantID  int64
		}{
			{name: "restart_to_3", restart: 3, wantID: 3},
			{name: "restart_to_1", restart: 1, wantID: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				src, err := db.Open(ctx, ":memory:", db.Options{})
				if err != nil {
					t.Fatalf("Open src: %v", err)
				}
				defer func() { _ = src.Close() }()

				if _, err := src.Exec(
					ctx,
					`create table items { id = int primary_key autoincrement, label = text };`,
				); err != nil {
					t.Fatalf("DDL: %v", err)
				}
				if _, err := src.Exec(
					ctx,
					`insert items [{ id = 10, label = "ten" }]`,
				); err != nil {
					t.Fatalf("insert 10: %v", err)
				}
				if _, err := src.Exec(
					ctx,
					fmt.Sprintf("alter table items restart id = %d", tc.restart),
				); err != nil {
					t.Fatalf("restart: %v", err)
				}

				var dumpBuf bytes.Buffer
				if err := src.Dump(ctx, &dumpBuf); err != nil {
					t.Fatalf("Dump: %v", err)
				}

				dst, err := db.Open(ctx, ":memory:", db.Options{})
				if err != nil {
					t.Fatalf("Open dst: %v", err)
				}
				defer func() { _ = dst.Close() }()
				if err := dst.Restore(ctx, &dumpBuf); err != nil {
					t.Fatalf("Restore: %v\ndump:\n%s", err, dumpBuf.String())
				}

				res, err := dst.Exec(ctx, `insert items [{ label = "next" }]`)
				if err != nil {
					t.Fatalf("post-restore insert: %v", err)
				}
				if res.LastInsertID != tc.wantID {
					t.Fatalf("post-restore LastInsertID = %d, want %d", res.LastInsertID, tc.wantID)
				}
			})
		}
	})
}
