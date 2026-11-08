package main

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRenderDashboardSmoke exercises the full render path the way main() does,
// against a profile directory populated with every report the dashboard embeds.
func TestRenderDashboardSmoke(t *testing.T) {
	dir := t.TempDir()

	reports := map[string]string{
		"benchmarks.txt":      "BenchmarkCatalogInsert-8   1000000   1024 ns/op",
		"cpu.txt":             "flat  flat%   sum%        cum   cum%\n 50.00% 50.00%  Foo",
		"alloc-space.txt":     "1.50MB 100% 100% 1.50MB 100% Foo",
		"alloc-count.txt":     "1000 100% 100% 1000 100% Foo",
		"escape-analysis.txt": "foo.go:10:2: x does not escape",
		"tests.txt":           "ok  github.com/dgathogo/zenithdb/internal/catalog  0.512s",
	}
	for name, content := range reports {
		writeTestFile(t, filepath.Join(dir, name), content)
	}

	cfg := serverConfig{
		profileDir: dir,
		mainPort:   getFreePort(0),
		cpuPort:    getFreePort(0),
		memPort:    getFreePort(0),
		tracePort:  getFreePort(0),
		hasCPU:     true,
		hasMem:     true,
		hasTrace:   true,
	}

	rec := httptest.NewRecorder()
	renderDashboard(rec, cfg)

	res := rec.Result()
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", res.StatusCode, http.StatusOK)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", ct, "text/html; charset=utf-8")
	}

	body := rec.Body.String()
	checks := []struct {
		name string
		want string
	}{
		{"dir name", filepath.Base(dir)},
		{"closing html marker", "</html>"},
		{"cpu flamegraph url", fmt.Sprintf("http://127.0.0.1:%d/ui/flamegraph", cfg.cpuPort)},
		{"memory flamegraph url", fmt.Sprintf("http://127.0.0.1:%d/ui/flamegraph", cfg.memPort)},
		{"trace url", fmt.Sprintf("http://127.0.0.1:%d", cfg.tracePort)},
		{"bench table", `<table class="bench-table">`},
		{"parsed ns/op", "1024.0"},
	}
	for name, content := range reports {
		checks = append(checks, struct {
			name string
			want string
		}{name + " report", content})
	}

	for _, c := range checks {
		if !strings.Contains(body, c.want) {
			t.Errorf("dashboard body missing %s: want substring %q", c.name, c.want)
		}
	}
}

// TestRenderDashboardMissingReports ensures a bare profile directory still
// renders a complete page rather than erroring or truncating the template.
func TestRenderDashboardMissingReports(t *testing.T) {
	cfg := serverConfig{profileDir: t.TempDir()}

	rec := httptest.NewRecorder()
	renderDashboard(rec, cfg)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); !strings.Contains(body, "</html>") {
		t.Error("dashboard body is not a complete HTML document")
	}
}

func TestReadFileSafe(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "present.txt")
	writeTestFile(t, present, "hello")

	if got := readFileSafe(present); got != "hello" {
		t.Errorf("readFileSafe(present) = %q, want %q", got, "hello")
	}
	if got := readFileSafe(filepath.Join(dir, "absent.txt")); got != "" {
		t.Errorf("readFileSafe(absent) = %q, want empty string", got)
	}
}

func TestGetFreePort(t *testing.T) {
	if port := getFreePort(0); port <= 0 || port > 65535 {
		t.Fatalf("getFreePort(0) = %d, want a valid ephemeral port", port)
	}

	// An already-bound preferred port must not be handed back; the call falls
	// back to an ephemeral allocation instead.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()

	occupied := l.Addr().(*net.TCPAddr).Port
	fallback := getFreePort(occupied)
	if fallback <= 0 || fallback > 65535 {
		t.Errorf("getFreePort(occupied) = %d, want a valid fallback port", fallback)
	}
	if fallback == occupied {
		t.Errorf("getFreePort(%d) returned the occupied port", occupied)
	}
}

func TestFindLatestProfileDir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if got := findLatestProfileDir(); got != "." {
		t.Errorf("findLatestProfileDir() with no profiles = %q, want %q", got, ".")
	}

	older := "profile-20260101-000000"
	newer := "profile-20260102-000000"
	for _, name := range []string{older, newer} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}

	if got := findLatestProfileDir(); got != newer {
		t.Errorf("findLatestProfileDir() = %q, want newest %q", got, newer)
	}
}

func TestParseBenchmarks(t *testing.T) {
	text := `goos: darwin
goarch: arm64
pkg: example
BenchmarkFast-10    1000000    10.5 ns/op    0 B/op    0 allocs/op
BenchmarkSlow-10        1000   250.0 ns/op   64 B/op    2 allocs/op
BenchmarkBulk-10           3  21700320 ns/op  460839 rows/sec  37800909 B/op  439938 allocs/op
PASS
ok  	example	1.234s
`
	rows := parseBenchmarks(text)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}

	// Sorted slowest-first.
	wantOrder := []string{"BenchmarkBulk-10", "BenchmarkSlow-10", "BenchmarkFast-10"}
	for i, want := range wantOrder {
		if rows[i].Name != want {
			t.Errorf("rows[%d].Name = %q, want %q", i, rows[i].Name, want)
		}
	}

	if rows[0].NsPerOp != 21700320 || rows[0].BytesPerOp != 37800909 || rows[0].AllocsPerOp != 439938 {
		t.Errorf("BenchmarkBulk = %+v", rows[0])
	}
	if rows[1].NsPerOp != 250.0 || rows[1].BytesPerOp != 64 || rows[1].AllocsPerOp != 2 {
		t.Errorf("BenchmarkSlow = %+v", rows[1])
	}
	if rows[2].NsPerOp != 10.5 || rows[2].BytesPerOp != 0 || rows[2].AllocsPerOp != 0 {
		t.Errorf("BenchmarkFast = %+v", rows[2])
	}
}

func TestCompareBenchmarks(t *testing.T) {
	base := []benchmarkRow{
		{Name: "BenchmarkFast-10", NsPerOp: 100},
		{Name: "BenchmarkSlow-10", NsPerOp: 1000},
		{Name: "BenchmarkOnlyBase-10", NsPerOp: 50},
	}
	next := []benchmarkRow{
		{Name: "BenchmarkFast-10", NsPerOp: 120}, // +20% regression
		{Name: "BenchmarkSlow-10", NsPerOp: 900}, // -10% improvement
		{Name: "BenchmarkOnlyNew-10", NsPerOp: 10},
	}

	diffs := compareBenchmarks(base, next)
	if len(diffs) != 2 {
		t.Fatalf("diffs = %d, want 2 (only benchmarks present in both runs)", len(diffs))
	}

	// Sorted by absolute change: Fast (+20%) before Slow (-10%).
	if diffs[0].Name != "BenchmarkFast-10" || !diffs[0].Regression || diffs[0].Improved {
		t.Errorf("diffs[0] = %+v, want Fast flagged as a regression", diffs[0])
	}
	if math.Abs(diffs[0].DeltaPct-20) > 1e-9 {
		t.Errorf("Fast delta = %v, want 20", diffs[0].DeltaPct)
	}
	if diffs[1].Name != "BenchmarkSlow-10" || diffs[1].Regression || !diffs[1].Improved {
		t.Errorf("diffs[1] = %+v, want Slow flagged as an improvement", diffs[1])
	}
	if math.Abs(diffs[1].DeltaPct-(-10)) > 1e-9 {
		t.Errorf("Slow delta = %v, want -10", diffs[1].DeltaPct)
	}
}

// TestRenderDashboardComparison exercises the A/B view: two profile dirs, each
// with a benchmarks.txt, rendered as a comparison table with a highlighted
// regression.
func TestRenderDashboardComparison(t *testing.T) {
	baseDir := t.TempDir()
	newDir := t.TempDir()
	writeTestFile(t, filepath.Join(baseDir, "benchmarks.txt"), "BenchmarkFoo-10   1000   100.0 ns/op")
	writeTestFile(t, filepath.Join(newDir, "benchmarks.txt"), "BenchmarkFoo-10   1000   150.0 ns/op")

	cfg := serverConfig{profileDir: baseDir, compareDir: newDir}
	rec := httptest.NewRecorder()
	renderDashboard(rec, cfg)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	body := rec.Body.String()
	// The delta renders as "&#43;50.0%": html/template escapes the leading '+'.
	// The bench-regress class already asserts the sign (a positive delta).
	for _, want := range []string{"A/B Comparison", "report-comparison", "50.0%", "bench-regress"} {
		if !strings.Contains(body, want) {
			t.Errorf("comparison body missing %q", want)
		}
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
