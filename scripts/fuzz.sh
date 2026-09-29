#!/usr/bin/env bash
set -euo pipefail

# Usage: ./scripts/fuzz.sh [fuzztime] [package-filter]
# Examples:
#   ./scripts/fuzz.sh                 # 30s per target, every target
#   ./scripts/fuzz.sh 60s             # 60s per target
#   ./scripts/fuzz.sh 60s prql        # only targets in packages matching "prql"
#
# Runs every Fuzz* target in the module for the given duration. Newly discovered
# crashers are written to testdata/fuzz/<Target>/ and should be committed as
# regression corpus. Corpus-only verification (no fuzzing) is what `go test ./...`
# already does in CI.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

FUZZTIME="${1:-30s}"
FILTER="${2:-}"

echo "============================================================"
echo " ZenithDB Fuzz Runner"
echo "============================================================"
echo "Fuzztime: $FUZZTIME per target"
echo "Filter:   ${FILTER:-<all packages>}"
echo "============================================================"
echo

ran=0
failures=0

for pkg in $(go list ./...); do
    if [ -n "$FILTER" ] && [[ "$pkg" != *"$FILTER"* ]]; then
        continue
    fi

    targets="$(go test -list '^Fuzz' "$pkg" 2>/dev/null | grep '^Fuzz' || true)"
    [ -z "$targets" ] && continue

    for target in $targets; do
        ran=$((ran + 1))
        echo "== fuzzing $target ($pkg) for $FUZZTIME =="
        if go test -run='^$' -fuzz="^${target}$" -fuzztime="$FUZZTIME" "$pkg"; then
            echo "   PASS $target"
        else
            echo "   FAIL $target"
            failures=$((failures + 1))
        fi
        echo
    done
done

echo "============================================================"
echo " Fuzzed $ran target(s); $failures failure(s)"
echo "============================================================"

if [ "$failures" -gt 0 ]; then
    exit 1
fi
