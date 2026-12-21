package vfs_test

import (
	"bytes"
	"embed"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"ghala.dev/internal/vfs"
)

//go:embed vfs_test.go
var embeddedSelfFS embed.FS

type streamOnlyFile struct {
	r      *bytes.Reader
	closed *atomic.Bool
	name   string
	size   int64
}

func (f *streamOnlyFile) Read(p []byte) (int, error) { return f.r.Read(p) }

func (f *streamOnlyFile) Close() error {
	f.closed.Store(true)
	return nil
}

func (f *streamOnlyFile) Stat() (fs.FileInfo, error) {
	return fstest.MapFS{f.name: {Data: make([]byte, f.size)}}.Stat(f.name)
}

type statErrFS struct{ err error }

func (s statErrFS) Open(string) (fs.File, error) { return nil, s.err }
func (s statErrFS) Stat(string) (fs.FileInfo, error) {
	return nil, s.err
}

type trackingStreamFS struct {
	data   []byte
	closed atomic.Bool
}

func (t *trackingStreamFS) Open(name string) (fs.File, error) {
	if name == "." {
		return fstest.MapFS{}.Open(".")
	}
	if name != "stream.bin" {
		return nil, fs.ErrNotExist
	}
	return &streamOnlyFile{
		r:      bytes.NewReader(t.data),
		closed: &t.closed,
		name:   name,
		size:   int64(len(t.data)),
	}, nil
}

type trackingReaderAt struct {
	data   []byte
	closed atomic.Bool
}

func (t *trackingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(t.data)) {
		return 0, io.EOF
	}
	n := copy(p, t.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (t *trackingReaderAt) Close() error {
	t.closed.Store(true)
	return nil
}

func TestFSAdapter_EmbedMapAndDirFS(t *testing.T) {
	// 1. embed.FS real read
	efs := vfs.FromFS(embeddedSelfFS)
	f, err := efs.Open("/vfs_test.go", vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockShared})
	if err != nil {
		t.Fatalf("open embed.FS: %v", err)
	}
	sz, err := f.Size()
	if err != nil || sz == 0 {
		t.Fatalf("size embed.FS: %d, %v", sz, err)
	}
	buf := make([]byte, 16)
	if n, err := f.ReadAt(buf, 0); err != nil || n != 16 || string(buf) != "package vfs_test" {
		t.Fatalf("ReadAt embed.FS: n=%d err=%v buf=%q", n, err, buf)
	}
	_ = f.Close()

	// 2. MapFS + path normalization + error mapping + zero-write guards
	mfs := vfs.FromFS(fstest.MapFS{
		"sub/hello.db": {Data: []byte("hello world")},
	})
	if _, err := mfs.Open("missing.db", vfs.OpenOptions{ReadOnly: true}); !errors.Is(
		err,
		vfs.ErrNotExist,
	) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing mapfs: %v", err)
	}
	if _, err := mfs.Open("", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("empty path: %v", err)
	}
	if _, err := mfs.Open("../sub/hello.db", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("escape path: %v", err)
	}
	for _, bad := range []string{"sub/hello.db/", "sub/hello.db/.", "sub/hello.db/../hello.db"} {
		if _, err := mfs.Open(bad, vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("FSAdapter.Open(%q): got %v, want ErrNotDir", bad, err)
		}
		if _, err := mfs.Stat(bad); !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("FSAdapter.Stat(%q): got %v, want ErrNotDir", bad, err)
		}
	}
	// Option validation must precede ResolveVirtualPath fs.Stat probing.
	if _, err := mfs.Open("missing/../sub/hello.db", vfs.OpenOptions{}); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("FSAdapter.Open(missing/../sub/hello.db, rw): got %v, want ErrReadOnly", err)
	}
	if _, err := mfs.Open("sub/hello.db/../hello.db", vfs.OpenOptions{}); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("FSAdapter.Open(sub/hello.db/../hello.db, rw): got %v, want ErrReadOnly", err)
	}
	if _, err := mfs.Open(
		"missing/../sub/hello.db",
		vfs.OpenOptions{ReadOnly: true, Exclusive: true},
	); !errors.Is(
		err,
		vfs.ErrReadOnly,
	) {
		t.Fatalf("FSAdapter.Open(missing/../sub/hello.db, ro+exclusive): got %v, want ErrReadOnly", err)
	}
	if _, err := mfs.Open(
		"missing/../sub/hello.db",
		vfs.OpenOptions{ReadOnly: true, Lock: vfs.LockMode(99)},
	); !errors.Is(
		err,
		vfs.ErrInvalidOptions,
	) {
		t.Fatalf("FSAdapter.Open(missing/../sub/hello.db, invalid lock): got %v, want ErrInvalidOptions", err)
	}
	// Non-ErrNotExist stat errors during ResolveVirtualPath must be preserved.
	permFS := vfs.FromFS(statErrFS{err: fs.ErrPermission})
	if _, err := permFS.Open("dir/../other", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("FSAdapter.Open(permErr): got %v, want fs.ErrPermission", err)
	}
	if _, err := permFS.Stat("dir/../other"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("FSAdapter.Stat(permErr): got %v, want fs.ErrPermission", err)
	}
	if _, err := mfs.Open("/", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("root dir: %v", err)
	}
	if _, err := mfs.Stat("sub"); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("stat dir: %v", err)
	}
	fi, err := mfs.Stat("/sub/hello.db")
	if err != nil || fi.Size() != 11 || !fi.ReadOnly() {
		t.Fatalf("stat file: fi=%v err=%v", fi, err)
	}
	if _, err := mfs.Open("sub/hello.db", vfs.OpenOptions{}); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("rw open on FSAdapter: %v", err)
	}
	for _, roOpts := range []vfs.OpenOptions{
		{ReadOnly: true, Create: true},
		{ReadOnly: true, Create: true, Exclusive: true},
		{ReadOnly: true, Truncate: true},
		{ReadOnly: true, Lock: vfs.LockExclusive},
	} {
		if _, err := mfs.Open("sub/hello.db", roOpts); !errors.Is(err, vfs.ErrReadOnly) {
			t.Fatalf("FSAdapter.Open(%+v): got %v, want ErrReadOnly", roOpts, err)
		}
	}
	nilFS := vfs.FromFS(nil)
	if _, err := nilFS.Open("a", vfs.OpenOptions{ReadOnly: true}); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("FromFS(nil) Open: %v", err)
	}
	if _, err := nilFS.Stat("a"); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("FromFS(nil) Stat: %v", err)
	}
	for _, err := range []error{
		mfs.Remove("sub/hello.db"),
		mfs.Rename("sub/hello.db", "b"),
		mfs.SyncDir("sub"),
		mfs.MkdirAll("sub2"),
	} {
		if !errors.Is(err, vfs.ErrReadOnly) {
			t.Fatalf("mutating FSAdapter op returned %v, want ErrReadOnly", err)
		}
	}

	// 3. Non-ReaderAt fallback closes fs.File immediately and still serves ReadAt.
	sfs := &trackingStreamFS{data: []byte("streamed-bytes")}
	adapter := vfs.FromFS(sfs)
	sf, err := adapter.Open("stream.bin", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open stream fs: %v", err)
	}
	if !sfs.closed.Load() {
		t.Fatalf("expected non-ReaderAt fs.File to be closed after buffering")
	}
	out := make([]byte, 8)
	if n, err := sf.ReadAt(out, 9); !errors.Is(err, io.EOF) || n != 5 || string(out[:5]) != "bytes" {
		t.Fatalf("ReadAt fallback: n=%d err=%v out=%q", n, err, out[:n])
	}
	_ = sf.Close()

	// 4. os.DirFS closes underlying *os.File on Close().
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "disk.db"), []byte("123456"), 0o600); err != nil {
		t.Fatalf("write tmp: %v", err)
	}
	dfs := vfs.FromFS(os.DirFS(tmp))
	df, err := dfs.Open("disk.db", vfs.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open DirFS: %v", err)
	}
	if err := df.Close(); err != nil {
		t.Fatalf("close DirFS: %v", err)
	}
	if _, err := df.ReadAt(out, 0); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("ReadAt after close: %v", err)
	}
}

func TestReaderAtFile_Contract(t *testing.T) {
	if _, err := vfs.NewReaderAtFile(nil, 0); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("nil ReaderAt: %v", err)
	}
	tr := &trackingReaderAt{data: []byte("abcdef")}
	if _, err := vfs.NewReaderAtFile(tr, -1); !errors.Is(err, vfs.ErrInvalidSize) {
		t.Fatalf("negative size: %v", err)
	}

	f, err := vfs.NewReaderAtFile(tr, int64(len(tr.data)))
	if err != nil {
		t.Fatalf("NewReaderAtFile: %v", err)
	}
	if !f.ReadOnly() {
		t.Fatalf("expected ReadOnly() == true")
	}
	if _, err := f.WriteAt([]byte("x"), 0); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("WriteAt: %v", err)
	}
	if err := f.Lock(vfs.LockExclusive); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("LockExclusive: %v", err)
	}
	if err := f.Lock(vfs.LockShared); err != nil {
		t.Fatalf("LockShared: %v", err)
	}
	if err := f.Lock(vfs.LockShared); err != nil {
		t.Fatalf("idempotent LockShared: %v", err)
	}
	if err := f.Lock(vfs.LockNone); err != nil {
		t.Fatalf("LockNone: %v", err)
	}
	if err := f.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := f.Lock(vfs.LockMode(99)); !errors.Is(err, vfs.ErrInvalidOptions) {
		t.Fatalf("invalid LockMode: %v", err)
	}
	if err := f.Truncate(0); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("Truncate: %v", err)
	}
	if err := f.Sync(vfs.SyncOS); !errors.Is(err, vfs.ErrReadOnly) {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := f.ReadAt(make([]byte, 2), -1); !errors.Is(err, vfs.ErrInvalidOffset) {
		t.Fatalf("ReadAt negative off: %v", err)
	}
	if n, err := f.ReadAt(nil, 99); err != nil || n != 0 {
		t.Fatalf("ReadAt zero-len past EOF: n=%d err=%v", n, err)
	}
	if n, err := f.ReadAt(make([]byte, 4), 4); !errors.Is(err, io.EOF) || n != 2 {
		t.Fatalf("ReadAt partial EOF: n=%d err=%v", n, err)
	}
	if n, err := f.ReadAt(make([]byte, 2), 6); !errors.Is(err, io.EOF) || n != 0 {
		t.Fatalf("ReadAt at EOF: n=%d err=%v", n, err)
	}
	buf := make([]byte, 4)
	if n, err := f.ReadAt(buf, 2); err != nil || n != 4 || string(buf) != "cdef" {
		t.Fatalf("ReadAt: n=%d err=%v buf=%q", n, err, buf)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
	if tr.closed.Load() {
		t.Fatalf("NewReaderAtFile.Close must NOT close caller's io.ReaderAt")
	}

	// Closed-handle guards on ReaderAtFile.
	if _, err := f.ReadAt(buf, 0); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed ReadAt: %v", err)
	}
	if _, err := f.WriteAt([]byte("x"), 0); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed WriteAt: %v", err)
	}
	if _, err := f.Size(); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Size: %v", err)
	}
	if err := f.Truncate(0); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Truncate: %v", err)
	}
	if err := f.Sync(vfs.SyncOS); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Sync: %v", err)
	}
	if err := f.Lock(vfs.LockShared); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Lock: %v", err)
	}
	if err := f.Unlock(); !errors.Is(err, vfs.ErrClosed) {
		t.Fatalf("closed Unlock: %v", err)
	}
}

func TestReaderAtFile_ConcurrencyRace(t *testing.T) {
	data := bytes.Repeat([]byte("ghala"), 64)
	rf, err := vfs.NewReaderAtFile(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("NewReaderAtFile: %v", err)
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]byte, 16)
			for i := range 25 {
				off := int64((id*25 + i) % (len(data) - 16))
				_, _ = rf.ReadAt(buf, off)
				_, _ = rf.Size()
				_ = rf.Lock(vfs.LockShared)
				_ = rf.Unlock()
			}
		}(g)
	}
	wg.Wait()
	if err := rf.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
