package driver

import (
	"reflect"
	"strings"
	"testing"
)

// Fuzz targets for the driver boundary parsers. Contracts:
//   - ParseDSN returns a Config or an error — never a panic — for any DSN text.
//   - Column-path resolution returns a field index chain or "not found" — never
//     a panic — for any column name against a fixed struct shape.

// fuzzScanTarget is a fixed struct shape exercising a flat tag, a nested
// composite, and an untagged field.
type fuzzScanTarget struct {
	ID       int64          `ghala:"id"`
	Name     string         `ghala:"name"`
	Location fuzzScanNested `ghala:"location"`
	Untagged int64
}

type fuzzScanNested struct {
	Street string `ghala:"street"`
	Zip    int64  `ghala:"zip"`
}

// FuzzParseDSN drives the DSN parser with arbitrary text: hostile query
// parameters, bad escapes, unicode, and empty paths must yield a Config or an
// error, never a panic.
func FuzzParseDSN(f *testing.F) {
	seeds := []string{
		"",
		" ",
		":memory:",
		"/tmp/ghala.ghala",
		"file.ghala?foo=bar",
		"file.ghala?x=1&y=2",
		"file.ghala?%zz=1",
		"file.ghala?",
		"file.ghala?a=b&c=d",
		"café.ghala?foo=TRUE",
		"file.ghala?busy_timeout=500ms",
		"file.ghala?busy_timeout=2000&durability=os-crash",
		"file.ghala?durability=power-loss",
		":memory:?durability=process-crash",
		"file.ghala?busy_timeout=-1",
		"file.ghala?durability=invalid",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, dsn string) {
		cfg, err := ParseDSN(dsn)
		if err != nil {
			if cfg != nil {
				t.Fatalf("ParseDSN returned a config alongside error %v", err)
			}
			return
		}
		if cfg == nil {
			t.Fatal("ParseDSN returned nil config and nil error")
		}
		// A successful parse yields a non-empty path with no query component:
		// the DSN is a filesystem path or ":memory:".
		if cfg.Path == "" {
			t.Fatalf("parsed empty path for DSN %q", dsn)
		}
		if strings.ContainsRune(cfg.Path, '?') {
			t.Fatalf("parsed path %q retains a query component for DSN %q", cfg.Path, dsn)
		}
	})
}

// FuzzScanStructPlan drives column-path resolution with arbitrary column lists
// against a fixed struct shape. findFieldIndexPath is the pure resolver that
// resolveScanPlan caches; fuzzing it directly avoids growing the package-global
// scan-plan cache without bound across millions of execs.
func FuzzScanStructPlan(f *testing.F) {
	seeds := []string{
		"",
		"id",
		"name",
		"location",
		"location.street",
		"location.zip",
		"location.missing",
		"id\x00name\x00location.street",
		"ID\x00NAME\x00LOCATION.ZIP",
		"a.b.c.d.e",
		".",
		"..",
		"location.",
		".street",
		"untagged",
		"id\x00id\x00id",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	typ := reflect.TypeFor[fuzzScanTarget]()

	f.Fuzz(func(t *testing.T, raw string) {
		// Columns are NUL-separated so the fuzzer can drive multi-column lists.
		for col := range strings.SplitSeq(raw, "\x00") {
			chain, found := findFieldIndexPath(typ, col)
			if !found {
				if chain != nil {
					t.Fatalf("column %q: not found but returned chain %v", col, chain)
				}
				continue
			}
			// A found chain must traverse real struct fields from the root type.
			curr := typ
			for _, idx := range chain {
				for curr.Kind() == reflect.Pointer {
					curr = curr.Elem()
				}
				if curr.Kind() != reflect.Struct || idx < 0 || idx >= curr.NumField() {
					t.Fatalf("column %q: chain %v escapes struct %v", col, chain, typ)
				}
				curr = curr.Field(idx).Type
			}
		}
	})
}
