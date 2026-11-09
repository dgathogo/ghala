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
#       --cpu LIST        GOMAXPROCS values to run each benchmark under, e.g.
#                         "1,2,4,8" (Go's -cpu flag). Diagnostic for scaling and
#                         lock contention: each benchmark runs once per value,
#                         with a -<n> suffix. Contention only shows for parallel
#                         (b.RunParallel) benchmarks. When set, the run prints a
#                         scaling table instead of the baseline comparison,
#                         unless --update is also given.
#       --update          Merge this run into the baseline instead of comparing
#   -h, --help            Show this help
#
# The comparison is scoped to the packages being run, and --update merges only
# those packages' blocks into the baseline, so a single-package pass yields a
# one-package diff instead of rewriting every package's numbers.
#
# Examples:
#   ./scripts/bench.sh                       # compare the whole suite to the baseline
#   ./scripts/bench.sh -p ./internal/table/  # compare one package
#   ./scripts/bench.sh --threshold 10        # fail on a >10% regression
#   ./scripts/bench.sh --update -p ./internal/table/  # update one package's baseline
#   ./scripts/bench.sh --cpu 1,2,4,8 -p ./internal/buffer/  # scaling / contention

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

BASELINE="benchmarks/baseline.txt"
OUT=""
COUNT="10"
BENCHTIME="100ms"
PACKAGES="./..."
THRESHOLD=""
CPU=""
UPDATE="false"

usage() {
    awk 'NR <= 2 { next }
         /^#/ { started = 1; sub(/^# ?/, ""); print; next }
         started { exit }
         { next }' "${BASH_SOURCE[0]}"
}

# merge_baseline NEW BASELINE
#   Print BASELINE with the per-package blocks that also appear in NEW replaced
#   by NEW's blocks. A block is delimited by its trailing "ok  <importpath>
#   <time>" line, whose import path is the block key; the rest of BASELINE is
#   preserved verbatim, in its original order.
merge_baseline() {
    awk '
        FNR == NR {
            if ($0 ~ /^ok[ \t]/) {
                newblock[$2] = buf $0 "\n"
                order[++n] = $2
                buf = ""
            } else {
                buf = buf $0 "\n"
            }
            next
        }
        FNR == 1 { buf = "" }
        {
            if ($0 ~ /^ok[ \t]/) {
                if ($2 in newblock) {
                    printf "%s", newblock[$2]
                    seen[$2] = 1
                } else {
                    printf "%s", buf $0 "\n"
                }
                buf = ""
            } else {
                buf = buf $0 "\n"
            }
        }
        END {
            if (buf != "") printf "%s", buf
            for (i = 1; i <= n; i++) {
                if (!(order[i] in seen)) printf "%s", newblock[order[i]]
            }
        }
    ' "$1" "$2"
}

# pkg_filter
#   Print a benchstat -filter query matching exactly the packages in $PACKAGES,
#   so a subset run does not print every benchmark in the baseline.
pkg_filter() {
    local paths q p
    paths="$(go list -f '{{.ImportPath}}' $PACKAGES 2>/dev/null || true)"
    q=""
    while IFS= read -r p; do
        [[ -z "$p" ]] && continue
        if [[ -z "$q" ]]; then q="pkg:$p"; else q="$q OR pkg:$p"; fi
    done <<< "$paths"
    printf '%s' "$q"
}

# print_scaling OUT
#   For a -cpu run, print each benchmark's ns/op at every GOMAXPROCS value as a
#   table. A column that grows with core count is a contention signal, but only
#   for parallel (b.RunParallel) benchmarks; a single-goroutine benchmark mostly
#   reflects runtime/GC effects. Go omits the -<n> suffix when n == 1, so a bare
#   name means GOMAXPROCS=1.
print_scaling() {
    awk -v cpus="$CPU" '
        BEGIN {
            nc = split(cpus, cpulist, ",")
            for (i = 1; i <= nc; i++) want[cpulist[i]] = 1
        }
        /^Benchmark/ {
            name = $1
            cpu = ""; base = name
            if (match(name, /-[0-9]+$/)) {
                cand = substr(name, RSTART + 1)
                if (cand in want) { cpu = cand; base = substr(name, 1, RSTART - 1) }
            }
            if (cpu == "") cpu = "1"
            if (!(base in first)) { first[base] = 1; order[++nb] = base }
            val[base, cpu] = $3
        }
        END {
            printf "%-52s", "benchmark (ns/op)"
            for (i = 1; i <= nc; i++) printf "%14s", "cpu=" cpulist[i]
            printf "\n"
            for (i = 1; i <= nb; i++) {
                b = order[i]
                printf "%-52s", b
                for (j = 1; j <= nc; j++) {
                    c = cpulist[j]
                    printf "%14s", ((b, c) in val) ? val[b, c] : "-"
                }
                printf "\n"
            }
        }
    ' "$1"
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
        --cpu)
            CPU="${2:?--cpu requires a list}"
            shift 2
            ;;
        --cpu=*) CPU="${1#*=}"; shift ;;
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
    OUT="${OUT:-perf/bench-update-$(date +%Y%m%d-%H%M%S).txt}"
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
[[ -n "$CPU" ]] && echo "GOMAXPROCS: $CPU"
echo "Output:     $OUT"
[[ "$UPDATE" == "false" ]] && echo "Baseline:   $BASELINE"
echo "============================================================"
echo

CPU_FLAG=""
[[ -n "$CPU" ]] && CPU_FLAG="-cpu=$CPU"

echo "== Running benchmarks =="
if ! go test -run='^$' -bench=. -benchmem -count="$COUNT" -benchtime="$BENCHTIME" $CPU_FLAG $PACKAGES > "$OUT" 2>&1; then
    echo "Error: benchmark run failed. Tail of $OUT:" >&2
    tail -n 20 "$OUT" >&2
    exit 1
fi
echo "Wrote $OUT"

if [[ "$UPDATE" == "true" ]]; then
    if [[ ! -f "$BASELINE" ]]; then
        cp "$OUT" "$BASELINE"
        echo
        echo "Baseline created: $BASELINE"
        exit 0
    fi
    merged="$(mktemp)"
    merge_baseline "$OUT" "$BASELINE" > "$merged"
    mv "$merged" "$BASELINE"
    echo
    echo "Baseline updated (merged $PACKAGES): $BASELINE"
    exit 0
fi

if [[ ! -f "$BASELINE" ]]; then
    echo "Error: baseline not found: $BASELINE" >&2
    echo "Generate one with: ./scripts/bench.sh --update" >&2
    exit 1
fi

# A -cpu run produces -<n> benchmark variants that a default baseline does not
# contain, so a benchstat comparison would be all noise. Print the scaling table
# instead (unless --update was given, which merges the variants into the baseline).
if [[ -n "$CPU" ]]; then
    echo
    echo "== Scaling: ns/op by GOMAXPROCS =="
    print_scaling "$OUT"
    exit 0
fi

FILTER="$(pkg_filter)"

echo
echo "== benchstat: $BASELINE vs $OUT =="
if [[ -n "$FILTER" ]]; then
    go tool benchstat -filter "$FILTER" "$BASELINE" "$OUT"
else
    go tool benchstat "$BASELINE" "$OUT"
fi

if [[ -n "$THRESHOLD" ]]; then
    echo
    echo "== Regressions over ${THRESHOLD}% =="
    # benchstat's CSV "vs base" column shows a signed percent only for a
    # statistically significant change; "~" means none was detected.
    if [[ -n "$FILTER" ]]; then
        csv="$(go tool benchstat -filter "$FILTER" -format csv "$BASELINE" "$OUT" 2>/dev/null)"
    else
        csv="$(go tool benchstat -format csv "$BASELINE" "$OUT" 2>/dev/null)"
    fi
    regressions="$(printf '%s\n' "$csv" | awk -F, -v thresh="$THRESHOLD" '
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
