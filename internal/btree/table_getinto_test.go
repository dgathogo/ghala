package btree

import (
	"bytes"
	"testing"

	"ghala.dev/internal/pager"
)

func TestTable_GetIntoAndHasParityAndZeroAlloc(t *testing.T) {
	ctx := t.Context()
	p := openMemPager(t, false, 0)

	var tbl Table
	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		created, err := CreateTable(ctx, rw)
		if err != nil {
			return err
		}
		tbl = created
		return nil
	}); err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	// Empty table checks.
	if err := p.View(ctx, func(r *pager.ReadTx) error {
		has, err := tbl.Has(ctx, r, 10)
		if err != nil || has {
			t.Fatalf("empty Has(10) = (%v, %v), want (false, nil)", has, err)
		}
		buf := make([]byte, 0, 128)
		got, found, err := tbl.GetInto(ctx, r, 10, buf)
		if err != nil || found || len(got) != 0 {
			t.Fatalf("empty GetInto(10) = (%d, %v, %v), want (0, false, nil)", len(got), found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	inlineA := bytes.Repeat([]byte("a"), 96)
	inlineB := bytes.Repeat([]byte("b"), 140)
	overflow := bytes.Repeat([]byte("Z"), 6000)

	if err := p.Update(ctx, func(rw pager.PageReadWriter) error {
		if err := tbl.Insert(ctx, rw, 10, inlineA); err != nil {
			return err
		}
		if err := tbl.Insert(ctx, rw, 30, inlineB); err != nil {
			return err
		}
		return tbl.Insert(ctx, rw, 50, overflow)
	}); err != nil {
		t.Fatalf("Insert: %v", err)
	}

	if err := p.View(ctx, func(r *pager.ReadTx) error {
		for _, tc := range []struct {
			key   int64
			found bool
			want  []byte
		}{
			{5, false, nil},
			{10, true, inlineA},
			{20, false, nil},
			{30, true, inlineB},
			{40, false, nil},
			{50, true, overflow},
			{99, false, nil},
		} {
			has, err := tbl.Has(ctx, r, tc.key)
			if err != nil || has != tc.found {
				t.Fatalf("Has(%d) = (%v, %v), want (%v, nil)", tc.key, has, err, tc.found)
			}
			want, wFound, wErr := tbl.GetInto(ctx, r, tc.key, nil)
			if wErr != nil || wFound != tc.found || !bytes.Equal(want, tc.want) {
				t.Fatalf("GetInto(%d) = (%d, %v, %v)", tc.key, len(want), wFound, wErr)
			}
		}

		// Buffer reuse across inline -> missing -> inline -> overflow.
		scratch := make([]byte, 0, 256)
		got, found, err := tbl.GetInto(ctx, r, 10, scratch[:0])
		if err != nil || !found || !bytes.Equal(got, inlineA) {
			t.Fatalf("GetInto(10) mismatch")
		}
		// Mutating returned slice must not affect subsequent reads or cached pages.
		got[0] = 'X'

		gotMiss, foundMiss, err := tbl.GetInto(ctx, r, 20, got[:0])
		if err != nil || foundMiss || len(gotMiss) != 0 {
			t.Fatalf("GetInto(20) miss = (%d, %v, %v)", len(gotMiss), foundMiss, err)
		}

		gotB, foundB, err := tbl.GetInto(ctx, r, 30, gotMiss[:0])
		if err != nil || !foundB || !bytes.Equal(gotB, inlineB) {
			t.Fatalf("GetInto(30) mismatch")
		}
		gotA2, foundA2, err := tbl.GetInto(ctx, r, 10, gotB[:0])
		if err != nil || !foundA2 || !bytes.Equal(gotA2, inlineA) {
			t.Fatalf("GetInto(10) after mutation got %q", gotA2[:1])
		}

		gotOv, foundOv, err := tbl.GetInto(ctx, r, 50, gotA2[:0])
		if err != nil || !foundOv || !bytes.Equal(gotOv, overflow) {
			t.Fatalf("GetInto(50) overflow mismatch")
		}

		// Warm GetInto and Has must be zero-alloc on inline buffer-pool hits.
		hasAllocs := testing.AllocsPerRun(50, func() {
			ok, herr := tbl.Has(ctx, r, 10)
			if herr != nil || !ok {
				t.Fatalf("Has(10) = (%v, %v)", ok, herr)
			}
		})
		if hasAllocs != 0 {
			t.Fatalf("Table.Has warm allocs = %.1f, want 0", hasAllocs)
		}

		getBuf := make([]byte, 0, 256)
		getAllocs := testing.AllocsPerRun(50, func() {
			var gerr error
			var gf bool
			getBuf, gf, gerr = tbl.GetInto(ctx, r, 10, getBuf[:0])
			if gerr != nil || !gf || len(getBuf) != len(inlineA) {
				t.Fatalf("GetInto(10) = (%d, %v, %v)", len(getBuf), gf, gerr)
			}
		})
		if getAllocs != 0 {
			t.Fatalf("Table.GetInto warm allocs = %.1f, want 0", getAllocs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
