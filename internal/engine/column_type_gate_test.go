package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// Contract: the compile-time column-type gate surfaces end-to-end. A create
// statement with an array/tuple/func column type fails with the sema
// sentinel — never the backend's generic unknown-type error — and the
// message names the alternative.

func TestCreateTable_ArrayColumnRejectedLoudly(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := t.Context()

	_, err = db.Exec(ctx, `create table t { id = int, tags = [text] }`)
	if !errors.Is(err, prql.ErrUnsupportedColumnType) {
		t.Fatalf("err = %v, want prql.ErrUnsupportedColumnType", err)
	}
	// Loud: the message names the supported alternative.
	if !strings.Contains(err.Error(), "json") {
		t.Errorf("error %v does not name the json alternative", err)
	}
}
