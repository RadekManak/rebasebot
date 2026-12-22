#!/usr/bin/env bash
# release.sh <empty dir>: build the release of HEAD, one archive for each
# platform and SHA256SUMS. The same commit gives the same bytes. It needs
# Go 1.21 or later, and uploads nothing.
set -euo pipefail
[ $# = 1 ] || { echo "usage: hack/release.sh <empty dir>" >&2; exit 2; }
mkdir -p "$1"
out=$(cd "$1" && pwd)
[ -z "$(ls -A "$out")" ] || { echo "release.sh: $out is not empty" >&2; exit 1; }
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
commit=$(git -C "$root" rev-parse HEAD)
tmp=$(mktemp -d)
trap 'chmod -R u+w "$tmp"; rm -rf "$tmp"' EXIT

# A clone holds only what is committed, and Go records its commit and tag.
git clone -q --no-checkout "$root" "$tmp/src"
cd "$tmp/src"
git checkout -q --detach "$commit"

# Go fetches this toolchain and checks it against the Go checksum database,
# which some distributions' Go turns off.
export GOSUMDB=sum.golang.org GOPROXY=${GOPROXY:-https://proxy.golang.org,direct}
export GOTOOLCHAIN=go$(sed -n 's/^ARG GO_VERSION=//p' packaging/Containerfile)
for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
    hack/build.sh "$tmp/build" "$platform" ./cmd/...
    version=$(go version -m "$tmp/build/rebasebot" | awk '$1 == "mod" { print $3 }')
    name=rebasebot_${version}_${platform/\//_}
    mv "$tmp/build" "$tmp/$name"
    go run ./hack/archive "$tmp/$name" "$(git log -1 --format=%ct)" > "$out/$name.tar.gz"
done
cd "$out"
sha256sum rebasebot_*.tar.gz > SHA256SUMS
cat SHA256SUMS
