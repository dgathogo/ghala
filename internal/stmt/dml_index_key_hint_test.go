package stmt_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"ghala.dev/internal/catalog"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
	"ghala.dev/internal/vfs"
)

func TestDML_IndexKeyTooLargeTextHintVsBlob(t *testing.T) {
	ctx := t.Context()
	p, err := pager.Open(ctx, "dml_key_hint.db", pager.Options{FS: vfs.NewMemFS()})
	if err != nil {
		t.Fatalf("pager.Open: %v", err)
	}
	defer func() { _ = p.Close() }()

	rtx, err := p.BeginRead()
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	mgr, err := catalog.Load(ctx, rtx)
	_ = rtx.Close()
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}

	comp := prql.NewCompiler()
	execOne := func(src string, args ...record.Value) error {
		return p.Update(ctx, func(rw pager.PageReadWriter) error {
			wcat, berr := mgr.BeginWrite(ctx, rw)
			if berr != nil {
				return berr
			}
			stmts, perr := prql.ParseStatements(src)
			if perr != nil {
				return perr
			}
			sctx := &stmt.StmtContext{RW: rw, WCat: wcat, Mem: exec.NewMemoryAccount(0, nil), Params: exec.Params(args)}
			for _, astStmt := range stmts {
				irStmt, lerr := comp.Lower(astStmt, wcat.Current())
				if lerr != nil {
					return lerr
				}
				switch s := irStmt.(type) {
				case *ir.InsertStmt, *ir.UpdateStmt, *ir.DeleteStmt:
					op, _, derr := stmt.ExecuteDML(ctx, sctx, s)
					if derr != nil {
						return derr
					}
					if op != nil {
						_ = op.Close()
					}
				default:
					if derr := stmt.ExecuteDDL(ctx, sctx, s); derr != nil {
						return derr
					}
				}
			}
			return nil
		})
	}

	if err := execOne(`
		create table docs { id = int primary_key, title = text, raw = blob };
		create index idx_docs_title on docs { title };
		create index idx_docs_raw on docs { raw };
		insert docs [{ id = 1, title = "ok", raw = $1 }];
	`, record.BlobValue([]byte{0x01})); err != nil {
		t.Fatalf("setup: %v", err)
	}

	bigText := strings.Repeat("x", record.MaxIndexKeyBytes+64)
	bigBlob := bytes.Repeat([]byte{0xab}, record.MaxIndexKeyBytes+64)

	insErr := execOne(
		`insert docs [{ id = 2, title = $1, raw = $2 }]`,
		record.TextValue(bigText), record.BlobValue([]byte{0x02}),
	)
	if !errors.Is(insErr, record.ErrIndexKeyTooLarge) || !strings.Contains(insErr.Error(), "create text index") {
		t.Fatalf("insert oversized text key = %v, want ErrIndexKeyTooLarge + create text index hint", insErr)
	}

	upErr := execOne(
		`insert docs [{ id = 1, title = "tmp", raw = $2 }] on conflict { id } do update { title = $1 }`,
		record.TextValue(bigText), record.BlobValue([]byte{0x01}),
	)
	if !errors.Is(upErr, record.ErrIndexKeyTooLarge) || !strings.Contains(upErr.Error(), "create text index") {
		t.Fatalf("upsert oversized text key = %v, want ErrIndexKeyTooLarge + create text index hint", upErr)
	}

	updErr := execOne(`from docs | filter id == 1 | update { title = $1 }`, record.TextValue(bigText))
	if !errors.Is(updErr, record.ErrIndexKeyTooLarge) || !strings.Contains(updErr.Error(), "create text index") {
		t.Fatalf("update oversized text key = %v, want ErrIndexKeyTooLarge + create text index hint", updErr)
	}

	blobErr := execOne(`from docs | filter id == 1 | update { raw = $1 }`, record.BlobValue(bigBlob))
	if !errors.Is(blobErr, record.ErrIndexKeyTooLarge) || strings.Contains(blobErr.Error(), "create text index") {
		t.Fatalf("update oversized blob key = %v, want ErrIndexKeyTooLarge without text hint", blobErr)
	}
}
