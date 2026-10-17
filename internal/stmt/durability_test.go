package stmt

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/encoding"
	"github.com/dgathogo/zenithdb/internal/table"
	"github.com/dgathogo/zenithdb/internal/wal"
)

// Contract tests for the executors' durability and guard paths:
//
//   - A CREATE ENUM executed with a WAL writer appends a catalog-page frame
//     and terminates it with its own commit mark: implicit DDL is durable per
//     statement without a full catalog rewrite.
//   - The DML executor refuses nil statements and nil providers with errors
//     instead of panicking.

func TestDDLExecutor_CreateEnumLogsCatalogPage(t *testing.T) {
	walPath := filepath.Join(t.TempDir(), "enumwal")
	w, err := wal.OpenWriter(walPath)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w.Close()

	cat := catalog.NewCatalog()
	ddl := NewDDLExecutor(cat, w, nil, 7)

	stmt := compileDDL(t, cat, `create enum tier { bronze = 3, gold = 300 }`)
	if err := ddl.Execute(stmt); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	data, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("read WAL: %v", err)
	}
	rec := wal.AnalyzeWAL(data)
	if rec.FrameCount() == 0 {
		t.Fatal("CREATE ENUM appended no catalog page frame")
	}
	if !rec.IsCommitted(7) {
		t.Fatal("implicit DDL must terminate its frames with a commit mark")
	}
}

func TestDMLExecutor_GuardRejections(t *testing.T) {
	tbl := newTestTable(t,
		[]string{"id"},
		[]table.ColumnMeta{{Name: "id", TypeID: encoding.TypeInt, IsPrimary: true}},
	)
	provider := &MockTableProvider{tables: map[string]*table.Table{"t": tbl}}

	dml := NewDMLExecutor(provider, nil, 1)
	if _, err := dml.Execute(nil); err == nil {
		t.Fatal("nil statement accepted")
	}

	empty := NewDMLExecutor(nil, nil, 1)
	stmt := compileDML(t, provider, nil, "insert t [ { id = 1 } ]")
	if _, err := empty.Execute(stmt); err == nil {
		t.Fatal("nil provider accepted")
	}
}
