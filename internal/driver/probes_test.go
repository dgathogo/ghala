package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"testing"
)

type customValuerAddress struct {
	StreetName string
	ZipCode    int64
}

func (a customValuerAddress) DatabaseValue() (map[string]any, error) {
	return map[string]any{
		"street": a.StreetName,
		"zip":    a.ZipCode,
	}, nil
}

type plainAddress struct {
	Street string `zenithdb:"street"`
	Zip    int64  `zenithdb:"zip"`
}

func TestNamedValueChecker_IntegrationProbes(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "probes.zdb")
	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
create type Address { street = text, zip = int }
create table accounts { id = int primary_key, location = Address }
`)
	if err != nil {
		t.Fatalf("create table failed: %v", err)
	}

	ctx := context.Background()

	// 1. Plain struct param
	pAddr := plainAddress{Street: "Market St", Zip: 94103}
	_, err = db.ExecContext(ctx, "insert accounts [ { id = 1, location = $1 } ]", pAddr)
	if err != nil {
		t.Fatalf("insert struct failed: %v", err)
	}

	// 2. Pointer to struct param
	_, err = db.ExecContext(ctx, "insert accounts [ { id = 2, location = $1 } ]", &pAddr)
	if err != nil {
		t.Fatalf("insert pointer to struct failed: %v", err)
	}

	// 3. Map param
	mAddr := map[string]any{"street": "Mission St", "zip": int64(94110)}
	_, err = db.ExecContext(ctx, "insert accounts [ { id: 3, location: $1 } ]", mAddr)
	if err != nil {
		t.Fatalf("insert map failed: %v", err)
	}

	// 4. CompositeValuer implementation
	cvAddr := customValuerAddress{StreetName: "Folsom St", ZipCode: 94107}
	_, err = db.ExecContext(ctx, "insert accounts [ { id: 4, location: $1 } ]", cvAddr)
	if err != nil {
		t.Fatalf("insert CompositeValuer failed: %v", err)
	}

	// 5. Nil pointer param -> null composite
	var nilAddr *plainAddress
	_, err = db.ExecContext(ctx, "insert accounts [ { id: 5, location: $1 } ]", nilAddr)
	if err != nil {
		t.Fatalf("insert nil pointer failed: %v", err)
	}

	// Verify all 5 rows exist
	rows, err := db.Query("from accounts | select { id, location.street, location.zip } | sort { id }")
	if err != nil {
		t.Fatalf("query accounts failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var count int
	for rows.Next() {
		var id int64
		var street sql.NullString
		var zip sql.NullInt64
		if err := rows.Scan(&id, &street, &zip); err != nil {
			t.Fatalf("scan row %d failed: %v", count+1, err)
		}
		count++
		if id == 5 && (street.Valid || zip.Valid) {
			t.Errorf("expected null location for row 5, got street=%+v zip=%+v", street, zip)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows iteration failed: %v", err)
	}
	if count != 5 {
		t.Fatalf("expected 5 rows, got %d", count)
	}

	// 6. Test scalar types & byte slices in CheckNamedValue
	c := &Conn{}
	var nvInt driver.NamedValue
	nvInt.Value = int32(42)
	_ = c.CheckNamedValue(&nvInt)
	if nvInt.Value != int64(42) {
		t.Errorf("expected int64(42), got %v", nvInt.Value)
	}

	var nvFloat driver.NamedValue
	nvFloat.Value = float32(3.14)
	_ = c.CheckNamedValue(&nvFloat)

	var nvBytes driver.NamedValue
	nvBytes.Value = []byte{0x01, 0x02}
	_ = c.CheckNamedValue(&nvBytes)
}
