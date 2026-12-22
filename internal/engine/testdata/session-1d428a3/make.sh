#!/bin/sh
# Writes session.tar.gz with a rebasebot built from commit 1d428a3:
#
#   make.sh <rebasebot> <empty directory>
#
# The archive holds a fork, repo, with a saved session, and the bare
# repository it published to, origin.git, with a local forge. The session
# has a resolution with an accepted flag, a dropped carry, a carry that still
# conflicts and an open repair of it with an edit that is not saved.
set -eu
rebasebot=$1 root=$2 here=$(cd "$(dirname "$0")" && pwd)
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 LC_ALL=C TZ=UTC \
	GIT_AUTHOR_NAME=Dev GIT_AUTHOR_EMAIL=dev@example.com GIT_COMMITTER_NAME=Dev GIT_COMMITTER_EMAIL=dev@example.com \
	GIT_AUTHOR_DATE='2026-12-01T00:00:00Z' GIT_COMMITTER_DATE='2026-12-01T00:00:00Z'
mkdir "$root/repo" && cd "$root/repo"
lines() { i=1; while [ $i -le 30 ]; do echo "$1 $i"; i=$((i + 1)); done; }
edit() { sed -i "s/^$2\$/$3/" "$1"; }
# Exit 2 and 3 say that the session needs work.
bot() { "$rebasebot" "$@" > /dev/null || [ $? -ge 2 ]; }
save() { git add -A && git commit -qm "$1"; }
git init -q -b main
lines a > a.txt; lines b > b.txt; lines c > c.txt; save base
git branch upstream
edit a.txt 'a 5' 'fork five'; save 'fork: change line five'
edit b.txt 'b 5' 'fork b'; save 'fork: change b'
edit c.txt 'c 5' 'fork c'; save 'fork: change c'
git checkout -q upstream
edit a.txt 'a 5' 'upstream five'; edit a.txt 'a 6' 'upstream six'; edit c.txt 'c 5' 'upstream c'; save 'upstream: change a and c'
git checkout -q main
git init -q --bare -b main ../origin.git
git remote add origin ../origin.git
git push -q origin main upstream

bot sync --onto upstream --no-publish
bot next
a=$(ls -d .rebasebot/wt/*/*)
lines a > "$a/a.txt"; edit "$a/a.txt" 'a 5' 'fork five'; edit "$a/a.txt" 'a 6' 'upstream six'
bot continue
bot accept --check upstream-preserved --reason 'the fork replaces line five'
bot drop "$(git log --format=%h --grep='change b' main)" --reason 'not needed'
bot publish --to origin/sync --base main
bot next
c=$(ls -d .rebasebot/wt/*/*)
lines c > "$c/c.txt"; edit "$c/c.txt" 'c 5' 'upstream c, fork c'
"$rebasebot" status
git gc -q; git -C ../origin.git gc -q
rm -rf .git/hooks ../origin.git/hooks
printf '%s' "$root" > "$root/root"
tar -C "$root" --sort=name --owner=0 --group=0 --numeric-owner --mtime='2026-12-01T00:00:00Z' -czf "$here/session.tar.gz" root repo origin.git
