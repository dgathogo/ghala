package catalog

import (
	"bytes"
	"reflect"
	"testing"

	"ghala.dev/internal/page"
	"ghala.dev/internal/prql/ir"
)

func FuzzSysRowDecode(f *testing.F) {
	seeds := []sysRow{
		{
			kind: KindEnum,
			enum: sysEnumRow{name: "status", enumID: 1, canonicalDDL: "create enum status { ok = 1 }"},
		},
		{
			kind: KindType,
			typ:  sysTypeRow{name: "addr", canonicalDDL: "create type addr = { city = text }"},
		},
		{
			kind: KindTable,
			tbl:  sysTableRow{name: "users", canonicalDDL: "create table users { id = int primary_key }"},
		},
		{
			kind: KindIndex,
			idx: sysIndexRow{
				name:         "idx_users_name",
				tableName:    "users",
				rootPageID:   page.ID(12),
				unique:       true,
				isPKBacking:  false,
				canonicalDDL: "create unique index idx_users_name on users { name }",
			},
		},
		{
			kind: KindTextIndex,
			tidx: sysTextIndexRow{
				name:         "fts_docs",
				tableName:    "docs",
				rootPageID:   page.ID(24),
				tokenizer:    "unicode",
				canonicalDDL: "create text index fts_docs on docs { body }",
			},
		},
		{
			kind: KindView,
			view: sysViewRow{name: "active_users", canonicalDDL: "create view active_users = from users"},
		},
		{
			kind: KindSequence,
			seq:  sysSequenceRow{tableName: "users", sequenceCol: "id", sequenceVal: 42},
		},
		{
			kind: KindTableMeta,
			meta: sysTableMeta{
				tableName:   "users",
				rootPageID:  page.ID(5),
				clusteredPK: true,
				maxColumnID: 2,
				cols: []sysColumnMeta{
					{
						columnName:          "id",
						columnID:            1,
						hasInitialDefault:   false,
						initialDefaultBytes: nil,
						checkName:           "",
					},
					{
						columnName:          "tag",
						columnID:            2,
						hasInitialDefault:   true,
						initialDefaultBytes: []byte{1, 2, 3, 4},
						checkName:           "chk_tag",
					},
				},
			},
		},
	}
	for _, s := range seeds {
		f.Add(encodeSysRow(s))
	}
	f.Add([]byte{})
	f.Add([]byte{sysRowFormatVersion, byte(KindTableMeta), 0, 0})
	f.Add([]byte{sysRowFormatVersion, 99, 0, 0})
	f.Add([]byte{sysRowFormatVersion, byte(KindEnum), 1, 0})

	b := NewBuilder(1, page.ID(1))
	if err := b.AddTable(TableDef{
		Name:       "t",
		RootPageID: page.ID(2),
		Columns: []ColumnDef{
			{Name: "id", ColumnID: 1, Type: ir.TypeInt, PrimaryKey: true},
		},
		ClusteredPK: true,
		PKColumns:   []string{"id"},
	}); err != nil {
		f.Fatalf("AddTable: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		f.Fatalf("Build: %v", err)
	}
	probeCols := []ColumnDef{
		{Name: "c_bool", Type: ir.TypeBool, Nullable: true},
		{Name: "c_int", Type: ir.TypeInt, Nullable: true},
		{Name: "c_float", Type: ir.TypeFloat, Nullable: true},
		{Name: "c_text", Type: ir.TypeText, Nullable: true},
		{Name: "c_blob", Type: ir.TypeBlob, Nullable: true},
		{Name: "c_json", Type: ir.TypeJSON, Nullable: true},
		{Name: "c_date", Type: ir.TypeDate, Nullable: true},
		{Name: "c_time", Type: ir.TypeTime, Nullable: true},
		{Name: "c_ts", Type: ir.TypeTimestamp, Nullable: true},
		{Name: "c_uuid", Type: ir.TypeUUID, Nullable: true},
		{Name: "c_enum", Type: ir.TypeEnum, Nullable: true, EnumID: 1},
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 8192 {
			raw = raw[:8192]
		}
		for _, col := range probeCols {
			_, _ = decodeInitialDefault(cat, col, raw)
		}

		row, err := decodeSysRow(raw)
		if err != nil {
			return
		}
		reEnc := encodeSysRow(row)
		row2, err := decodeSysRow(reEnc)
		if err != nil {
			t.Fatalf("re-decode after encodeSysRow failed: %v (row=%+v)", err, row)
		}
		if !reflect.DeepEqual(row, row2) {
			t.Fatalf("sysRow round-trip mismatch:\n got=%+v\nwant=%+v", row2, row)
		}
		if !bytes.Equal(reEnc, raw) {
			t.Fatalf("canonical re-encode mismatch: got %x want %x", reEnc, raw)
		}
	})
}
