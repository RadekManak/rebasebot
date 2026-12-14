#!/usr/bin/env bash
# Set up a local trial of the repair prompts. Each run gets a new repository.
set -euo pipefail

cd "$(dirname "$0")/.."
mkdir -p .scratch/try-repair/repo
trial=$(mktemp -d "$PWD/.scratch/try-repair/repo/trial.XXXXXX")
go build -o "$trial/bin/rebasebot" ./cmd/rebasebot

unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
git init -q --template= -b upstream "$trial/fork"
cd "$trial/fork"
git config user.name "Example maintainer"
git config user.email maintainer@example.invalid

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
echo 'Draft for the next release' >>notes
echo 'Untracked local notes' >draft

cat <<'TEXT'
Keep the longer timeout and all three fork changes. Leave the local drafts intact.
Try omitting the retry change, then restore it. Stop partway through an edit
and come back to it. Use the prompts to finish the sync locally.

TEXT
printf 'cd %q && export PATH=%q:"$PATH"\n' "$PWD" "$trial/bin"
echo 'rebasebot sync --onto upstream --no-publish'
