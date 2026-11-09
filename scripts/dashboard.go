package main

import (
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed dashboard.html
var dashboardHTML string

var dashboardTmpl = template.Must(template.New("dashboard").Parse(dashboardHTML))

type dashboardViewData struct {
	DirName       string
	CPUPort       int
	MemPort       int
	TracePort     int
	BenchText     string
	Benchmarks    []benchmarkRow
	Comparison    []benchmarkDiff
	CompareName   string
	HasComparison bool
	CPUSummary    string
	AllocSpace    string
	AllocCount    string
	EscapeText    string
	TestsText     string
}

// benchmarkRow is one parsed line of `go test -bench` output.
type benchmarkRow struct {
	Name        string
	NsPerOp     float64
	BytesPerOp  float64
	AllocsPerOp float64
}

// regressionThreshold is the percent ns/op change at which a comparison row is
// highlighted as a regression or an improvement.
const regressionThreshold = 5.0

// benchmarkDiff is one benchmark's A/B comparison between two runs.
type benchmarkDiff struct {
	Name        string
	BaseNsPerOp float64
	NewNsPerOp  float64
	DeltaPct    float64 // (new - base) / base * 100; 0 when base is 0
	Regression  bool    // DeltaPct > regressionThreshold
	Improved    bool    // DeltaPct < -regressionThreshold
}

// compareBenchmarks matches two parsed runs by benchmark name and returns the
// per-benchmark ns/op deltas, sorted by absolute change (largest first) so the
// biggest movers surface at the top. Benchmarks present in only one run are
// skipped.
func compareBenchmarks(base, next []benchmarkRow) []benchmarkDiff {
	baseByName := make(map[string]benchmarkRow, len(base))
	for _, r := range base {
		baseByName[r.Name] = r
	}
	nextByName := make(map[string]benchmarkRow, len(next))
	for _, r := range next {
		nextByName[r.Name] = r
	}

	diffs := make([]benchmarkDiff, 0, len(baseByName))
	for name, b := range baseByName {
		n, ok := nextByName[name]
		if !ok {
			continue
		}
		d := benchmarkDiff{Name: name, BaseNsPerOp: b.NsPerOp, NewNsPerOp: n.NsPerOp}
		if b.NsPerOp > 0 {
			d.DeltaPct = (n.NsPerOp - b.NsPerOp) / b.NsPerOp * 100
		}
		d.Regression = d.DeltaPct > regressionThreshold
		d.Improved = d.DeltaPct < -regressionThreshold
		diffs = append(diffs, d)
	}
	sort.SliceStable(diffs, func(i, j int) bool {
		return math.Abs(diffs[i].DeltaPct) > math.Abs(diffs[j].DeltaPct)
	})
	return diffs
}

// parseBenchmarks extracts the benchmark rows from `go test -bench` output and
// sorts them slowest-first, so the most expensive benchmarks surface at the top
// of the dashboard. Non-result lines (goos:, PASS, ok) and custom metrics (e.g.
// rows/sec) are ignored.
func parseBenchmarks(text string) []benchmarkRow {
	var rows []benchmarkRow
	for line := range strings.SplitSeq(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.HasPrefix(fields[0], "Benchmark") {
			continue
		}
		row := benchmarkRow{Name: fields[0]}
		for i := 1; i < len(fields); i++ {
			v, err := strconv.ParseFloat(fields[i-1], 64)
			if err != nil {
				continue
			}
			switch fields[i] {
			case "ns/op":
				row.NsPerOp = v
			case "B/op":
				row.BytesPerOp = v
			case "allocs/op":
				row.AllocsPerOp = v
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].NsPerOp > rows[j].NsPerOp })
	return rows
}

type serverConfig struct {
	profileDir string
	compareDir string
	mainPort   int
	cpuPort    int
	memPort    int
	tracePort  int
	hasCPU     bool
	hasMem     bool
	hasTrace   bool
}

func getFreePort(preferred int) int {
	var lc net.ListenConfig
	if preferred > 0 {
		l, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", preferred))
		if err == nil {
			_ = l.Close()
			return preferred
		}
	}
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return 8080
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func findLatestProfileDir() string {
	matches, err := filepath.Glob("profile-*")
	if err != nil || len(matches) == 0 {
		return "."
	}
	sort.Strings(matches)
	return matches[len(matches)-1]
}

func readFileSafe(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// fileNonEmpty reports whether path exists and is a non-empty file.
func fileNonEmpty(path string) bool {
	//nolint:gosec // path is a local profile directory chosen by the operator, not untrusted input
	fi, err := os.Stat(path)
	return err == nil && fi.Size() > 0
}

func openBrowser(url string) {
	time.Sleep(300 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", url)
	case "linux":
		cmd = exec.CommandContext(ctx, "xdg-open", url)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return
	}
	_ = cmd.Start()
}

func main() {
	var dir, compareDir string
	switch {
	case len(os.Args) > 2:
		dir, compareDir = os.Args[1], os.Args[2]
	case len(os.Args) > 1:
		dir = os.Args[1]
	default:
		dir = findLatestProfileDir()
	}

	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		absDir = filepath.Clean(dir)
	}

	cfg := serverConfig{
		profileDir: absDir,
	}
	if compareDir != "" {
		absCompare, err := filepath.Abs(filepath.Clean(compareDir))
		if err != nil {
			absCompare = filepath.Clean(compareDir)
		}
		cfg.compareDir = absCompare
	}

	cpuProf := filepath.Join(absDir, "cpu.prof")
	memProf := filepath.Join(absDir, "memory.prof")
	traceOut := filepath.Join(absDir, "trace.out")

	cfg.hasCPU = fileNonEmpty(cpuProf)
	cfg.hasMem = fileNonEmpty(memProf)
	cfg.hasTrace = fileNonEmpty(traceOut)

	// Allocate ports
	cfg.mainPort = getFreePort(8080)
	if cfg.hasCPU {
		cfg.cpuPort = getFreePort(0)
	}
	if cfg.hasMem {
		cfg.memPort = getFreePort(0)
	}
	if cfg.hasTrace {
		cfg.tracePort = getFreePort(0)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var childCmds []*exec.Cmd

	// Launch backend profile servers
	if cfg.hasCPU {
		cpuAddr := fmt.Sprintf("-http=127.0.0.1:%d", cfg.cpuPort)
		cmd := exec.CommandContext(ctx, "go", "tool", "pprof", "-no_browser", cpuAddr, "cpu.prof")
		cmd.Dir = absDir
		if err := cmd.Start(); err == nil {
			childCmds = append(childCmds, cmd)
		} else {
			fmt.Printf("Warning: failed to start CPU pprof server: %v\n", err)
			cfg.hasCPU = false
		}
	}

	if cfg.hasMem {
		memAddr := fmt.Sprintf("-http=127.0.0.1:%d", cfg.memPort)
		cmd := exec.CommandContext(ctx, "go", "tool", "pprof", "-no_browser", "-alloc_space", memAddr, "memory.prof")
		cmd.Dir = absDir
		if err := cmd.Start(); err == nil {
			childCmds = append(childCmds, cmd)
		} else {
			fmt.Printf("Warning: failed to start Memory pprof server: %v\n", err)
			cfg.hasMem = false
		}
	}

	if cfg.hasTrace {
		traceAddr := fmt.Sprintf("-http=127.0.0.1:%d", cfg.tracePort)
		cmd := exec.CommandContext(ctx, "go", "tool", "trace", traceAddr, "trace.out")
		cmd.Dir = absDir
		if err := cmd.Start(); err == nil {
			childCmds = append(childCmds, cmd)
		} else {
			fmt.Printf("Warning: failed to start Trace server: %v\n", err)
			cfg.hasTrace = false
		}
	}

	// Clean up child processes on exit
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		fmt.Println("\nShutting down profiling servers...")
		cancel()
		for _, cmd := range childCmds {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
		os.Exit(0)
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		renderDashboard(w, cfg)
	})

	mainURL := fmt.Sprintf("http://localhost:%d", cfg.mainPort)
	fmt.Println("============================================================")
	fmt.Println(" ZenithDB Unified Profiler Dashboard")
	fmt.Println("============================================================")
	fmt.Printf(" Directory: %s\n", absDir)
	fmt.Printf(" Unified Dashboard: %s\n", mainURL)
	if cfg.hasCPU {
		fmt.Printf("   ├─ CPU Flamegraph:   http://127.0.0.1:%d/ui/flamegraph\n", cfg.cpuPort)
	}
	if cfg.hasMem {
		fmt.Printf("   ├─ Memory Alloc:     http://127.0.0.1:%d/ui/flamegraph\n", cfg.memPort)
	}
	if cfg.hasTrace {
		fmt.Printf("   └─ Trace Visualizer: http://127.0.0.1:%d\n", cfg.tracePort)
	}
	fmt.Println("============================================================")
	fmt.Println(" Press Ctrl+C to stop all servers.")

	go openBrowser(mainURL)

	server := &http.Server{
		Addr:              fmt.Sprintf("127.0.0.1:%d", cfg.mainPort),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "Server error: %v\n", err)
	}
}

func renderDashboard(w http.ResponseWriter, cfg serverConfig) {
	benchText := readFileSafe(filepath.Join(cfg.profileDir, "benchmarks.txt"))
	data := dashboardViewData{
		DirName:    filepath.Base(cfg.profileDir),
		CPUPort:    cfg.cpuPort,
		MemPort:    cfg.memPort,
		TracePort:  cfg.tracePort,
		BenchText:  benchText,
		Benchmarks: parseBenchmarks(benchText),
		CPUSummary: readFileSafe(filepath.Join(cfg.profileDir, "cpu.txt")),
		AllocSpace: readFileSafe(filepath.Join(cfg.profileDir, "alloc-space.txt")),
		AllocCount: readFileSafe(filepath.Join(cfg.profileDir, "alloc-count.txt")),
		EscapeText: readFileSafe(filepath.Join(cfg.profileDir, "escape-analysis.txt")),
		TestsText:  readFileSafe(filepath.Join(cfg.profileDir, "tests.txt")),
	}
	if cfg.compareDir != "" {
		newRows := parseBenchmarks(readFileSafe(filepath.Join(cfg.compareDir, "benchmarks.txt")))
		data.Comparison = compareBenchmarks(data.Benchmarks, newRows)
		data.CompareName = filepath.Base(cfg.compareDir)
		data.HasComparison = true
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashboardTmpl.Execute(w, data)
}
