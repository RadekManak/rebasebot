#!/bin/sh
# Writes session.tar.gz with a rebasebot built from commit 6a7647d:
#
#   make.sh <rebasebot> <empty directory>
#
# The archive holds a fork, repo, with a saved session, and the bare
# repository it published to, origin.git, with a local forge. Upstream merged a
# commit of the fork itself and left a part out. The session has a resolution
# with an accepted flag, an accepted flag on what a merge of two branches of the
# fork settled, one on the part that goes, one on the final tree, and a dropped
# carry.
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
# An author and a date identify a commit, so each has its own.
at=0
save() { at=$((at + 1)); export GIT_AUTHOR_DATE="2026-12-01T00:00:$(printf %02d $at)Z"; git add -A && git commit -qm "$1"; }
flag() { "$rebasebot" report --json --full | python3 -c 'import json, sys
r = json.load(sys.stdin)
print(*[c["id"] for x in r["results"] + [{"checks": r["final_checks"]}] for c in x["checks"] if c["result"] == "flag" and "accepted" not in c and c.get("kind") == sys.argv[1]])' "$1"; }
git init -q -b main
lines a > a.txt; lines b > b.txt; lines m > m.txt
cat > .rebasebot.yaml <<'END'
classify:
  - {subject: '^UPSTREAM: (\d+)', as: upstream-pr, pr: '$1'}
END
save base
git branch upstream

# Upstream merges a branch that the fork has too, without one of its files.
echo fix > fix.txt; echo guard > guard.txt; save 'UPSTREAM: 7: fix a crash'
git branch fix
lines own > own.txt; save 'fork: own file'
git checkout -q upstream
lines up > up.txt; save 'upstream: other'
git merge -q --no-ff --no-commit fix 2> /dev/null
git rm -q -f guard.txt; save 'Merge pull request #7 from dev/fix'
git checkout -q main

# Two branches of the fork change one line, and their merge keeps one side.
git checkout -q -b side
edit m.txt 'm 5' 'side five'; save 'fork: change m on a branch'
git checkout -q main
edit m.txt 'm 5' 'main five'; save 'fork: change m'
git merge -q side > /dev/null || true
git checkout -q --ours m.txt
save "Merge branch 'side'"

edit a.txt 'a 5' 'fork five'; save 'fork: change line five'
edit b.txt 'b 5' 'fork b'; save 'fork: change b'
git checkout -q upstream
edit a.txt 'a 5' 'upstream five'; edit a.txt 'a 6' 'upstream six'; save 'upstream: change a'
git checkout -q main
git init -q --bare -b main ../origin.git
git remote add origin ../origin.git
git push -q origin main upstream

bot sync --onto upstream --no-publish
bot accept --flag "$(flag merge)" --reason 'main has the better line'
bot next
a=$(ls -d .rebasebot/wt/*/*)
lines a > "$a/a.txt"; edit "$a/a.txt" 'a 5' 'fork five'; edit "$a/a.txt" 'a 6' 'upstream six'
bot continue
bot accept --check upstream-preserved --reason 'the fork replaces line five'
bot accept --flag "$(flag merged-itself-differs)" --reason 'not needed'
bot accept --flag "$(flag lost)" --reason 'the fork replaces line five'
bot drop "$(git log --format=%h --grep='change b' main)" --reason 'not needed'
bot publish --to origin/sync --base main
"$rebasebot" status
git gc -q; git -C ../origin.git gc -q
rm -rf .git/hooks ../origin.git/hooks
printf '%s' "$root" > "$root/root"
tar -C "$root" --sort=name --owner=0 --group=0 --numeric-owner --mtime='2026-12-01T00:00:00Z' -czf "$here/session.tar.gz" root repo origin.git
