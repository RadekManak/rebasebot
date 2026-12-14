#!/usr/bin/env bash
# Set up a local trial of publishing a sync as a PR, resuming it in another
# checkout, repairing it and publishing the repair. Each run gets a new
# bare remote, a CI checkout and a maintainer checkout.
set -euo pipefail

cd "$(dirname "$0")/.."
mkdir -p .scratch/try-publish/repo
trial=$(mktemp -d "$PWD/.scratch/try-publish/repo/trial.XXXXXX")
go build -o "$trial/bin/rebasebot" ./cmd/rebasebot

unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
remote="$trial/remote.git"
git init -q --bare -b fork "$remote"

# CI holds the fork's history and upstream's newer commit.
git init -q -b upstream "$trial/ci"
cd "$trial/ci"
git config user.name "Example CI"
git config user.email ci@example.invalid
settings='service settings.ini'
printf 'timeout=5\nlog=on\nport=80\n' >"$settings"
echo 'Release checklist' >notes
git add "$settings" notes
git commit -qm 'Configure the service'
git switch -qc fork
printf 'timeout=5\nretries=3\nlog=on\nport=80\n' >"$settings"
git commit -qam 'Retry slow requests'
printf 'timeout=5\nretries=3\nlog=on\nport=8080\n' >"$settings"
git commit -qam 'Use an unprivileged port'
echo 'GET /health' >probe
git add probe
git commit -qm 'Add a health probe'
git switch -q upstream
printf 'timeout=10\nlog=on\nport=80\n' >"$settings"
git commit -qam 'Give slow requests ten seconds to finish'
git switch -q fork
git remote add origin "$remote"
git push -q origin fork upstream
git fetch -q origin

# The maintainer starts from a plain clone with no saved sessions.
git clone -q "$remote" "$trial/maintainer"
git -C "$trial/maintainer" config user.name "Example maintainer"
git -C "$trial/maintainer" config user.email maintainer@example.invalid

# A reviewer pushes a fix straight to the PR branch.
cat >"$trial/bin/reviewer-pushes-a-fix" <<SCRIPT
#!/usr/bin/env bash
set -euo pipefail
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
tmp=\$(mktemp -d "$trial/reviewer.XXXXXX")
git clone -q -b rebase-fork "$remote" "\$tmp"
cd "\$tmp"
git config user.name "Example reviewer"
git config user.email reviewer@example.invalid
echo 'debug=on' >>'$settings'
git commit -qam 'Turn on debugging'
git push -q origin rebase-fork
echo "Pushed \$(git log --oneline -1) to rebase-fork."
SCRIPT
chmod +x "$trial/bin/reviewer-pushes-a-fix"

url="local://$remote/pull/1"
cat <<TEXT
CI replays the fork onto upstream and opens a draft PR. One carry conflicts.
Pick the PR up as the maintainer, keep the longer timeout and all three fork
changes, try dropping a carry and restoring it, then publish the repair.
Optionally, push a reviewer's fix to the PR branch, see the stale lease
refused, resume, and fold the fix into the carry it belongs to.

TEXT
printf 'export PATH=%q:"$PATH"\n' "$trial/bin"
echo
echo "As CI:"
printf '  cd %q\n' "$trial/ci"
echo '  rebasebot sync --onto origin/upstream --to origin/rebase-fork'
echo
echo "As the maintainer:"
printf '  cd %q\n' "$trial/maintainer"
echo "  rebasebot resume $url"
echo '  rebasebot next --edit'
echo '  rebasebot continue'
echo '  rebasebot drop <carry> --reason "Try without it"'
echo '  rebasebot drop --undo <carry>'
echo '  rebasebot publish --dry-run'
echo '  rebasebot publish'
echo
echo "Then, optionally:"
echo '  reviewer-pushes-a-fix'
echo '  rebasebot publish'
echo "  rebasebot resume $url"
echo '  rebasebot edit <carry> --fold-in <fix>'
echo '  rebasebot continue'
echo '  rebasebot publish'
