package engine

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

// Contract: Release and GetOrCreateWithOptions never race so a caller never
// receives a Database that is concurrently torn down by Release.
func TestDatabase_ReleaseGetOrCreateRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifecycle.zdb")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				db, err := GetOrCreate(path)
				if err != nil {
					t.Errorf("GetOrCreate: %v", err)
					return
				}
				if db.IsClosed() {
					t.Errorf("GetOrCreate returned a closed Database")
				}
				if err := db.Release(); err != nil {
					t.Errorf("Release: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// Contract: closing a Database while autocommit DML is running never panics or
// writes to a closed WAL/FileManager.
func TestDatabase_CloseDuringAutocommitDML(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "close_dml.zdb")
	db, err := GetOrCreate(path)
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if _, err := db.Exec(ctx, "create table t { id = int, v = int }"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 50 {
			_, err := db.Exec(ctx, "insert t [ { id: $1, v: $2 } ]", i, i)
			if err != nil {
				return
			}
		}
	})
	_ = db.Close()
	wg.Wait()
}
