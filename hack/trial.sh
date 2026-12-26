# Sourced by the try-*.sh scripts from the repository root, as
# trial.sh <name> <directory> <user name> <user email>. It builds rebasebot
# into a new directory, $trial, and creates a fork there with one carry that
# conflicts with upstream. The caller ends up in the fork.
mkdir -p ".scratch/$1/repo"
trial=$(mktemp -d "$PWD/.scratch/$1/repo/trial.XXXXXX")
go build -o "$trial/bin/rebasebot" ./cmd/rebasebot

unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
git init -q --template= -b upstream "$trial/$2"
cd "$trial/$2"
git config user.name "$3"
git config user.email "$4"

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
