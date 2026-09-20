#!/usr/bin/env bash
set -euo pipefail

# Usage: ./scripts/profile.sh [package|profile-dir] [flags]
# Examples:
#   ./scripts/profile.sh catalog                  (profiles & opens dashboard by default)
#   ./scripts/profile.sh internal/storage         (profiles & opens dashboard by default)
#   ./scripts/profile.sh catalog --no-open        (profiles only, headless/CI)
#   ./scripts/profile.sh profile-20260920-140405  (re-opens dashboard for existing profile)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RAW_PKG="${1:-.}"

# If first arg is a flag, default package to .
if [[ "$RAW_PKG" == --* ]]; then
    RAW_PKG="."
fi

# Quick viewer mode: If argument is an existing profile directory, open dashboard immediately
if [ -d "$RAW_PKG" ] && ([ -f "$RAW_PKG/cpu.prof" ] || [ -f "$RAW_PKG/memory.prof" ] || [ -f "$RAW_PKG/benchmarks.txt" ]); then
    echo "Opening existing profile: $RAW_PKG"
    exec go run "$SCRIPT_DIR/dashboard.go" "$RAW_PKG"
fi

OPEN_DASHBOARD="true"
if [[ "${NO_OPEN:-false}" == "true" || "${NO_OPEN:-0}" == "1" ]]; then
    OPEN_DASHBOARD="false"
fi

for arg in "$@"; do
    if [[ "$arg" == "--no-open" || "$arg" == "--headless" ]]; then
        OPEN_DASHBOARD="false"
    fi
    if [[ "$arg" == "--open" ]]; then
        OPEN_DASHBOARD="true"
    fi
done

# Normalize package path:
# 1. If user typed "catalog", map to "internal/catalog" if it exists.
if [[ ! -d "$RAW_PKG" && -d "internal/$RAW_PKG" ]]; then
    PKG="internal/$RAW_PKG"
else
    PKG="$RAW_PKG"
fi

# 2. Ensure relative path starts with ./ so Go does not treat internal/* as stdlib.
if [[ "$PKG" != /* && "$PKG" != .* && "$PKG" != github.com/* ]]; then
    PKG="./$PKG"
fi

BENCH="${BENCH:-.}"
DURATION="${DURATION:-5s}"
OUT="${OUT:-profile-$(date +%Y%m%d-%H%M%S)}"

mkdir -p "$OUT"

echo "============================================================"
echo " ZenithDB Package Profiler"
echo "============================================================"
echo "Package:     $PKG"
echo "Benchmarks:  $BENCH"
echo "Duration:    $DURATION"
echo "Output Dir:  $OUT"
echo "============================================================"
echo

echo "== [1/5] Running tests =="
if go test "$PKG" -count=1 | tee "$OUT/tests.txt"; then
    echo "Tests passed."
else
    echo "Warning: tests failed or exited with errors. Check $OUT/tests.txt"
fi

echo
echo "== [2/5] Running benchmarks & collecting profiles =="
set +e
go test "$PKG" \
    -run='^$' \
    -bench="$BENCH" \
    -benchtime="$DURATION" \
    -benchmem \
    -count=1 \
    -cpuprofile="$OUT/cpu.prof" \
    -memprofile="$OUT/memory.prof" \
    -trace="$OUT/trace.out" \
    | tee "$OUT/benchmarks.txt"
BENCH_STATUS=$?
set -e

if [ $BENCH_STATUS -ne 0 ]; then
    echo "Warning: Benchmark execution reported errors."
fi

echo
echo "== [3/5] Generating profile summaries =="

if [ -f "$OUT/memory.prof" ] && [ -s "$OUT/memory.prof" ]; then
    go tool pprof -text -alloc_space "$OUT/memory.prof" > "$OUT/alloc-space.txt" 2>/dev/null || true
    go tool pprof -text -alloc_objects "$OUT/memory.prof" > "$OUT/alloc-count.txt" 2>/dev/null || true
    go tool pprof -text -inuse_space "$OUT/memory.prof" > "$OUT/inuse-space.txt" 2>/dev/null || true
    echo "Generated memory summaries (alloc-space, alloc-count, inuse-space)."
else
    echo "No memory profile was generated (no benchmarks run or matched)."
fi

if [ -f "$OUT/cpu.prof" ] && [ -s "$OUT/cpu.prof" ]; then
    go tool pprof -text "$OUT/cpu.prof" > "$OUT/cpu.txt" 2>/dev/null || true
    echo "Generated CPU execution summary (cpu.txt)."
else
    echo "No CPU profile was generated (no benchmarks run or matched)."
fi

echo
echo "== [4/5] Running escape analysis =="
go test "$PKG" \
    -run='^$' \
    -gcflags='-m=2' \
    2> "$OUT/escape-analysis.txt" \
    > /dev/null || true
echo "Escape analysis written to $OUT/escape-analysis.txt"

# Create helper script to open unified web dashboard
cat > "$OUT/open-profiles.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SEARCH_DIR="$DIR"
while [ "$SEARCH_DIR" != "/" ] && [ ! -f "$SEARCH_DIR/scripts/dashboard.go" ]; do
    SEARCH_DIR="$(dirname "$SEARCH_DIR")"
done

if [ -f "$SEARCH_DIR/scripts/dashboard.go" ]; then
    exec go run "$SEARCH_DIR/scripts/dashboard.go" "$DIR"
else
    echo "Error: could not locate scripts/dashboard.go from $DIR"
    exit 1
fi
EOF

chmod +x "$OUT/open-profiles.sh"

echo
echo "== [5/5] Metrics Summary =="
echo

if [ -f "$OUT/cpu.txt" ] && [ -s "$OUT/cpu.txt" ]; then
    echo "--- Top CPU Consumers ---"
    head -n 14 "$OUT/cpu.txt"
    echo
fi

if [ -f "$OUT/alloc-space.txt" ] && [ -s "$OUT/alloc-space.txt" ]; then
    echo "--- Top Allocation Hotspots (Space) ---"
    head -n 14 "$OUT/alloc-space.txt"
    echo
fi

echo "============================================================"
echo " Profiling Complete!"
echo " Reports saved in: $OUT"
echo "   - $OUT/benchmarks.txt"
echo "   - $OUT/cpu.txt"
echo "   - $OUT/alloc-space.txt"
echo "   - $OUT/alloc-count.txt"
echo "   - $OUT/inuse-space.txt"
echo "   - $OUT/escape-analysis.txt"
echo "============================================================"

if [ "$OPEN_DASHBOARD" = "true" ]; then
    echo
    echo "Starting unified dashboard at http://localhost:8080 ..."
    exec go run "$SCRIPT_DIR/dashboard.go" "$OUT"
else
    echo
    echo "To view the dashboard later, run:"
    echo "  ./scripts/profile.sh $OUT"
fi
