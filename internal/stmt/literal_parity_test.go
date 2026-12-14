package stmt_test

import (
	"fmt"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
)

func TestPRQLAndRecordLiteralCorpusParity(t *testing.T) {
	b := catalog.NewBuilder(1, 0)
	if err := b.AddTable(catalog.TableDef{
		Name:       "lit",
		RootPageID: 2,
		Columns: []catalog.ColumnDef{
			{Name: "id", Type: ir.TypeInt, PrimaryKey: true},
			{Name: "d", Type: ir.TypeDate, Nullable: true},
			{Name: "tm", Type: ir.TypeTime, Nullable: true},
			{Name: "ts", Type: ir.TypeTimestamp, Nullable: true},
			{Name: "u", Type: ir.TypeUUID, Nullable: true},
			{Name: "j", Type: ir.TypeJSON, Nullable: true},
		},
	}); err != nil {
		t.Fatalf("AddTable: %v", err)
	}
	cat, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	type corpusCase struct {
		col        string
		lit        string
		wantOK     bool
		recordFn   func(string) error
		checkAtLit bool
	}

	parseDateErr := func(s string) error { _, e := record.ParseDate(s); return e }
	parseTimeErr := func(s string) error { _, e := record.ParseTime(s); return e }
	parseTimestampErr := func(s string) error { _, e := record.ParseTimestampLiteral(s); return e }
	parseUUIDErr := func(s string) error { _, e := record.ParseUUID(s); return e }
	parseJSONErr := func(s string) error { _, e := record.JSONTextValue([]byte(s)); return e }

	cases := []corpusCase{
		{"d", "2024-02-29", true, parseDateErr, true},
		{"d", "2023-02-29", false, parseDateErr, true},
		{"d", "1969-12-31T23:59:59Z", true, parseDateErr, false},
		{"d", "2026-06-01T12:00:00+23:59", true, parseDateErr, false},
		{"d", "2026-06-01T12:00:00-23:59", true, parseDateErr, false},
		{"d", "2026-06-01T12:00:00+24:00", false, parseDateErr, false},
		{"d", "2026-06-01T12:00:00-24:00", false, parseDateErr, false},
		{"d", "0001-01-01", true, parseDateErr, true},
		{"d", "9999-12-31", true, parseDateErr, true},

		// Times
		{"tm", "00:00", true, parseTimeErr, true},
		{"tm", "23:59:59.999999999", true, parseTimeErr, true},
		{"tm", "24:00:00", false, parseTimeErr, true},
		{"tm", "12:00:00Z", false, parseTimeErr, true},

		// Timestamps
		{"ts", "2026-06-01T12:30:00+23:59", true, parseTimestampErr, true},
		{"ts", "2026-06-01T12:30:00-23:59", true, parseTimestampErr, true},
		{"ts", "2026-06-01T12:30:00+24:00", false, parseTimestampErr, true},
		{"ts", "2026-06-01T12:30:00-24:00", false, parseTimestampErr, true},
		{"ts", "2026-06-01", true, parseTimestampErr, false},
		{"ts", "2026-06-01T12:30:45.123456789", true, parseTimestampErr, false},
		{"ts", "2026-06-01 12:30:45.123456789", true, parseTimestampErr, false},
		{"ts", "2026-06-01T12:30:45.123456789Z", true, parseTimestampErr, true},
		{"ts", "2026-06-01 24:00:00", false, parseTimestampErr, false},

		// UUIDs
		{"u", "01020304-0506-0708-090a-0b0c0d0e0f10", true, parseUUIDErr, false},
		{"u", "01020304-0506-0708-090A-0B0C0D0E0F10", true, parseUUIDErr, false},
		{"u", "0102030405060708090a0b0c0d0e0f10", false, parseUUIDErr, false},
		{"u", "01020304-0506-0708-090a-0b0c0d0e0f1g", false, parseUUIDErr, false},

		// JSON
		{"j", `{"k": [1, true, null]}`, true, parseJSONErr, false},
		{"j", `{"k":`, false, parseJSONErr, false},
	}

	for _, tc := range cases {
		recErr := tc.recordFn(tc.lit)
		if (recErr == nil) != tc.wantOK {
			t.Fatalf("record parse %s=%q err=%v, wantOK=%v", tc.col, tc.lit, recErr, tc.wantOK)
		}

		q := fmt.Sprintf(`from lit | filter %s == %q`, tc.col, tc.lit)
		_, prqlErr := prql.CompileQuery(q, cat)
		if (prqlErr == nil) != (recErr == nil) {
			t.Fatalf(
				"parity mismatch on %s=%q: prqlErr=%v vs recordErr=%v",
				tc.col, tc.lit, prqlErr, recErr,
			)
		}

		if tc.checkAtLit {
			qAt := fmt.Sprintf(`from lit | filter %s == @%s`, tc.col, tc.lit)
			_, atErr := prql.CompileQuery(qAt, cat)
			if (atErr == nil) != (recErr == nil) {
				t.Fatalf(
					"@literal parity mismatch on %s=@%s: atErr=%v vs recordErr=%v",
					tc.col, tc.lit, atErr, recErr,
				)
			}
		}
	}
}
