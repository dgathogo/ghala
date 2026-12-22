package db_test

import (
	"context"
	"testing"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
)

func FuzzEngineExecQuery(f *testing.F) {
	// Build a clean seeded DB snapshot once so iterations start from a fresh MemFS copy.
	seedFS := vfs.NewMemFS()
	seedEng, err := db.Open(f.Context(), "seed.db", db.Options{
		FS:                    seedFS,
		CacheSizeBytes:        2 << 20,
		WorkMemBytes:          256 << 10,
		MaxValueBytes:         16 << 10,
		Durability:            pager.DurabilityProcessCrash,
		DisableAutoCheckpoint: true,
	})
	if err != nil {
		f.Fatalf("seed Open: %v", err)
	}
	if _, err := seedEng.Exec(f.Context(), `
create table items {
  id = int primary_key,
  name = text not_null,
  score = float,
  meta = json,
}
create index idx_items_name on items { name }
create text index fts_items on items { name }
insert items [
  { id = 1, name = "alpha", score = 1.5, meta = "{\"tag\":\"a\",\"n\":1}" },
  { id = 2, name = "beta", score = 2.5, meta = "{\"tag\":\"b\",\"n\":2}" },
  { id = 3, name = "gamma", score = null, meta = "{\"tag\":\"c\",\"n\":3}" },
]
`); err != nil {
		_ = seedEng.Close()
		f.Fatalf("seed setup: %v", err)
	}
	if _, err := seedEng.Checkpoint(f.Context(), pager.CheckpointRestart); err != nil {
		_ = seedEng.Close()
		f.Fatalf("seed Checkpoint: %v", err)
	}
	if err := seedEng.Close(); err != nil {
		f.Fatalf("seed Close: %v", err)
	}

	fh, err := seedFS.Open("seed.db", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		f.Fatalf("seed Open file: %v", err)
	}
	sz, err := fh.Size()
	if err != nil || sz <= 0 {
		_ = fh.Close()
		f.Fatalf("seed Size: sz=%d err=%v", sz, err)
	}
	seedDB := make([]byte, sz)
	if _, err := fh.ReadAt(seedDB, 0); err != nil {
		_ = fh.Close()
		f.Fatalf("seed ReadAt: %v", err)
	}
	if err := fh.Close(); err != nil {
		f.Fatalf("seed Close file: %v", err)
	}

	// Verify the single-file snapshot retains the seeded table and FTS index.
	{
		checkFS := vfs.NewMemFS()
		cf, cerr := checkFS.Open("check.db", vfs.OpenOptions{Create: true, Truncate: true})
		if cerr != nil {
			f.Fatalf("check Open file: %v", cerr)
		}
		if _, cerr := cf.WriteAt(seedDB, 0); cerr != nil {
			_ = cf.Close()
			f.Fatalf("check WriteAt: %v", cerr)
		}
		if cerr := cf.Close(); cerr != nil {
			f.Fatalf("check Close file: %v", cerr)
		}
		ce, cerr := db.Open(f.Context(), "check.db", db.Options{
			FS:                    checkFS,
			ReadOnly:              true,
			DisableAutoCheckpoint: true,
		})
		if cerr != nil {
			f.Fatalf("check db.Open: %v", cerr)
		}
		cr, cerr := ce.Query(f.Context(), `from items | search "alpha" score:score | select { id, score }`)
		if cerr != nil {
			_ = ce.Close()
			f.Fatalf("check FTS query: %v", cerr)
		}
		found := cr.Next()
		if cerr := cr.Close(); cerr != nil {
			_ = ce.Close()
			f.Fatalf("check rows.Close: %v", cerr)
		}
		if cerr := ce.Close(); cerr != nil {
			f.Fatalf("check db.Close: %v", cerr)
		}
		if !found {
			f.Fatal("check snapshot missing seeded items/fts_items row")
		}
	}

	seeds := []string{
		"",
		"from items",
		`from items | filter id >= 2 | sort { -id } | select { id, name } | take 2`,
		`from items | derive { doubled = score * 2, tag = json.get "$.tag" meta } | filter tag != null`,
		`from items | group { name } (aggregate { cnt = count this, total = sum score })`,
		`from items | window rows:..0 (derive { rn = row_number })`,
		`from items | join (from items | select { jid = id, jname = name }) (id == jid)`,
		`let hi = (from items | filter score > 1.0)
from hi | append (from items | filter score == null)`,
		`from items | remove (from items | filter id == 1)`,
		`from items | intersect (from items | filter id <= 2)`,
		`from items | search "alpha" score:score | select { id, score }`,
		`insert items [{ id = 4, name = "delta", score = 4.0, meta = "{}" }] | returning { id, name }`,
		`insert items [{ id = 1, name = "dup", score = 9.0, meta = "{}" }] on conflict id do update { name = excluded.name }`,
		`insert items [{ id = 1, name = "skip", score = 0.0, meta = "{}" }] on conflict id do nothing`,
		`from items | filter id == 2 | update { name = "beta2", score = 3.0 }`,
		`from items | filter id == 3 | delete`,
		`create table extra { id = int primary_key, v = text }
insert extra [{ id = 1, v = "ok" }]
alter table extra add n = int
drop table extra`,
		`begin
insert items [{ id = 10, name = "tx", score = 1.0, meta = "{}" }]
savepoint s1
insert items [{ id = 11, name = "sp", score = 2.0, meta = "{}" }]
rollback to s1
savepoint s2
release savepoint s2
commit`,
		`explain from items | filter id == 1`,
		`explain analyze from items | filter id == 1`,
		`from items | filter (case [ id == 1 => true, true => false ])`,
		`from missing_table | filter ???`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, script string) {
		if len(script) > 1024 {
			script = script[:1024]
		}
		fs := vfs.NewMemFS()
		wf, err := fs.Open("fuzz.db", vfs.OpenOptions{Create: true, Truncate: true})
		if err != nil {
			t.Fatalf("fs.Open: %v", err)
		}
		if _, err := wf.WriteAt(seedDB, 0); err != nil {
			_ = wf.Close()
			t.Fatalf("WriteAt: %v", err)
		}
		if err := wf.Close(); err != nil {
			t.Fatalf("Close seed copy: %v", err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()

		eng, err := db.Open(ctx, "fuzz.db", db.Options{
			FS:                    fs,
			CacheSizeBytes:        2 << 20,
			WorkMemBytes:          256 << 10,
			MaxValueBytes:         16 << 10,
			Durability:            pager.DurabilityProcessCrash,
			DisableAutoCheckpoint: true,
		})
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}

		sess := eng.NewSession()
		rows, _, serr := sess.Execute(ctx, script)
		if serr == nil && rows != nil {
			for range 64 {
				if !rows.Next() {
					break
				}
			}
			if cerr := rows.Close(); cerr != nil {
				_ = sess.Close()
				_ = eng.Close()
				t.Fatalf("rows.Close for script %q: %v", script, cerr)
			}
		}
		if cerr := sess.Close(); cerr != nil {
			_ = eng.Close()
			t.Fatalf("sess.Close for script %q: %v", script, cerr)
		}

		st := eng.Stats()
		if st.Pager.ActiveReaders != 0 {
			_ = eng.Close()
			t.Fatalf("ActiveReaders leak = %d for script %q", st.Pager.ActiveReaders, script)
		}
		if st.Pager.PinnedFrames != 0 {
			_ = eng.Close()
			t.Fatalf("PinnedFrames leak = %d for script %q", st.Pager.PinnedFrames, script)
		}
		if err := eng.Close(); err != nil {
			t.Fatalf("eng.Close: %v", err)
		}
	})
}
