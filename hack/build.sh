#!/usr/bin/env bash
# build.sh <dir> <os>/<arch> <package>...: build static programs into <dir>,
# with the licences of the code compiled into them in <dir>/licenses. The
# same commit and Go version give the same bytes in any checkout.
set -euo pipefail
cd "$(dirname "$0")/.."
dir=$1 platform=$2
shift 2

export GOOS=${platform%/*} GOARCH=${platform#*/} CGO_ENABLED=0
export GOENV=off GOFLAGS='' GOEXPERIMENT='' GOFIPS140=off GOAMD64=v1 GOARM64=v8.0
mkdir -p "$dir"
go build -trimpath -ldflags='-s -w' -o "$dir/" "$@"

info=$(go version -m "$dir"/rebasebot*)
if ! grep -q 'vcs\.revision=' <<<"$info"; then
    echo "build.sh: Go recorded no commit; build from a clone, not a linked worktree or an archive" >&2
    exit 1
fi

copy() { # copy <directory> <name>: keep the licence files of one module
    mkdir -p "$dir/licenses/$2"
    find "$1" -maxdepth 1 -type f \( -iname 'licen[cs]e*' -o -iname 'notice*' -o -iname 'copying*' -o -iname 'patents*' \) \
        -exec install -m 0644 -t "$dir/licenses/$2" {} +
    [ -n "$(ls "$dir/licenses/$2")" ] || { echo "build.sh: $2 has no licence file" >&2; exit 1; }
}
copy . rebasebot
copy "$(go env GOROOT)" go
awk '$1 == "dep" { print $2 }' <<<"$info" | sort -u | while read -r module; do
    copy "$(go list -m -f '{{.Dir}}' "$module")" "$module"
done
