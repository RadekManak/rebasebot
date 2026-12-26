#!/usr/bin/env bash
# check.sh [profile]: run the checks of one profile, for people and CI alike.
set -euo pipefail

usage() {
    cat <<'TEXT'
usage: hack/check.sh [full]     formatting, vet, all Go tests and the offline replay controls
       hack/check.sh quick      formatting, vet, architecture and a few tests of each layer
       hack/check.sh deep       as full, with the race detector and every crash case
       hack/check.sh corpus [--repos-dir DIR] [--repo NAME=PATH]... [--work DIR]
                                build the CLI and replay every pinned historical case

corpus needs --repos-dir or --repo. It reads those repositories, fetches nothing
and writes to --work (default .scratch/replay-corpus in this checkout).
hack/replay-corpus/README.md lists the repositories.

Set REBASEBOT_AWS_REPO to a clone of openshift/cloud-provider-aws to include
TestAWSHistory. Every skipped Go test is listed. A profile fails when a test
that it needs is skipped or missing.

Exit status: 0 all checks passed, 1 a check failed, 2 wrong usage.
TEXT
}

wrong() {
    echo "check.sh: $*" >&2
    usage >&2
    exit 2
}

caller=$PWD
profile=${1-full}
[ $# = 0 ] || shift
sources=() work=()
case $profile in
-h | --help | help) usage; exit ;;
quick | full | deep) [ $# = 0 ] || wrong "$profile takes no arguments, got: $*" ;;
corpus)
    absolute() { case $1 in /*) echo "$1" ;; *) echo "$caller/$1" ;; esac; }
    while [ $# -gt 0 ]; do
        case $1 in
        --repos-dir | --repo | --work) [ -n "${2-}" ] || wrong "$1 needs a value" ;;
        *) wrong "unknown argument for corpus: $1" ;;
        esac
        case $1 in
        --repos-dir) sources+=(--repos-dir "$(absolute "$2")") ;;
        --work) work=(--work "$(absolute "$2")") ;;
        --repo)
            [[ $2 == ?*=?* ]] || wrong "--repo $2: want NAME=PATH"
            sources+=(--repo "${2%%=*}=$(absolute "${2#*=}")") ;;
        esac
        shift 2
    done
    [ ${#sources[@]} -gt 0 ] || wrong "corpus needs --repos-dir DIR or --repo NAME=PATH" ;;
*) wrong "unknown profile: $profile" ;;
esac

cd "$(dirname "$0")/.."
step=setup
mkdir -p .scratch
tmp=$(mktemp -d .scratch/check.XXXXXX)
finish() {
    status=$?
    rm -rf "$tmp"
    [ $status = 0 ] || echo "check.sh: $profile failed at: $step" >&2
}
trap finish EXIT

begin() {
    step=$1
    echo "== $step"
}

need() {
    for tool; do
        command -v "$tool" >/dev/null || { echo "check.sh: $tool is not installed" >&2; exit 1; }
    done
}

lint() {
    begin gofmt
    local files
    files=$(gofmt -l ./*.go ./*/)
    [ -z "$files" ] || { printf 'run gofmt -w on:\n%s\n' "$files" >&2; exit 1; }
    begin 'go vet'
    go vet ./...
}

# tests <optional skips> <required tests> <go test argument>...
# The flags given here win over GOFLAGS. Go cannot see that a test depends on
# the installed Git or on a repository outside the module, so nothing is cached.
tests() {
    local optional=$1 required=$2
    shift 2
    begin 'go test'
    go build -o "$tmp/testreport" ./hack/testreport
    go test -json -count=1 -short=false -skip= "$@" | "$tmp/testreport" -optional "$optional" -require "$required"
}

controls() {
    begin 'replay controls'
    python3 hack/replay-corpus/replaycheck.py controls safety attribution runner
}

# These variables change which cases the tests run. The profile decides that.
unset REBASEBOT_CRASHES REBASEBOT_SEED REBASEBOT_HISTORIES REBASEBOT_PUBLISHING
unset REBASEBOT_REPLAY_FUZZ REBASEBOT_REPLAY_SEED MARKER_MERGES

# What may be skipped: a test of a clone that nobody configured, one that root
# cannot run, and random cases on which Git itself crashes.
optional='TestAWSHistory|TestFailedWriteKeepsTheSession|TestReuseMatchesFullRunOnRandomCarries/rounds/[0-9]+'

need go git
case $profile in
quick)
    focus=(
        TestArchitecture TestArchitectureNamesEachViolation TestSummarize
        TestVerifyImportsThePathMatcher TestCarryEditMissingFromTheReplayIsFlagged
        TestUpstreamLinesAreCheckedWhereUpstreamChangedThem
        TestPreviousSync TestAppliedReadsEmptyCarries
        TestUpdateTreeMatchesGit TestRunWithPrefixMatchesFullRun
        TestParseFailsClosed TestReferences TestReadmeListsTheSettings
        TestCleanSyncAcrossARenameHasNoFlags TestLossAcrossARenameIsFlagged
        TestHelpListsEveryCommand
    )
    names=$(IFS='|' && echo "${focus[*]}")
    lint
    tests '' "${names//|/,}" -run "^($names)\$" ./...
    ;;
full)
    need python3
    lint
    controls
    tests "$optional|TestCrashRecovery/.+" '' -run . -timeout 30m ./...
    ;;
deep)
    need python3
    lint
    controls
    REBASEBOT_CRASHES=all tests "$optional" TestCrashRecovery,TestGeneratedHistories,TestPublishing \
        -run . -race -timeout 2h ./...
    ;;
corpus)
    need python3
    begin 'go build'
    go build -o "$tmp/rebasebot" ./cmd/rebasebot
    begin 'pinned historical cases'
    python3 hack/replay-corpus/replaycheck.py "${sources[@]}" "${work[@]}" run --bin "$tmp/rebasebot"
    ;;
esac
echo "check.sh: $profile passed"
