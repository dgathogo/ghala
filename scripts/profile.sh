#!/usr/bin/env bash
set -euo pipefail

# Usage: ./scripts/profile.sh [options] [package...]
# Examples:
#   ./scripts/profile.sh catalog                  (profiles & opens dashboard by default)
#   ./scripts/profile.sh internal/storage         (profiles & opens dashboard by default)
#   ./scripts/profile.sh catalog --no-open        (profiles only, headless/CI)
#   ./scripts/profile.sh --out perf/run1 catalog storage
#   ./scripts/profile.sh --all --out perf/all --no-open
#   ./scripts/profile.sh --out perf/run1 --suffix base catalog storage
#   ./scripts/profile.sh --bench BenchmarkInsert --duration 10s catalog
#   ./scripts/profile.sh profile-20260920-140405  (re-opens dashboard for existing profile)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

usage() {
    cat <<'EOF'
ZenithDB Package Profiler

Usage:
  ./scripts/profile.sh [options] [package...]

Packages:
  One or more package names or paths. A bare name like "catalog" resolves to
  "internal/catalog" when that directory exists. Pass "all" (or --all) to
  profile every package that defines benchmarks.

Options:
  -o, --out DIR       Output directory (default: profile-<timestamp>).
  -s, --suffix PATH   Relative path appended to each output directory, e.g.
                      "base" or "base/test" (default: none).
  -b, --bench REGEX   Benchmark regexp to run (default: .).
  -d, --duration TIME Benchmark time per case, e.g. 5s or 100x (default: 5s).
  -c, --count N       Run each benchmark N times (default: 1). Higher counts
                      give more stable numbers at the cost of runtime.
  -a, --all           Profile every package that defines benchmarks.
      --trace         Also collect an execution trace (large; off by default).
      --open          Open the dashboard when done (default).
      --no-open       Do not open the dashboard (alias: --headless).
  -h, --help          Show this help.

Output layout:
  A single package writes its reports directly into the output directory.
  Multiple packages each get a subdirectory named after the package.
  A --suffix is appended to each of those directories, so with
  "--out perf/run1 --suffix base" the reports land in perf/run1/<pkg>/base.

Examples:
  ./scripts/profile.sh catalog
  ./scripts/profile.sh --out perf/run1 catalog storage
  ./scripts/profile.sh --out perf/run1 --suffix base catalog storage
  ./scripts/profile.sh --all --out perf/all --no-open
  ./scripts/profile.sh --bench BenchmarkInsert --duration 10s catalog
  ./scripts/profile.sh profile-20260920-140405   # re-open an existing profile
EOF
}

PACKAGES=()
OUT_DIR=""
SUFFIX=""
BENCH="."
DURATION="5s"
COUNT="1"
ALL="false"
TRACE="false"
OPEN_DASHBOARD="true"

while [[ $# -gt 0 ]]; do
    case "$1" in
        -o|--out)
            if [[ $# -lt 2 || -z "${2:-}" ]]; then
                echo "Error: $1 requires a directory argument" >&2
                exit 1
            fi
            OUT_DIR="$2"
            shift 2
            ;;
        --out=*)
            OUT_DIR="${1#*=}"
            if [[ -z "$OUT_DIR" ]]; then
                echo "Error: --out requires a directory argument" >&2
                exit 1
            fi
            shift
            ;;
        -s|--suffix)
            if [[ $# -lt 2 || -z "${2:-}" ]]; then
                echo "Error: $1 requires a path argument" >&2
                exit 1
            fi
            SUFFIX="$2"
            shift 2
            ;;
        --suffix=*)
            SUFFIX="${1#*=}"
            if [[ -z "$SUFFIX" ]]; then
                echo "Error: --suffix requires a path argument" >&2
                exit 1
            fi
            shift
            ;;
        -b|--bench)
            if [[ $# -lt 2 || -z "${2:-}" ]]; then
                echo "Error: $1 requires a regexp argument" >&2
                exit 1
            fi
            BENCH="$2"
            shift 2
            ;;
        --bench=*)
            BENCH="${1#*=}"
            if [[ -z "$BENCH" ]]; then
                echo "Error: --bench requires a regexp argument" >&2
                exit 1
            fi
            shift
            ;;
        -d|--duration)
            if [[ $# -lt 2 || -z "${2:-}" ]]; then
                echo "Error: $1 requires a time argument" >&2
                exit 1
            fi
            DURATION="$2"
            shift 2
            ;;
        --duration=*)
            DURATION="${1#*=}"
            if [[ -z "$DURATION" ]]; then
                echo "Error: --duration requires a time argument" >&2
                exit 1
            fi
            shift
            ;;
        -c|--count)
            if [[ $# -lt 2 || -z "${2:-}" ]]; then
                echo "Error: $1 requires a count argument" >&2
                exit 1
            fi
            COUNT="$2"
            shift 2
            ;;
        --count=*)
            COUNT="${1#*=}"
            if [[ -z "$COUNT" ]]; then
                echo "Error: --count requires a count argument" >&2
                exit 1
            fi
            shift
            ;;
        --trace)
            TRACE="true"
            shift
            ;;
        -a|--all|all)
            ALL="true"
            shift
            ;;
        --open)
            OPEN_DASHBOARD="true"
            shift
            ;;
        --no-open|--headless)
            OPEN_DASHBOARD="false"
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        --*)
            echo "Error: unknown option: $1" >&2
            usage >&2
            exit 1
            ;;
        *)
            PACKAGES+=("$1")
            shift
            ;;
    esac
done

# Quick viewer mode: a single existing profile directory opens the dashboard
# immediately instead of re-profiling.
if [[ "$ALL" == "false" && ${#PACKAGES[@]} -eq 1 ]]; then
    CANDIDATE="${PACKAGES[0]}"
    if [[ -d "$CANDIDATE" ]] && { [[ -f "$CANDIDATE/cpu.prof" ]] || [[ -f "$CANDIDATE/memory.prof" ]] || [[ -f "$CANDIDATE/benchmarks.txt" ]]; }; then
        echo "Opening existing profile: $CANDIDATE"
        exec go run "$SCRIPT_DIR/dashboard.go" "$CANDIDATE"
    fi
fi

# Expand "all" into every package that defines benchmarks.
discover_all_packages() {
    local importpath dir
    while read -r importpath dir; do
        if grep -qE '^func Benchmark' "$dir"/*_test.go 2>/dev/null; then
            printf '%s\n' "$importpath"
        fi
    done < <(go list -f '{{.ImportPath}} {{.Dir}}' ./...)
}

if [[ "$ALL" == "true" ]]; then
    PACKAGES=()
    while IFS= read -r pkg; do
        [[ -n "$pkg" ]] && PACKAGES+=("$pkg")
    done < <(discover_all_packages)
    if [[ ${#PACKAGES[@]} -eq 0 ]]; then
        echo "Error: no packages with benchmarks found." >&2
        exit 1
    fi
fi

if [[ ${#PACKAGES[@]} -eq 0 ]]; then
    PACKAGES=(".")
fi

# Normalize package paths:
# 1. If user typed "catalog", map to "internal/catalog" if it exists.
# 2. Ensure relative path starts with ./ so Go does not treat internal/* as stdlib.
normalize_pkg() {
    local raw="$1" pkg
    if [[ ! -d "$raw" && -d "internal/$raw" ]]; then
        pkg="internal/$raw"
    else
        pkg="$raw"
    fi
    if [[ "$pkg" != /* && "$pkg" != .* && "$pkg" != github.com/* ]]; then
        pkg="./$pkg"
    fi
    printf '%s' "$pkg"
}

NORMALIZED=()
for pkg in "${PACKAGES[@]}"; do
    NORMALIZED+=("$(normalize_pkg "$pkg")")
done

if [[ -z "$OUT_DIR" ]]; then
    OUT_DIR="profile-$(date +%Y%m%d-%H%M%S)"
fi

# Normalize the suffix into a clean relative path (no leading/trailing slashes).
SUFFIX="${SUFFIX#/}"
SUFFIX="${SUFFIX%/}"

MULTI="false"
if [[ ${#NORMALIZED[@]} -gt 1 ]]; then
    MULTI="true"
fi

# run_profile PKG OUT: runs the full profiling pipeline for one package,
# writing all reports into OUT.
run_profile() {
    local PKG="$1" OUT="$2"
    mkdir -p "$OUT"

    echo "== [1/5] Running tests =="
    if go test "$PKG" -count=1 | tee "$OUT/tests.txt"; then
        echo "Tests passed."
    else
        echo "Warning: tests failed or exited with errors. Check $OUT/tests.txt"
    fi

    echo
    echo "== [2/5] Running benchmarks & collecting profiles =="
    # Trace collection is opt-in: the trace is large and slows the run, and is
    # only useful for concurrency analysis.
    local TRACE_FLAG=""
    if [[ "$TRACE" == "true" ]]; then
        TRACE_FLAG="-trace=$OUT/trace.out"
    fi
    set +e
    go test "$PKG" \
        -run='^$' \
        -bench="$BENCH" \
        -benchtime="$DURATION" \
        -benchmem \
        -count="$COUNT" \
        -cpuprofile="$OUT/cpu.prof" \
        -memprofile="$OUT/memory.prof" \
        $TRACE_FLAG \
        | tee "$OUT/benchmarks.txt"
    local BENCH_STATUS=$?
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
}

# print_summary OUT: prints the top CPU and allocation hotspots for one profile.
print_summary() {
    local OUT="$1"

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
}

echo "============================================================"
echo " ZenithDB Package Profiler"
echo "============================================================"
echo "Packages:    ${NORMALIZED[*]}"
echo "Benchmarks:  $BENCH"
echo "Duration:    $DURATION"
echo "Count:       $COUNT"
echo "Trace:       $TRACE"
echo "Output Dir:  $OUT_DIR"
if [[ -n "$SUFFIX" ]]; then
    echo "Suffix:      $SUFFIX"
fi
echo "============================================================"
echo

if [[ "$MULTI" == "false" ]]; then
    OUT="$OUT_DIR"
    if [[ -n "$SUFFIX" ]]; then
        OUT="$OUT_DIR/$SUFFIX"
    fi
    run_profile "${NORMALIZED[0]}" "$OUT"
    echo
    print_summary "$OUT"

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
else
    OUT_DIRS=()
    SEEN_SLUGS=$'\n'

    for pkg in "${NORMALIZED[@]}"; do
        SLUG="$(basename "$pkg")"
        if [[ "$SLUG" == "." || -z "$SLUG" ]]; then
            SLUG="root"
        fi
        if [[ "$SEEN_SLUGS" == *$'\n'"$SLUG"$'\n'* ]]; then
            SLUG="$(printf '%s' "${pkg#./}" | tr '/' '-')"
        fi
        SEEN_SLUGS="${SEEN_SLUGS}${SLUG}"$'\n'

        PKG_OUT="$OUT_DIR/$SLUG"
        if [[ -n "$SUFFIX" ]]; then
            PKG_OUT="$OUT_DIR/$SLUG/$SUFFIX"
        fi
        echo "============================================================"
        echo " Profiling package: $pkg"
        echo " Output Dir:        $PKG_OUT"
        echo "============================================================"
        echo

        run_profile "$pkg" "$PKG_OUT"
        echo
        print_summary "$PKG_OUT"
        OUT_DIRS+=("$PKG_OUT")
        echo
    done

    echo "============================================================"
    echo " Profiling Complete!"
    echo " Profiles saved under: $OUT_DIR"
    for d in "${OUT_DIRS[@]}"; do
        echo "   - $d"
    done
    echo "============================================================"
    echo
    echo "View a package dashboard with:"
    for d in "${OUT_DIRS[@]}"; do
        echo "  ./scripts/profile.sh $d"
    done
fi
