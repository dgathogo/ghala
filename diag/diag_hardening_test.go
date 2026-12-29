package diag

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ghala.dev"
)

func TestExplainHandler_BodyLimitAndValidationAndConsistent403(t *testing.T) {
	ctx := t.Context()
	d, err := ghala.Open(filepath.Join(t.TempDir(), "diag.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Exec(ctx, `create table items { id = int primary_key };`); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(
		d,
		WithAllowExplainAnalyze(false),
		WithMaxExplainBodyBytes(0), // <= 0 falls back to default
		WithMaxExplainBodyBytes(64),
	)

	// Oversized request body -> 413 Request Entity Too Large.
	bigBody := `{"query":"` + strings.Repeat("a", 128) + `"}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/explain", strings.NewReader(bigBody))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized /explain status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}

	// Empty/whitespace query -> 400 Bad Request.
	req = httptest.NewRequestWithContext(ctx, http.MethodPost, "/explain", strings.NewReader(`{"query":"   "}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("whitespace /explain status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// Consistent 403 error message for analyze:true flag vs inline explain analyze.
	var flagResp, inlineResp errorResponse
	req1 := httptest.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"/explain",
		bytes.NewBufferString(`{"query":"from items","analyze":true}`),
	)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusForbidden {
		t.Fatalf("flag analyze status = %d, want 403", rec1.Code)
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &flagResp); err != nil {
		t.Fatal(err)
	}

	req2 := httptest.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"/explain",
		bytes.NewBufferString(`{"query":"explain analyze from items","analyze":false}`),
	)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("inline analyze status = %d, want 403", rec2.Code)
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &inlineResp); err != nil {
		t.Fatal(err)
	}
	if flagResp.Error != inlineResp.Error {
		t.Fatalf("inconsistent 403 messages: flag=%q inline=%q", flagResp.Error, inlineResp.Error)
	}
}

func TestWriteMappedDBError_TimeoutAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"canceled", context.Canceled, http.StatusRequestTimeout},
		{"deadline", context.DeadlineExceeded, http.StatusRequestTimeout},
		{"syntax", &ghala.SyntaxError{Line: 1, Column: 1, Message: "bad"}, http.StatusBadRequest},
		{"semantic", &ghala.SemanticError{Message: "missing col"}, http.StatusBadRequest},
		{"fallback", errors.New("boom"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeMappedDBError(rec, tc.err)
			if rec.Code != tc.want {
				t.Fatalf("writeMappedDBError(%v) = %d, want %d", tc.err, rec.Code, tc.want)
			}
		})
	}
}

func TestUnixServer_NilReceiverPathAndIdempotentClose(t *testing.T) {
	var nilSrv *UnixServer
	if nilSrv.Path() != "" {
		t.Fatalf("nil Path() = %q, want empty", nilSrv.Path())
	}
	if err := nilSrv.Wait(); err != nil {
		t.Fatalf("nil Wait() = %v, want nil", err)
	}
	if err := nilSrv.Close(); err != nil {
		t.Fatalf("nil Close() = %v, want nil", err)
	}

	ctx := t.Context()
	dir, err := os.MkdirTemp("/tmp", "gd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := ghala.Open(filepath.Join(dir, "srv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	sockPath := filepath.Join(dir, "diag.sock")
	srv, err := StartUnix(ctx, d, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if srv.Path() != sockPath {
		t.Fatalf("Path() = %q, want %q", srv.Path(), sockPath)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestUnixServer_CloseDoesNotHangOnIdleNewConnection(t *testing.T) {
	ctx := t.Context()
	dir, err := os.MkdirTemp("/tmp", "gd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d, err := ghala.Open(filepath.Join(dir, "srv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	sockPath := filepath.Join(dir, "diag.sock")
	srv, err := StartUnix(ctx, d, sockPath)
	if err != nil {
		t.Fatal(err)
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
	if err != nil {
		_ = srv.Close()
		t.Fatalf("dial unix: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	deadline := time.Now().Add(2 * time.Second)
	for {
		srv.newConnsMu.Lock()
		n := len(srv.newConns)
		srv.newConnsMu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			_ = srv.Close()
			t.Fatalf("timed out waiting for idle connection to enter StateNew (got %d)", n)
		}
		time.Sleep(time.Millisecond)
	}

	start := time.Now()
	closeErr := srv.Close()
	elapsed := time.Since(start)
	if closeErr != nil {
		t.Fatalf("srv.Close: %v (elapsed %v)", closeErr, elapsed)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("srv.Close took %v, want < 2s", elapsed)
	}
}
