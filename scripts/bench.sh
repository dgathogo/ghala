#!/usr/bin/env bash
set -euo pipefail

# Local benchmark gate. Runs the benchmarks and compares them against the
# committed baseline with benchstat.
#
# Benchmark numbers are machine-specific, so this is deliberately LOCAL: a
# baseline is only meaningful on the machine that produced it. Do not wire it
# into CI — CI runs the correctness smoke test in .github/workflows/test.yml,
# which only checks that every benchmark still compiles and runs.
#
# Usage: ./scripts/bench.sh [options]
#
# Options:
#   -b, --baseline PATH   Baseline file (default: benchmarks/baseline.txt)
#   -o, --out PATH        Where to write this run (default: perf/bench-<timestamp>.txt)
#   -c, --count N         Samples per benchmark (default: 10)
#   -t, --benchtime TIME  Bench time per sample (default: 100ms)
#   -p, --packages PKGS   Packages to benchmark (default: ./...)
#       --threshold PCT   Exit non-zero if any benchmark regresses by more than
#                         PCT% (default: off; print the comparison only)
#       --update          Regenerate the baseline from this run instead of comparing
#   -h, --help            Show this help
#
# Examples:
#   ./scripts/bench.sh                       # compare the whole suite to the baseline
#   ./scripts/bench.sh -p ./internal/table/  # compare one package
#   ./scripts/bench.sh --threshold 10        # fail on a >10% regression
#   ./scripts/bench.sh --update              # regenerate benchmarks/baseline.txt

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

BASELINE="benchmarks/baseline.txt"
OUT=""
COUNT="10"
BENCHTIME="100ms"
PACKAGES="./..."
THRESHOLD=""
UPDATE="false"

usage() {
    sed -n '3,30p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -b|--baseline)
            BASELINE="${2:?--baseline requires a path}"
            shift 2
            ;;
        --baseline=*) BASELINE="${1#*=}"; shift ;;
        -o|--out)
            OUT="${2:?--out requires a path}"
            shift 2
            ;;
        --out=*) OUT="${1#*=}"; shift ;;
        -c|--count)
            COUNT="${2:?--count requires a number}"
            shift 2
            ;;
        --count=*) COUNT="${1#*=}"; shift ;;
        -t|--benchtime)
            BENCHTIME="${2:?--benchtime requires a duration}"
            shift 2
            ;;
        --benchtime=*) BENCHTIME="${1#*=}"; shift ;;
        -p|--packages)
            PACKAGES="${2:?--packages requires a pattern}"
            shift 2
            ;;
        --packages=*) PACKAGES="${1#*=}"; shift ;;
        --threshold)
            THRESHOLD="${2:?--threshold requires a percent}"
            shift 2
            ;;
        --threshold=*) THRESHOLD="${1#*=}"; shift ;;
        --update) UPDATE="true"; shift ;;
        -h|--help) usage; exit 0 ;;
        *)
            echo "Error: unknown option: $1" >&2
            usage >&2
            exit 1
            ;;
    esac
done

if [[ "$UPDATE" == "true" ]]; then
    OUT="$BASELINE"
else
    OUT="${OUT:-perf/bench-$(date +%Y%m%d-%H%M%S).txt}"
fi
mkdir -p "$(dirname "$OUT")"

echo "============================================================"
echo " ZenithDB Benchmark Gate"
echo "============================================================"
echo "Packages:   $PACKAGES"
echo "Samples:    $COUNT"
echo "Benchtime:  $BENCHTIME"
echo "Output:     $OUT"
[[ "$UPDATE" == "false" ]] && echo "Baseline:   $BASELINE"
echo "============================================================"
echo

echo "== Running benchmarks =="
if ! go test -run='^$' -bench=. -benchmem -count="$COUNT" -benchtime="$BENCHTIME" $PACKAGES > "$OUT" 2>&1; then
    echo "Error: benchmark run failed. Tail of $OUT:" >&2
    tail -n 20 "$OUT" >&2
    exit 1
fi
echo "Wrote $OUT"

if [[ "$UPDATE" == "true" ]]; then
    echo
    echo "Baseline updated: $OUT"
    exit 0
fi

if [[ ! -f "$BASELINE" ]]; then
    echo "Error: baseline not found: $BASELINE" >&2
    echo "Generate one with: ./scripts/bench.sh --update" >&2
    exit 1
fi

echo
echo "== benchstat: $BASELINE vs $OUT =="
go tool benchstat "$BASELINE" "$OUT"

if [[ -n "$THRESHOLD" ]]; then
    echo
    echo "== Regressions over ${THRESHOLD}% =="
    # benchstat's CSV "vs base" column shows a signed percent only for a
    # statistically significant change; "~" means none was detected.
    regressions="$(go tool benchstat -format csv "$BASELINE" "$OUT" 2>/dev/null | awk -F, -v thresh="$THRESHOLD" '
        $6 ~ /^\+[0-9.]+%$/ {
            pct = $6
            sub(/%$/, "", pct)
            sub(/^\+/, "", pct)
            if (pct + 0 > thresh) print "  " $1 "  " $6
        }')"
    if [[ -n "$regressions" ]]; then
        echo "$regressions"
        echo
        echo "FAIL: benchmark(s) regressed by more than ${THRESHOLD}%"
        exit 1
    fi
    echo "  none"
fi
