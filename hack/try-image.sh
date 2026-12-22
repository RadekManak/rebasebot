#!/usr/bin/env bash
# try-image.sh <image>: sync a small Go fork inside the image, the way a
# locked-down cluster runs it: a random user, no capabilities, a read-only
# root and no network. The fork's regenerate and verify commands use make
# and Go, its analyze command Python, and the PR goes to a local forge.
set -euo pipefail
[ $# = 1 ] || { echo "usage: hack/try-image.sh <image>" >&2; exit 2; }
cd "$(dirname "$0")/.."

exec "${CONTAINER_TOOL:-podman}" run --rm -i --network none --read-only \
    --user "$((10000 + RANDOM)):0" --cap-drop all --security-opt no-new-privileges \
    --tmpfs /tmp:mode=1777,exec --tmpfs /working:mode=1777,exec --tmpfs /home/rebasebot:mode=1777,exec \
    -e ANALYZER="$(<docs/examples/shared-files)" --entrypoint bash "$1" -euo pipefail -s <<'INSIDE'
echo "Running as $(id) with $(git version) and $(go version)"
rebasebot version
git config --global user.name "Example CI"
git config --global user.email ci@example.invalid
git config --global init.defaultBranch main

git init -q --bare /working/fork.git
git init -q /working/ci
cd /working/ci
git remote add origin /working/fork.git
mkdir hack kinds
cat > go.mod <<'GO'
module example.invalid/kinds

go 1.27.0
GO
cat > Makefile <<'MAKE'
.PHONY: generate test
generate:
	go run ./hack > kinds/zz_generated.go
test:
	go vet ./...
	go test ./...
MAKE
cat > hack/main.go <<'GO'
// Command hack prints the Go list of the names in kinds/kinds.txt.
package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	b, err := os.ReadFile("kinds/kinds.txt")
	if err != nil {
		panic(err)
	}
	names := strings.Fields(string(b))
	fmt.Printf("package kinds\n\n// All holds %d kinds.\nvar All = %#v\n", len(names), names)
}
GO
cat > kinds/kinds_test.go <<'GO'
package kinds

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestGenerated(t *testing.T) {
	b, _ := os.ReadFile("kinds.txt")
	if want := strings.Fields(string(b)); !slices.Equal(All, want) {
		t.Fatalf("generated %v, kinds.txt lists %v", All, want)
	}
}
GO
printf '%s\n' Server Gateway Route Policy Tool > kinds/kinds.txt
make -s generate
git add .
git commit -qm 'List the kinds'
git branch upstream

printf '%s\n' "$ANALYZER" > hack/shared-files
chmod +x hack/shared-files
cat > .rebasebot.yaml <<'YAML'
rules:
  - {paths: [kinds/zz_generated.go], as: generated}
regenerate:
  run: make generate
  outputs: [kinds/zz_generated.go]
verify:
  - make test
analyze: ./hack/shared-files
YAML
git add .
git commit -qm 'UPSTREAM: <carry>: configure rebasebot'
echo Console >> kinds/kinds.txt
make -s generate
git commit -qam 'UPSTREAM: <carry>: add the Console kind'

git switch -q upstream
sed -i '1i Catalog' kinds/kinds.txt
make -s generate
git commit -qam 'Add the Catalog kind'
git switch -q main
git push -q origin main upstream
git fetch -q origin

rebasebot sync --onto origin/upstream --to origin/rebase-main --exit-code \
    --notify 'rebasebot-notify-slack --dry-run --on ready'
rebasebot verify --regenerate > /tmp/verify.txt || { cat /tmp/verify.txt; exit 1; }
echo
echo "The PR branch holds:"
git --git-dir /working/fork.git log --oneline --first-parent -5 rebase-main
git --git-dir /working/fork.git show rebase-main:kinds/zz_generated.go | grep -E 'Catalog.*Console'
echo
echo "The PR says:"
cat /working/fork.git/rebasebot-forge/pulls/1.md
if touch /usr/x 2>/dev/null; then echo "the root is writable" >&2; exit 1; fi
INSIDE
