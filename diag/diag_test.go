package diag_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ghala.dev"
	"ghala.dev/diag"
)

func openDiagTestDB(t *testing.T) (*ghala.DB, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "diag.ghala")
	d, err := ghala.Open(
		dbPath,
		ghala.WithTrackReaderStacks(true),
		ghala.WithSlowQueryLog(0, 16),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	ctx := t.Context()
	if _, err := d.Exec(ctx, `
		create table notes { id = int primary_key, body = text not_null };
		insert notes [{ id = 1, body = "secret-row-payload" }, { id = 2, body = "another-secret" }];
	`); err != nil {
		t.Fatalf("seed Exec: %v", err)
	}
	return d, dir
}

func newUnixHTTPClient(sockPath string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func TestHandler_AllRoutesAndGuards(t *testing.T) {
	ctx := t.Context()

	t.Run("nil_db_returns_503", func(t *testing.T) {
		h := diag.NewHandler(nil)
		routes := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/stats", ""},
			{http.MethodGet, "/telemetry", ""},
			{http.MethodGet, "/readers", ""},
			{http.MethodGet, "/slow-queries", ""},
			{http.MethodGet, "/storage", ""},
			{http.MethodPost, "/explain", `{"query":"from notes"}`},
		}
		for _, rt := range routes {
			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s %s with nil db status=%d want 503 (%s)", rt.method, rt.path, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "database is nil") {
				t.Fatalf("expected nil db JSON error, got %s", rec.Body.String())
			}
		}
	})

	d, _ := openDiagTestDB(t)
	rtx, err := d.BeginRead(ctx)
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	// Run a query containing a literal so slow-queries buffer captures a redacted query.
	var body string
	err = rtx.QueryRow(
		ctx,
		`from notes | filter body == "secret-row-payload" | select { body }`,
	).Scan(&body)
	if err != nil {
		t.Fatalf("QueryRow: %v", err)
	}

	h := diag.NewHandler(d)

	// GET /stats
	{
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stats", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /stats status=%d body=%s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("unexpected Content-Type: %q", ct)
		}
		var out struct {
			Pager struct {
				ActiveReaders int64 `json:"active_readers"`
			} `json:"pager"`
			Telemetry []struct {
				Name  string `json:"name"`
				Value int64  `json:"value"`
				Kind  string `json:"kind"`
			} `json:"telemetry"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal /stats: %v", err)
		}
		if out.Pager.ActiveReaders < 1 || len(out.Telemetry) == 0 {
			t.Fatalf("unexpected /stats payload: %+v", out)
		}
	}

	// GET /telemetry
	{
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/telemetry", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /telemetry status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"telemetry":[`) {
			t.Fatalf("expected non-null telemetry array: %s", rec.Body.String())
		}
	}

	// GET /readers
	{
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readers", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /readers status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Readers []struct {
				ReaderID uint64 `json:"reader_id"`
				Stack    string `json:"stack"`
			} `json:"readers"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal /readers: %v", err)
		}
		if len(out.Readers) == 0 || out.Readers[0].Stack == "" {
			t.Fatalf("expected active reader with captured stack, got %+v", out.Readers)
		}
	}

	// GET /slow-queries (must redact inline literal!)
	{
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slow-queries", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /slow-queries status=%d body=%s", rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		if strings.Contains(raw, "secret-row-payload") {
			t.Fatalf("inline literal leaked in /slow-queries:\n%s", raw)
		}
		if !strings.Contains(raw, `"slow_queries":[`) {
			t.Fatalf("expected slow_queries array: %s", raw)
		}
	}

	// GET /storage & ?include_toast=false & invalid query param
	{
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/storage?include_toast=false", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /storage status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"notes"`) {
			t.Fatalf("expected notes table in /storage: %s", rec.Body.String())
		}

		badRec := httptest.NewRecorder()
		h.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/storage?include_toast=notabool", nil))
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("invalid include_toast status=%d want 400", badRec.Code)
		}
	}

	// POST /explain (success, DML rejected, unknown member, analyze disabled)
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(
			http.MethodPost,
			"/explain",
			strings.NewReader(`{"query":"from notes","analyze":true}`),
		)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /explain status=%d body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "secret-row-payload") {
			t.Fatalf("/explain leaked table row data: %s", rec.Body.String())
		}
		var rep ghala.ExplainReport
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal /explain: %v", err)
		}
		if !rep.Analyze || rep.Text == "" {
			t.Fatalf("unexpected ExplainReport: %+v", rep)
		}

		// DML is rejected.
		dmlRec := httptest.NewRecorder()
		dmlReq := httptest.NewRequest(
			http.MethodPost,
			"/explain",
			strings.NewReader(`{"query":"insert notes [{ id = 9, body = \"x\" }]"}`),
		)
		h.ServeHTTP(dmlRec, dmlReq)
		if dmlRec.Code != http.StatusBadRequest {
			t.Fatalf("DML POST /explain status=%d want 400 (%s)", dmlRec.Code, dmlRec.Body.String())
		}

		// Unknown member rejected
		unkRec := httptest.NewRecorder()
		unkReq := httptest.NewRequest(
			http.MethodPost,
			"/explain",
			strings.NewReader(`{"query":"from notes","extra":1}`),
		)
		h.ServeHTTP(unkRec, unkReq)
		if unkRec.Code != http.StatusBadRequest {
			t.Fatalf("unknown field status=%d want 400", unkRec.Code)
		}

		// Method not allowed
		getExp := httptest.NewRecorder()
		h.ServeHTTP(getExp, httptest.NewRequest(http.MethodGet, "/explain", nil))
		if getExp.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET /explain status=%d want 405", getExp.Code)
		}

		// Default handler allows inline `explain analyze` even when request analyze is omitted/false.
		inlineRec := httptest.NewRecorder()
		inlineReq := httptest.NewRequest(
			http.MethodPost,
			"/explain",
			strings.NewReader(`{"query":"explain analyze from notes"}`),
		)
		h.ServeHTTP(inlineRec, inlineReq)
		if inlineRec.Code != http.StatusOK {
			t.Fatalf("default inline explain analyze status=%d want 200 (%s)", inlineRec.Code, inlineRec.Body.String())
		}
		var inlineRep struct {
			Analyze bool `json:"analyze"`
		}
		if err := json.Unmarshal(inlineRec.Body.Bytes(), &inlineRep); err != nil || !inlineRep.Analyze {
			t.Fatalf("default inline explain analyze report = (%+v, %v), want analyze=true", inlineRep, err)
		}

		// AllowExplainAnalyze(false) rejects analyze:true with 403
		hNoAnalyze := diag.NewHandler(d, diag.WithAllowExplainAnalyze(false))
		forbRec := httptest.NewRecorder()
		forbReq := httptest.NewRequest(
			http.MethodPost,
			"/explain",
			strings.NewReader(`{"query":"from notes","analyze":true}`),
		)
		hNoAnalyze.ServeHTTP(forbRec, forbReq)
		if forbRec.Code != http.StatusForbidden {
			t.Fatalf("analyze disabled status=%d want 403", forbRec.Code)
		}

		// Inline PRQL `explain analyze` (with or without comments) must also return 403 when analyze is disabled.
		for _, body := range []string{
			`{"query":"explain analyze from notes","analyze":false}`,
			`{"query":"# header comment\nexplain analyze from notes"}`,
		} {
			bypassRec := httptest.NewRecorder()
			bypassReq := httptest.NewRequest(http.MethodPost, "/explain", strings.NewReader(body))
			hNoAnalyze.ServeHTTP(bypassRec, bypassReq)
			if bypassRec.Code != http.StatusForbidden {
				t.Fatalf(
					"inline explain analyze bypass (%s) status=%d want 403 (%s)",
					body,
					bypassRec.Code,
					bypassRec.Body.String(),
				)
			}
		}
	}

	// Closed DB returns 503 across ALL diagnostic routes.
	_ = rtx.Close()
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	{
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/stats", ""},
			{http.MethodGet, "/telemetry", ""},
			{http.MethodGet, "/readers", ""},
			{http.MethodGet, "/slow-queries", ""},
			{http.MethodGet, "/storage", ""},
			{http.MethodPost, "/explain", `{"query":"from notes"}`},
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("closed %s %s status=%d want 503 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
	}
}

func shortSockDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "gd-*")
	if err != nil {
		dir, err = os.MkdirTemp("", "gd-*")
	}
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestUnixServer_LifecyclePermissionsAndConcurrency(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d, _ := openDiagTestDB(t)
	dir := shortSockDir(t)

	// Refuse to overwrite non-socket file.
	regFile := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(regFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := diag.StartUnix(ctx, d, regFile); err == nil {
		t.Fatal("expected StartUnix to refuse overwriting a regular file")
	}

	sockPath := filepath.Join(dir, "diag.sock")
	// WithSocketMode(os.ModeSocket) has zero perm bits and must keep default 0600 rather than 0000.
	srv, err := diag.StartUnix(ctx, d, sockPath, diag.WithSocketMode(os.ModeSocket), diag.WithSocketMode(0o600))
	if err != nil {
		t.Fatalf("StartUnix: %v", err)
	}
	// Passing os.ModeSocket last must not clear perms to 0000.
	zeroPermSock := filepath.Join(dir, "perm.sock")
	srvZeroPerm, err := diag.StartUnix(ctx, d, zeroPermSock, diag.WithSocketMode(os.ModeSocket))
	if err != nil {
		_ = srv.Close()
		t.Fatalf("StartUnix(os.ModeSocket): %v", err)
	}
	if zfi, zerr := os.Lstat(zeroPermSock); zerr != nil || zfi.Mode().Perm() != 0o600 {
		_ = srvZeroPerm.Close()
		_ = srv.Close()
		t.Fatalf("WithSocketMode(os.ModeSocket) mode=%v err=%v want 0600", zfi, zerr)
	}
	_ = srvZeroPerm.Close()

	// Canceled ctx must NOT unlink an existing active socket.
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if _, err := diag.StartUnix(canceledCtx, d, sockPath); !errors.Is(err, context.Canceled) {
		_ = srv.Close()
		t.Fatalf("expected context.Canceled on canceled StartUnix, got %v", err)
	}
	if _, lerr := os.Lstat(sockPath); lerr != nil {
		_ = srv.Close()
		t.Fatalf("canceled StartUnix unlinked live socket! Lstat=%v", lerr)
	}

	// Refuse overwriting a live active Unix socket.
	if _, err := diag.StartUnix(ctx, d, sockPath); !errors.Is(err, ghala.ErrAlreadyExists) {
		_ = srv.Close()
		t.Fatalf("expected ErrAlreadyExists on active socket, got %v", err)
	}
	fi, err := os.Lstat(sockPath)
	if err != nil {
		_ = srv.Close()
		t.Fatalf("Lstat socket: %v", err)
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		_ = srv.Close()
		t.Fatalf("unexpected socket mode: %v (%o)", fi.Mode(), fi.Mode().Perm())
	}

	client := newUnixHTTPClient(sockPath)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var req *http.Request
			var rerr error
			if idx%2 == 0 {
				req, rerr = http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/stats", nil)
			} else {
				req, rerr = http.NewRequestWithContext(
					ctx,
					http.MethodPost,
					"http://unix/explain",
					bytes.NewReader([]byte(`{"query":"from notes"}`)),
				)
			}
			if rerr != nil {
				t.Errorf("NewRequest: %v", rerr)
				return
			}
			resp, derr := client.Do(req)
			if derr != nil {
				t.Errorf("client.Do: %v", derr)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Errorf("concurrent req %d status=%d", idx, resp.StatusCode)
			}
		}(i)
	}
	wg.Wait()

	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	if err := srv.Wait(); err != nil {
		t.Fatalf("srv.Wait: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket unlinked after Close, Lstat err=%v", err)
	}

	// Re-binding a stale socket works after unclean leftover socket file.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", sockPath)
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	// Close without removing? Unix listeners sometimes remove on Close; force another stale socket? Actually
	// net.UnixListener removes on Close; instead call SetUnlinkOnClose(false) on *net.UnixListener!
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()

	srvCtx, srvCancel := context.WithCancel(t.Context())
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- diag.ListenUnix(srvCtx, d, sockPath)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://unix/telemetry", nil)
		resp, derr := client.Do(req)
		if derr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			srvCancel()
			t.Fatalf("ListenUnix failed to become ready over stale socket")
		}
		time.Sleep(10 * time.Millisecond)
	}
	srvCancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("ListenUnix exit err: %v", err)
	}
}

func TestHandler_BackgroundErrorsAndOmitEmptyTags(t *testing.T) {
	d, err := ghala.Open(
		":memory:",
		ghala.WithSlowQueryLog(0, 8),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	if _, err := d.Exec(t.Context(), `create table t { id = int primary_key }; insert t [{ id = 1 }]`); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	rtx, err := d.BeginRead(t.Context())
	if err != nil {
		t.Fatalf("BeginRead: %v", err)
	}
	defer func() { _ = rtx.Close() }()

	var got int64
	if err := rtx.QueryRow(t.Context(), `from t | select { id }`).Scan(&got); err != nil {
		t.Fatalf("QueryRow: %v", err)
	}

	h := diag.NewHandler(d)

	// /stats exposes pager.background_errors.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stats", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"background_errors":0`) {
		t.Fatalf("GET /stats missing background_errors (%d): %s", rec.Code, rec.Body.String())
	}

	// /readers omits empty stack cleanly when WithTrackReaderStacks is false.
	rRec := httptest.NewRecorder()
	h.ServeHTTP(rRec, httptest.NewRequest(http.MethodGet, "/readers", nil))
	if rRec.Code != http.StatusOK || strings.Contains(rRec.Body.String(), `"stack":""`) {
		t.Fatalf("GET /readers should omit empty stack (%d): %s", rRec.Code, rRec.Body.String())
	}

	// /slow-queries omits empty error_code cleanly on succeeded statements.
	sRec := httptest.NewRecorder()
	h.ServeHTTP(sRec, httptest.NewRequest(http.MethodGet, "/slow-queries", nil))
	if sRec.Code != http.StatusOK || strings.Contains(sRec.Body.String(), `"error_code":""`) {
		t.Fatalf("GET /slow-queries should omit empty error_code (%d): %s", sRec.Code, sRec.Body.String())
	}
}
