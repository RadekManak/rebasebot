#!/usr/bin/env bash
set -euo pipefail

usage() {
    cat <<'TEXT'
usage: hack/budget.sh BASE_REV

Compare current production Go files against BASE_REV and reject new or
worsening complexity budget violations.

Exit status: 0 within budget, 1 violation or error, 2 wrong usage.
TEXT
}

if [[ $# -eq 1 && ( $1 == -h || $1 == --help ) ]]; then
    usage
    exit 0
fi
if [[ $# -ne 1 || -z $1 ]]; then
    echo "budget.sh: expected BASE_REV" >&2
    usage >&2
    exit 2
fi

root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

GOWORK=off go build -C "$root" -o "$tmp/budget" ./hack/budget
"$tmp/budget" "$1"
