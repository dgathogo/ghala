package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func BenchmarkDriverExec(b *testing.B) {
	tmpDir := b.TempDir()
	dbPath := filepath.Join(tmpDir, "bench_exec.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create table users [ id: int64, name: string ]`)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		_, err := db.Exec(`insert users [ { id: 1, name: "bench" } ]`)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDriverQuery(b *testing.B) {
	tmpDir := b.TempDir()
	dbPath := filepath.Join(tmpDir, "bench_query.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	_, _ = db.Exec(`create table users [ id: int64, name: string ]`)
	_, _ = db.Exec(`insert users [ { id: 1, name: "Alice" } ]`)

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		rows, err := db.Query(`from users | select { id, name }`)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			var id int64
			var name string
			_ = rows.Scan(&id, &name)
		}
		_ = rows.Err()
		_ = rows.Close()
	}
}

func BenchmarkDriverScanStruct(b *testing.B) {
	tmpDir := b.TempDir()
	dbPath := filepath.Join(tmpDir, "bench_struct.zdb")

	db, err := sql.Open("zenith", dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`create type Address [ street: string, zip: int64 ]`)
	if err != nil {
		b.Fatal(err)
	}
	_, err = db.Exec(`create table users [ id: int64, name: string, location: Address ]`)
	if err != nil {
		b.Fatal(err)
	}
	_, err = db.Exec(`insert users [ { id: 1, name: "Alice", location.street: "Main St", location.zip: 94105 } ]`)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		rows, err := db.Query(`from users | select { id, name, location.street, location.zip }`)
		if err != nil {
			b.Fatal(err)
		}
		var u TestUser
		if rows.Next() {
			_ = ScanStruct(rows, &u)
		}
		_ = rows.Close()
	}
}
