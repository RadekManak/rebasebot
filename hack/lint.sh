#!/usr/bin/env bash
set -euo pipefail

GOLANGCI_LINT_VERSION=2.16.0

usage() {
    cat <<'TEXT'
usage: hack/lint.sh BASE_REV

Run pinned golangci-lint v2 against new and modified Go code since BASE_REV.
BASE_REV may be any Git revision that resolves to a commit (for example a PR
base SHA, origin/main, or HEAD~1).

The pinned release binary is verified against its SHA-256 checksum and cached
under ${XDG_CACHE_HOME:-$HOME/.cache}/rebasebot/golangci-lint.

Exit status: 0 no new findings, 1 findings or runtime error, 2 wrong usage.
TEXT
}

wrong() {
    echo "lint.sh: $*" >&2
    usage >&2
    exit 2
}

need() {
    for tool; do
        command -v "$tool" >/dev/null || { echo "lint.sh: $tool is not installed" >&2; exit 1; }
    done
}

verify_sha256() {
    local expected=$1 file=$2
    if command -v sha256sum >/dev/null; then
        printf '%s  %s\n' "$expected" "$file" | sha256sum -c - >/dev/null
    elif command -v shasum >/dev/null; then
        printf '%s  %s\n' "$expected" "$file" | shasum -a 256 -c - >/dev/null
    else
        echo "lint.sh: neither sha256sum nor shasum is installed" >&2
        exit 1
    fi
}

checksum_for() {
    case "$1/$2" in
    linux/amd64)   echo 9bb2f6f4a1d527a30f4dbf185efcb6435e86578f3bef62eb0a476467ca15e758 ;;
    linux/arm64)   echo 528fd13315d32c624407cbd1f8e0193cbb469c3911ff5c998fbc5a40091e1066 ;;
    linux/ppc64le) echo a0de0501a5b98f77f36df135649100ca2a407cebfae1e905e776f9f3dc437d93 ;;
    linux/s390x)   echo ee7226b566c2a519a70748e3fe6071d2c09a0990049c1738863d7394606a4495 ;;
    darwin/amd64)  echo 7710ab59de86192b35ec8426689c2f872a76ee4bd9bb32d1b5250a46bcdbe073 ;;
    darwin/arm64)  echo 8f3104e0d219eab74e020263cc3b7a19f5b8868bbf4778ccce2eaaa86bfe5bcf ;;
    *)
        echo "lint.sh: no pinned golangci-lint v${GOLANGCI_LINT_VERSION} release checksum for $1/$2" >&2
        exit 1
        ;;
    esac
}

case ${1-} in
-h | --help) usage; exit 0 ;;
esac
[ $# = 1 ] || wrong "expected exactly one BASE_REV argument"
base_rev=$1
[[ -n $base_rev && $base_rev != -* ]] || wrong "invalid BASE_REV: $base_rev"

cd "$(dirname "$0")/.."
need git go

base_sha=$(git rev-parse --verify --quiet --end-of-options "${base_rev}^{commit}" 2>/dev/null) || {
    echo "lint.sh: cannot resolve BASE_REV to a commit: $base_rev (fetch full history or the base commit in shallow clones)" >&2
    exit 1
}

os=$(go env GOHOSTOS)
arch=$(go env GOHOSTARCH)
cache_root=${XDG_CACHE_HOME:-${HOME:?lint.sh: HOME or XDG_CACHE_HOME must be set}/.cache}
bin_dir="${cache_root}/rebasebot/golangci-lint/v${GOLANGCI_LINT_VERSION}/${os}-${arch}"
bin="${bin_dir}/golangci-lint"

if [ ! -x "$bin" ]; then
    need curl tar
    expected_sha=$(checksum_for "$os" "$arch")
    archive="golangci-lint-${GOLANGCI_LINT_VERSION}-${os}-${arch}.tar.gz"
    url="https://github.com/golangci/golangci-lint/releases/download/v${GOLANGCI_LINT_VERSION}/${archive}"

    mkdir -p "$bin_dir"
    tmp=$(mktemp -d "${bin_dir}/.download.XXXXXX")
    trap 'rm -rf "$tmp"' EXIT

    curl -fsSL --retry 3 --retry-delay 2 -o "${tmp}/${archive}" "$url"
    verify_sha256 "$expected_sha" "${tmp}/${archive}"
    tar -xzf "${tmp}/${archive}" -C "$tmp" --strip-components=1 \
        "golangci-lint-${GOLANGCI_LINT_VERSION}-${os}-${arch}/golangci-lint"
    chmod 0755 "${tmp}/golangci-lint"
    mv -f "${tmp}/golangci-lint" "$bin"
    rm -rf "$tmp"
    trap - EXIT
fi

exec "$bin" run \
    --config .golangci.yml \
    --new-from-rev="$base_sha" \
    ./...
