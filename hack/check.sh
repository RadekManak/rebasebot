#!/usr/bin/env bash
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
absolute() { case $1 in /*) echo "$1" ;; *) echo "$caller/$1" ;; esac; }
profile=${1-full}
[ $# = 0 ] || shift
sources=() work=()
case $profile in
-h | --help | help) usage; exit ;;
quick | full | deep) [ $# = 0 ] || wrong "$profile takes no arguments, got: $*" ;;
corpus)
    while [ $# -gt 0 ]; do
        case $1 in
        -h | --help) usage; exit ;;
        --repos-dir | --repo | --work) [[ -n ${2-} && $2 != --* ]] || wrong "$1 needs a value" ;;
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

join_by() {
    local IFS=$1
    shift
    printf '%s' "$*"
}

unset REBASEBOT_CRASHES REBASEBOT_SEED REBASEBOT_HISTORIES REBASEBOT_PUBLISHING
unset REBASEBOT_REPLAY_FUZZ REBASEBOT_REPLAY_SEED MARKER_MERGES REBASEBOT_KEEP

need go git
mod=github.com/openshift-eng/rebasebot
engine=$mod/internal/engine

allowed_skips=(
    "\Q$mod/internal/replay:TestReuseMatchesFullRunOnRandomCarries/rounds/\E[0-9]+"
)
if [[ -z ${REBASEBOT_AWS_REPO:-} ]]; then
    allowed_skips+=("\Q$mod/cmd/rebasebot:TestAWSHistory\E")
else
    REBASEBOT_AWS_REPO=$(absolute "$REBASEBOT_AWS_REPO")
fi
if (( EUID == 0 )); then
    allowed_skips+=("\Q$engine:TestFailedWriteKeepsTheSession\E")
fi

focus=(
    "$mod:TestArchitecture"
    "$mod:TestArchitectureNamesEachViolation"
    "$mod/hack/budget:TestBudget"
    "$mod/hack/budget:TestBudgetLimits"
    "$mod/hack/budget:TestBudgetGit"
    "$mod/hack/testreport:TestSummarize"
    "$mod/hack/testreport:TestSummarizeRefusesOutputThatStops"
    "$mod/hack/testreport:TestCheckProfiles"
    "$mod/internal/verify:TestVerifyImportsThePathMatcher"
    "$mod/internal/verify:TestCarryEditMissingFromTheReplayIsFlagged"
    "$mod/internal/verify:TestUpstreamLinesAreCheckedWhereUpstreamChangedThem"
    "$mod/internal/plan:TestPreviousSync"
    "$mod/internal/plan:TestAppliedReadsEmptyCarries"
    "$mod/internal/replay:TestUpdateTreeMatchesGit"
    "$mod/internal/replay:TestRunWithPrefixMatchesFullRun"
    "$mod/internal/policy:TestParseFailsClosed"
    "$mod/internal/policy:TestReferences"
    "$mod/internal/policy:TestReadmeListsTheSettings"
    "$engine:TestCleanSyncAcrossARenameHasNoFlags"
    "$engine:TestLossAcrossARenameIsFlagged"
    "$mod/cmd/rebasebot:TestHelpListsEveryCommand"
    "$mod/cmd/rebasebot:TestSyncFirstRunReplaysCleanCarries"
)
short_crashes=(
    first_sync next next_from_pool next_--reset continue drop arrange verify
    publish_over_an_older_session resume_in_a_fresh_clone
)
extended_crashes=(
    sync_again_with_a_decision stopping_replay continue_with_a_finding
    continue_past_the_last_stop accept undo_a_drop publish resume_onto_a_newer_upstream
)
crash=$engine:TestCrashRecovery
required=("${focus[@]}")

case $profile in
quick)
    lint
    names=$(join_by '|' "${focus[@]#*:}")
    tests '' "$(join_by ',' "${required[@]}")" -run "^($names)\$" ./...
    ;;
full | deep)
    need python3
    lint
    controls
    required+=(
        "$crash" "${short_crashes[@]/#/$crash/}"
        "$engine:TestGeneratedHistories"
        "$engine:TestGeneratedVendoredMerges"
        "$engine:TestPublishing"
        "$engine:TestGeneratedHistories/seeds/"{1..60}
        "$engine:TestGeneratedVendoredMerges/"{0..23}
        "$engine:TestPublishing/seeds/"{1..10}
    )
    if [[ -n ${REBASEBOT_AWS_REPO:-} ]]; then
        required+=("$mod/cmd/rebasebot:TestAWSHistory")
    fi
    if [[ $profile == deep ]]; then
        export REBASEBOT_CRASHES=all
        required+=("${extended_crashes[@]/#/$crash/}")
        tests "$(join_by '|' "${allowed_skips[@]}")" "$(join_by ',' "${required[@]}")" -run . -race -timeout 2h ./...
    else
        for id in "${extended_crashes[@]}"; do
            allowed_skips+=("\Q$crash/$id\E")
        done
        tests "$(join_by '|' "${allowed_skips[@]}")" "$(join_by ',' "${required[@]}")" -run . -timeout 30m ./...
    fi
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
