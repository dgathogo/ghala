package vfs_test

import (
	"bytes"
	"errors"
	"io"
	"path"
	"runtime"
	"sync"
	"testing"

	"ghala.dev/internal/vfs"
)

// runWritableFSContractSuite exercises the full normative vfs.FS + vfs.File
// contract on any writable FS implementation.
func runWritableFSContractSuite(t *testing.T, newFS func(t *testing.T) (fs vfs.FS, base string)) {
	t.Helper()

	join := func(base, rel string) string {
		if base == "" || base == "." {
			return rel
		}
		return path.Join(base, rel)
	}

	t.Run("empty_path_rejected", func(t *testing.T) {
		fs, _ := newFS(t)
		if _, err := fs.Open("", vfs.OpenOptions{Create: true}); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("Open empty: got %v, want ErrInvalidOptions", err)
		}
		if _, err := fs.Stat(""); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("Stat empty: got %v, want ErrInvalidOptions", err)
		}
		if err := fs.Remove(""); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("Remove empty: got %v, want ErrInvalidOptions", err)
		}
		if err := fs.Rename("", "a"); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("Rename empty src: got %v, want ErrInvalidOptions", err)
		}
		if err := fs.Rename("a", ""); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("Rename empty dst: got %v, want ErrInvalidOptions", err)
		}
		if err := fs.SyncDir(""); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("SyncDir empty: got %v, want ErrInvalidOptions", err)
		}
		if err := fs.MkdirAll(""); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("MkdirAll empty: got %v, want ErrInvalidOptions", err)
		}
	})

	t.Run("open_options_validation", func(t *testing.T) {
		fs, base := newFS(t)
		p := join(base, "opts.db")

		cases := []struct {
			name string
			path string
			opts vfs.OpenOptions
			want error
		}{
			{"ro_create", p, vfs.OpenOptions{ReadOnly: true, Create: true}, vfs.ErrReadOnly},
			{"ro_excl", p, vfs.OpenOptions{ReadOnly: true, Create: true, Exclusive: true}, vfs.ErrReadOnly},
			{"ro_trunc", p, vfs.OpenOptions{ReadOnly: true, Truncate: true}, vfs.ErrReadOnly},
			{"ro_lock_ex", p, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockExclusive}, vfs.ErrReadOnly},
			{"excl_no_create", p, vfs.OpenOptions{Exclusive: true}, vfs.ErrInvalidOptions},
			{"bad_lock_mode", p, vfs.OpenOptions{Create: true, Lock: vfs.LockMode(99)}, vfs.ErrInvalidOptions},
			{"trunc_missing", p, vfs.OpenOptions{Truncate: true}, vfs.ErrNotExist},
			{"missing_parent", join(base, "nope/child.db"), vfs.OpenOptions{Create: true}, vfs.ErrNotExist},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f, err := fs.Open(tc.path, tc.opts)
				if f != nil {
					_ = f.Close()
				}
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			})
		}

		// Exclusive create succeeds once, fails second time with ErrExist.
		f, err := fs.Open(p, vfs.OpenOptions{Create: true, Exclusive: true})
		if err != nil {
			t.Fatalf("first exclusive create: %v", err)
		}
		_ = f.Close()
		if _, err := fs.Open(p, vfs.OpenOptions{Create: true, Exclusive: true}); !errors.Is(err, vfs.ErrExist) {
			t.Fatalf("second exclusive create: got %v, want ErrExist", err)
		}
	})

	t.Run("read_write_truncate_eof_and_gaps", func(t *testing.T) {
		fs, base := newFS(t)
		p := join(base, "rw.db")
		f, err := fs.Open(p, vfs.OpenOptions{Create: true})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer func() { _ = f.Close() }()

		if _, err := f.ReadAt(make([]byte, 4), -1); !errors.Is(err, vfs.ErrInvalidOffset) {
			t.Fatalf("ReadAt negative off: %v", err)
		}
		if _, err := f.WriteAt([]byte("x"), -1); !errors.Is(err, vfs.ErrInvalidOffset) {
			t.Fatalf("WriteAt negative off: %v", err)
		}
		if err := f.Truncate(-1); !errors.Is(err, vfs.ErrInvalidSize) {
			t.Fatalf("Truncate negative: %v", err)
		}
		if err := f.Sync(vfs.SyncMode(99)); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("Sync invalid mode: %v", err)
		}

		// Empty WriteAt past EOF must NOT extend file.
		if n, err := f.WriteAt(nil, 100); err != nil || n != 0 {
			t.Fatalf("empty WriteAt: n=%d err=%v", n, err)
		}
		if sz, err := f.Size(); err != nil || sz != 0 {
			t.Fatalf("size after empty WriteAt: sz=%d err=%v", sz, err)
		}
		// Empty ReadAt past EOF returns 0, nil.
		if n, err := f.ReadAt([]byte{}, 100); err != nil || n != 0 {
			t.Fatalf("empty ReadAt: n=%d err=%v", n, err)
		}

		// Sparse write past EOF zero-fills gap.
		if n, err := f.WriteAt([]byte("hello"), 4); err != nil || n != 5 {
			t.Fatalf("WriteAt sparse: n=%d err=%v", n, err)
		}
		buf := make([]byte, 12)
		n, err := f.ReadAt(buf, 0)
		if !errors.Is(err, io.EOF) || n != 9 {
			t.Fatalf("ReadAt partial EOF: n=%d err=%v", n, err)
		}
		if !bytes.Equal(buf[:n], []byte{0, 0, 0, 0, 'h', 'e', 'l', 'l', 'o'}) {
			t.Fatalf("unexpected bytes: %q", buf[:n])
		}
		if n, err := f.ReadAt(buf[:2], 9); !errors.Is(err, io.EOF) || n != 0 {
			t.Fatalf("ReadAt at EOF: n=%d err=%v", n, err)
		}

		// Truncate shrink and grow.
		if err := f.Truncate(6); err != nil {
			t.Fatalf("Truncate shrink: %v", err)
		}
		if sz, err := f.Size(); err != nil || sz != 6 {
			t.Fatalf("size after shrink: %d, %v", sz, err)
		}
		if err := f.Truncate(10); err != nil {
			t.Fatalf("Truncate grow: %v", err)
		}
		got := make([]byte, 10)
		if n, err := f.ReadAt(got, 0); err != nil || n != 10 {
			t.Fatalf("ReadAt after grow: n=%d err=%v", n, err)
		}
		want := []byte{0, 0, 0, 0, 'h', 'e', 0, 0, 0, 0}
		if !bytes.Equal(got, want) {
			t.Fatalf("after grow: got %v, want %v", got, want)
		}
		if err := f.Sync(vfs.SyncOS); err != nil {
			t.Fatalf("SyncOS: %v", err)
		}
		if err := f.Sync(vfs.SyncFull); err != nil {
			t.Fatalf("SyncFull: %v", err)
		}
	})

	t.Run("readonly_and_closed_guards", func(t *testing.T) {
		fs, base := newFS(t)
		p := join(base, "ro.db")
		w, err := fs.Open(p, vfs.OpenOptions{Create: true})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		_, _ = w.WriteAt([]byte("abc"), 0)
		_ = w.Close()

		ro, err := fs.Open(p, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
		if err != nil {
			t.Fatalf("open ro: %v", err)
		}
		if !ro.ReadOnly() {
			t.Fatalf("expected ReadOnly() == true")
		}
		if _, err := ro.WriteAt([]byte("z"), 0); !errors.Is(err, vfs.ErrReadOnly) {
			t.Fatalf("ro WriteAt: %v", err)
		}
		if err := ro.Truncate(0); !errors.Is(err, vfs.ErrReadOnly) {
			t.Fatalf("ro Truncate: %v", err)
		}
		if err := ro.Sync(vfs.SyncOS); !errors.Is(err, vfs.ErrReadOnly) {
			t.Fatalf("ro Sync: %v", err)
		}
		if err := ro.Lock(vfs.LockExclusive); !errors.Is(err, vfs.ErrReadOnly) {
			t.Fatalf("ro LockExclusive: %v", err)
		}
		if err := ro.Close(); err != nil {
			t.Fatalf("ro Close: %v", err)
		}
		// Idempotent close.
		if err := ro.Close(); err != nil {
			t.Fatalf("ro second Close: %v", err)
		}
		// Closed checks.
		if _, err := ro.ReadAt(make([]byte, 1), 0); !errors.Is(err, vfs.ErrClosed) {
			t.Fatalf("closed ReadAt: %v", err)
		}
		if _, err := ro.WriteAt([]byte("x"), 0); !errors.Is(err, vfs.ErrClosed) {
			t.Fatalf("closed WriteAt: %v", err)
		}
		if _, err := ro.Size(); !errors.Is(err, vfs.ErrClosed) {
			t.Fatalf("closed Size: %v", err)
		}
		if err := ro.Truncate(0); !errors.Is(err, vfs.ErrClosed) {
			t.Fatalf("closed Truncate: %v", err)
		}
		if err := ro.Sync(vfs.SyncOS); !errors.Is(err, vfs.ErrClosed) {
			t.Fatalf("closed Sync: %v", err)
		}
		if err := ro.Lock(vfs.LockShared); !errors.Is(err, vfs.ErrClosed) {
			t.Fatalf("closed Lock: %v", err)
		}
		if err := ro.Unlock(); !errors.Is(err, vfs.ErrClosed) {
			t.Fatalf("closed Unlock: %v", err)
		}
	})

	t.Run("locking_and_lock_before_truncate", func(t *testing.T) {
		fs, base := newFS(t)
		p := join(base, "lock.db")

		h1, err := fs.Open(p, vfs.OpenOptions{Create: true, Lock: vfs.LockExclusive})
		if err != nil {
			t.Fatalf("open h1: %v", err)
		}
		if _, err := h1.WriteAt([]byte("keep-me"), 0); err != nil {
			t.Fatalf("write h1: %v", err)
		}
		// Idempotent re-lock of same mode.
		if err := h1.Lock(vfs.LockExclusive); err != nil {
			t.Fatalf("idempotent LockExclusive: %v", err)
		}
		// Single-step lock change must fail with ErrNotSupported and preserve lock.
		if err := h1.Lock(vfs.LockShared); !errors.Is(err, vfs.ErrNotSupported) {
			t.Fatalf("upgrade/downgrade without unlock: %v", err)
		}
		if err := h1.Lock(vfs.LockMode(99)); !errors.Is(err, vfs.ErrInvalidOptions) {
			t.Fatalf("invalid LockMode on File.Lock: %v", err)
		}

		// Lock-before-truncate: opening with Truncate+LockExclusive while h1 holds
		// LockExclusive MUST fail with ErrLocked and MUST NOT wipe h1's data.
		if _, err := fs.Open(p, vfs.OpenOptions{
			Truncate: true,
			Lock:     vfs.LockExclusive,
		}); !errors.Is(err, vfs.ErrLocked) {
			t.Fatalf("contended Truncate+Lock: got %v, want ErrLocked", err)
		}
		if _, err := fs.Open(p, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared}); !errors.Is(err, vfs.ErrLocked) {
			t.Fatalf("contended LockShared: got %v, want ErrLocked", err)
		}
		buf := make([]byte, 7)
		if n, err := h1.ReadAt(buf, 0); err != nil || n != 7 || string(buf) != "keep-me" {
			t.Fatalf("file modified despite lock failure: n=%d err=%v data=%q", n, err, buf)
		}

		// Unlock via Lock(LockNone), then two shared locks succeed concurrently.
		if err := h1.Lock(vfs.LockNone); err != nil {
			t.Fatalf("Lock(LockNone): %v", err)
		}
		if err := h1.Unlock(); err != nil {
			t.Fatalf("idempotent Unlock: %v", err)
		}
		s1, err := fs.Open(p, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
		if err != nil {
			t.Fatalf("open s1: %v", err)
		}
		s2, err := fs.Open(p, vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
		if err != nil {
			t.Fatalf("open s2: %v", err)
		}
		if err := h1.Lock(vfs.LockExclusive); !errors.Is(err, vfs.ErrLocked) {
			t.Fatalf("exclusive while shared held: %v", err)
		}
		_ = s1.Close()
		_ = s2.Close()

		// Now exclusive succeeds, and Close releases it.
		if err := h1.Lock(vfs.LockExclusive); err != nil {
			t.Fatalf("exclusive after shared closed: %v", err)
		}
		_ = h1.Close()
		h2, err := fs.Open(p, vfs.OpenOptions{Truncate: true, Lock: vfs.LockExclusive})
		if err != nil {
			t.Fatalf("open after Close: %v", err)
		}
		if sz, err := h2.Size(); err != nil || sz != 0 {
			t.Fatalf("size after uncontended Truncate: %d, %v", sz, err)
		}
		_ = h2.Close()
	})

	t.Run("dirs_stat_remove_rename_syncdir", func(t *testing.T) {
		fs, base := newFS(t)
		sub := join(base, "sub/nested")
		if err := fs.MkdirAll(sub); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := fs.SyncDir(sub); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}

		a := join(sub, "a.db")
		b := join(sub, "b.db")
		fa, err := fs.Open(a, vfs.OpenOptions{Create: true})
		if err != nil {
			t.Fatalf("create a: %v", err)
		}
		_, _ = fa.WriteAt([]byte("alpha"), 0)
		_ = fa.Close()

		// Regular file cannot be used as ancestor dir or SyncDir target.
		if _, err := fs.Open(join(a, "child"), vfs.OpenOptions{Create: true}); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Open under regular file: %v", err)
		}
		if _, err := fs.Stat(join(a, "child")); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Stat under regular file: %v", err)
		}
		if err := fs.Remove(join(a, "child")); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Remove under regular file: %v", err)
		}
		if err := fs.Rename(join(a, "child"), b); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Rename file-as-ancestor src: %v", err)
		}
		if err := fs.MkdirAll(join(a, "dir")); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("MkdirAll under regular file: %v", err)
		}
		if err := fs.SyncDir(a); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("SyncDir on regular file: %v", err)
		}
		if err := fs.SyncDir(join(a, "child")); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("SyncDir under regular file: %v", err)
		}
		if err := fs.SyncDir(join(base, "missing-dir")); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("SyncDir missing: %v", err)
		}

		// Directory errors on Open/Stat/Remove/Rename.
		if _, err := fs.Open(sub, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrIsDir) {
			t.Fatalf("Open dir RO: %v", err)
		}
		if _, err := fs.Open(sub, vfs.OpenOptions{}); !errors.Is(err, vfs.ErrIsDir) {
			t.Fatalf("Open dir RW: %v", err)
		}
		if _, err := fs.Stat(sub); !errors.Is(err, vfs.ErrIsDir) {
			t.Fatalf("Stat dir: %v", err)
		}
		if err := fs.Remove(sub); !errors.Is(err, vfs.ErrIsDir) {
			t.Fatalf("Remove dir: %v", err)
		}
		if err := fs.Rename(sub, b); !errors.Is(err, vfs.ErrIsDir) {
			t.Fatalf("Rename dir src: %v", err)
		}
		if err := fs.Rename(a, sub); !errors.Is(err, vfs.ErrIsDir) {
			t.Fatalf("Rename dir dst: %v", err)
		}
		if err := fs.Rename(a, join(base, "no_parent/b.db")); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("Rename missing dst parent: %v", err)
		}
		if err := fs.Rename(a, join(a, "child.db")); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Rename file-as-ancestor dst: %v", err)
		}

		// Self-rename on existing file is no-op; missing is ErrNotExist.
		if err := fs.Rename(a, a); err != nil {
			t.Fatalf("self Rename: %v", err)
		}
		if err := fs.Rename(join(sub, "missing"), join(sub, "missing")); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("self Rename missing: %v", err)
		}

		// Overwrite rename & stat.
		fb, err := fs.Open(b, vfs.OpenOptions{Create: true})
		if err != nil {
			t.Fatalf("create b: %v", err)
		}
		_, _ = fb.WriteAt([]byte("old"), 0)
		_ = fb.Close()

		if err := fs.Rename(a, b); err != nil {
			t.Fatalf("Rename overwrite: %v", err)
		}
		if _, err := fs.Stat(a); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("Stat old after Rename: %v", err)
		}
		fi, err := fs.Stat(b)
		if err != nil || fi.Size() != 5 || fi.ReadOnly() {
			t.Fatalf("Stat b: fi=%v err=%v", fi, err)
		}
		if err := fs.Remove(b); err != nil {
			t.Fatalf("Remove b: %v", err)
		}
		if err := fs.Remove(b); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("Remove missing b: %v", err)
		}

		// Remove on an open file keeps the open handle readable and writable until Close.
		// Standard Windows os.Open omits FILE_SHARE_DELETE, so unlinking an open OSFS file fails there.
		_, isOSFS := fs.(*vfs.OSFS)
		if runtime.GOOS != "windows" || !isOSFS {
			openPath := join(sub, "unlinked.db")
			uf, err := fs.Open(openPath, vfs.OpenOptions{Create: true})
			if err != nil {
				t.Fatalf("create unlinked: %v", err)
			}
			if _, err := uf.WriteAt([]byte("alive"), 0); err != nil {
				t.Fatalf("write unlinked: %v", err)
			}
			if err := fs.Remove(openPath); err != nil {
				t.Fatalf("remove open file: %v", err)
			}
			if _, err := fs.Stat(openPath); !errors.Is(err, vfs.ErrNotExist) {
				t.Fatalf("stat after remove: %v", err)
			}
			if _, err := uf.WriteAt([]byte("!"), 5); err != nil {
				t.Fatalf("write unlinked handle after remove: %v", err)
			}
			ubuf := make([]byte, 6)
			if n, err := uf.ReadAt(ubuf, 0); err != nil || n != 6 || string(ubuf) != "alive!" {
				t.Fatalf("read unlinked handle: n=%d err=%v got=%q", n, err, ubuf)
			}
			_ = uf.Close()
		}
	})

	t.Run("concurrent_io_race", func(t *testing.T) {
		fs, base := newFS(t)
		p := join(base, "race.db")
		f, err := fs.Open(p, vfs.OpenOptions{Create: true})
		if err != nil {
			t.Fatalf("open: %v", err)
		}

		var wg sync.WaitGroup
		for g := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				payload := bytes.Repeat([]byte{byte('A' + id)}, 64)
				buf := make([]byte, 64)
				for i := range 25 {
					off := int64((id*25 + i) * 64)
					if _, err := f.WriteAt(payload, off); err != nil {
						t.Errorf("WriteAt: %v", err)
						return
					}
					_, _ = f.ReadAt(buf, off)
					_, _ = f.Size()
				}
				_ = f.Sync(vfs.SyncOS)
			}(g)
		}
		wg.Wait()
		if err := f.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("trailing_slash_and_file_ancestor_dotdot", func(t *testing.T) {
		fs, base := newFS(t)
		sub := join(base, "pathsem")
		if err := fs.MkdirAll(sub); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		a := join(sub, "a.db")
		b := join(sub, "b.db")
		c := join(sub, "c.db")
		for name, payload := range map[string]string{a: "alpha", b: "bravo"} {
			f, err := fs.Open(name, vfs.OpenOptions{Create: true})
			if err != nil {
				t.Fatalf("create %s: %v", name, err)
			}
			if _, err := f.WriteAt([]byte(payload), 0); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
			if err := f.Close(); err != nil {
				t.Fatalf("close %s: %v", name, err)
			}
		}

		for _, bad := range []string{a + "/", a + "/."} {
			if _, err := fs.Open(bad, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrNotDir) {
				t.Fatalf("Open(%q): got %v, want ErrNotDir", bad, err)
			}
			if _, err := fs.Stat(bad); !errors.Is(err, vfs.ErrNotDir) {
				t.Fatalf("Stat(%q): got %v, want ErrNotDir", bad, err)
			}
			if err := fs.Remove(bad); !errors.Is(err, vfs.ErrNotDir) {
				t.Fatalf("Remove(%q): got %v, want ErrNotDir", bad, err)
			}
			if err := fs.Rename(bad, c); !errors.Is(err, vfs.ErrNotDir) {
				t.Fatalf("Rename(%q, %q): got %v, want ErrNotDir", bad, c, err)
			}
			if err := fs.Rename(bad, a); !errors.Is(err, vfs.ErrNotDir) {
				t.Fatalf("Rename(%q, %q): got %v, want ErrNotDir", bad, a, err)
			}
		}
		if err := fs.Rename(a, b+"/"); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Rename(%q, %q): got %v, want ErrNotDir", a, b+"/", err)
		}
		if err := fs.Rename(a, a+"/"); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Rename(%q, %q): got %v, want ErrNotDir", a, a+"/", err)
		}
		if err := fs.Rename(a, join(sub, "missing")+"/"); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("Rename(%q, missing/): got %v, want ErrNotExist", a, err)
		}
		noparentMissing := join(join(sub, "noparent"), "missing") + "/"
		if err := fs.Rename(a, noparentMissing); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("Rename(%q, noparent/missing/): got %v, want ErrNotExist", a, err)
		}
		if _, err := fs.Open(noparentMissing, vfs.OpenOptions{Create: true}); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("Open(noparent/missing/, Create): got %v, want ErrNotExist", err)
		}
		if _, err := fs.Open(a+"/", vfs.OpenOptions{Create: true}); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Open(a.db/, Create): got %v, want ErrNotDir", err)
		}

		// SyncDir / MkdirAll through file ancestors.
		if err := fs.SyncDir(a + "/"); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("SyncDir(%q): got %v, want ErrNotDir", a+"/", err)
		}
		if err := fs.MkdirAll(a + "/../dir"); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("MkdirAll(%q): got %v, want ErrNotDir", a+"/../dir", err)
		}

		dotdot := a + "/../b.db"
		if _, err := fs.Open(dotdot, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Open(%q): got %v, want ErrNotDir", dotdot, err)
		}
		if _, err := fs.Stat(dotdot); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Stat(%q): got %v, want ErrNotDir", dotdot, err)
		}
		if err := fs.Remove(dotdot); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Remove(%q): got %v, want ErrNotDir", dotdot, err)
		}
		if err := fs.Rename(dotdot, c); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Rename(%q, %q): got %v, want ErrNotDir", dotdot, c, err)
		}
		// Non-existent intermediate ".." must return ErrNotExist (not collapse away).
		missingDotdot := join(sub, "missing") + "/../b.db"
		if _, err := fs.Open(missingDotdot, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("Open(%q): got %v, want ErrNotExist", missingDotdot, err)
		}

		// Verify a.db and b.db remain intact.
		for name, want := range map[string]string{a: "alpha", b: "bravo"} {
			f, err := fs.Open(name, vfs.OpenOptions{ReadOnly: true})
			if err != nil {
				t.Fatalf("reopen %s: %v", name, err)
			}
			buf := make([]byte, len(want))
			if n, err := f.ReadAt(buf, 0); err != nil || n != len(want) || string(buf) != want {
				t.Fatalf("verify %s: n=%d err=%v got=%q want=%q", name, n, err, buf, want)
			}
			_ = f.Close()
		}
	})
}

func TestResolveVirtualPath(t *testing.T) {
	lookup := func(p string) (bool, bool) {
		switch p {
		case "dir", "dir/sub":
			return true, true
		case "file.db", "dir/f.db":
			return true, false
		default:
			return false, false
		}
	}
	cases := []struct {
		in      string
		lk      func(string) (bool, bool)
		want    string
		wantDir bool
		wantErr error
	}{
		{"", lookup, "", false, vfs.ErrInvalidOptions},
		{".", lookup, ".", true, nil},
		{"./", lookup, ".", true, nil},
		{"/", lookup, ".", true, nil},
		{"..", lookup, "", false, vfs.ErrInvalidOptions},
		{"dir/../..", lookup, "", false, vfs.ErrInvalidOptions},
		{"dir/..", lookup, ".", false, nil},
		{"dir/../", lookup, ".", true, nil},
		{"dir/sub/../f.db", lookup, "dir/f.db", false, nil},
		{"dir/./", lookup, "dir", true, nil},
		{"missing/../file.db", lookup, "", false, vfs.ErrNotExist},
		{"file.db/../dir", lookup, "", false, vfs.ErrNotDir},
		{"file.db/child", lookup, "", false, vfs.ErrNotDir},
		{"dir/sub/../f.db", nil, "dir/f.db", false, nil},
	}
	for _, tc := range cases {
		got, mustDir, err := vfs.ResolveVirtualPath(tc.in, tc.lk)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ResolveVirtualPath(%q): err=%v, want %v", tc.in, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != tc.want || mustDir != tc.wantDir {
			t.Fatalf(
				"ResolveVirtualPath(%q): got (%q, %v, %v), want (%q, %v, nil)",
				tc.in,
				got,
				mustDir,
				err,
				tc.want,
				tc.wantDir,
			)
		}
	}
}
