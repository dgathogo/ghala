#!/usr/bin/env bash
set -euo pipefail

# ZenithDB active fuzz runner.
#
# Usage:
#   ./scripts/fuzz.sh [options] [fuzztime] [filter]
#
# Options:
#   -t, --fuzztime DUR   Duration per fuzz target (default: 30s)
#   -p, --filter PAT     Run only targets where package or target name matches PAT
#       --race           Enable Go's race detector (-race) during fuzzing
#       --fail-fast      Stop immediately on the first failing target
#   -h, --help           Show this help
#
# Positional arguments [fuzztime] [filter] are supported for backward compatibility.
# Newly discovered crashers are written to testdata/fuzz/<Target>/ and should
# be inspected and committed alongside their fix.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

FUZZTIME="30s"
FILTER=""
RACE_FLAG=""
FAIL_FAST="false"

usage() {
    awk 'NR <= 2 { next }
         /^#/ { started = 1; sub(/^# ?/, ""); print; next }
         started { exit }
         { next }' "${BASH_SOURCE[0]}"
}

pos_args=()
while [[ $# -gt 0 ]]; do
    case "$1" in
        -t|--fuzztime)
            FUZZTIME="${2:?--fuzztime requires a duration}"
            shift 2
            ;;
        --fuzztime=*) FUZZTIME="${1#*=}"; shift ;;
        -p|--filter)
            FILTER="${2:?--filter requires a pattern}"
            shift 2
            ;;
        --filter=*) FILTER="${1#*=}"; shift ;;
        --race)
            RACE_FLAG="-race"
            shift
            ;;
        --fail-fast)
            FAIL_FAST="true"
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        --)
            shift
            pos_args+=("$@")
            break
            ;;
        -*)
            echo "Error: unknown option: $1" >&2
            usage >&2
            exit 1
            ;;
        *)
            pos_args+=("$1")
            shift
            ;;
    esac
done

if [[ ${#pos_args[@]} -ge 1 ]]; then
    FUZZTIME="${pos_args[0]}"
fi
if [[ ${#pos_args[@]} -ge 2 ]]; then
    FILTER="${pos_args[1]}"
fi

echo "============================================================"
echo " ZenithDB Fuzz Runner"
echo "============================================================"
echo "Fuzztime:   $FUZZTIME per target"
echo "Filter:     ${FILTER:-<all targets>}"
echo "Race:       $([[ -n "$RACE_FLAG" ]] && echo enabled || echo disabled)"
echo "Fail-fast:  $FAIL_FAST"
echo "============================================================"
echo

ran=0
failures=0
summary_rows=()

tmp_out="$(mktemp)"
trap 'rm -f "$tmp_out"' EXIT

for pkg in $(go list ./...); do
    targets="$(go test -list '^Fuzz' "$pkg" 2>/dev/null | grep '^Fuzz' || true)"
    [[ -z "$targets" ]] && continue

    short_pkg="${pkg#github.com/dgathogo/zenithdb/}"
    if [[ "$pkg" == "github.com/dgathogo/zenithdb" ]]; then
        short_pkg="."
    fi

    for target in $targets; do
        if [[ -n "$FILTER" ]] && [[ "$pkg" != *"$FILTER"* ]] && [[ "$target" != *"$FILTER"* ]]; then
            continue
        fi

        ran=$((ran + 1))
        echo "== fuzzing $target ($short_pkg) for $FUZZTIME =="

        status="PASS"
        if go test -run='^$' $RACE_FLAG -fuzz="^${target}\$" -fuzztime="$FUZZTIME" "$pkg" 2>&1 | tee "$tmp_out"; then
            echo "   PASS $target"
        else
            status="FAIL"
            failures=$((failures + 1))
            echo "   FAIL $target"
        fi

        # Parse final Go fuzz stats line:
        # fuzz: elapsed: 5s, execs: 129266 (25671/sec), new interesting: 66 (total: 148)
        stats_line="$(grep -E '^fuzz: elapsed: .*execs:' "$tmp_out" | tail -n 1 || true)"
        execs="-"
        rate="-"
        interesting="-"
        if [[ -n "$stats_line" ]]; then
            # Check earlier non-zero rate line if the final 0/sec summary omitted rate.
            last_nonzero="$(grep -E '^fuzz: elapsed: .*execs: [0-9]+ \([1-9][0-9]*/sec\)' "$tmp_out" | tail -n 1 || true)"
            execs="$(printf '%s' "$stats_line" | sed -E 's/.*execs: ([0-9]+).*/\1/')"
            if [[ -n "$last_nonzero" ]]; then
                rate="$(printf '%s' "$last_nonzero" | sed -E 's/.*execs: [0-9]+ \(([^)]+)\).*/\1/')"
            else
                rate="$(printf '%s' "$stats_line" | sed -E 's/.*execs: [0-9]+ \(([^)]+)\).*/\1/')"
            fi
            interesting="$(printf '%s' "$stats_line" | sed -E 's/.*new interesting: ([0-9]+) \(total: ([0-9]+)\).*/+\1 (\2)/')"
            [[ "$interesting" == "$stats_line" ]] && interesting="-"
        fi

        summary_rows+=("$target|$short_pkg|$status|$execs|$rate|$interesting")
        echo

        if [[ "$status" == "FAIL" && "$FAIL_FAST" == "true" ]]; then
            break 2
        fi
    done
done

echo "============================================================"
echo " Summary ($ran target(s), $failures failure(s))"
echo "============================================================"
if [[ ${#summary_rows[@]} -gt 0 ]]; then
    printf "%-28s %-20s %-6s %10s %13s %14s\n" "TARGET" "PACKAGE" "STATUS" "EXECS" "RATE" "NEW (TOTAL)"
    for row in "${summary_rows[@]}"; do
        IFS='|' read -r t p st ex rt ni <<< "$row"
        printf "%-28s %-20s %-6s %10s %13s %14s\n" "$t" "$p" "$st" "$ex" "$rt" "$ni"
    done
    echo
fi

if [[ "$failures" -gt 0 ]]; then
    exit 1
fi
