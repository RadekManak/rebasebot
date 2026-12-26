#!/usr/bin/env bash
# Set up a local trial of the repair prompts. Each run gets a new repository.
set -euo pipefail

cd "$(dirname "$0")/.."
. hack/trial.sh try-repair fork "Example maintainer" maintainer@example.invalid
echo 'Draft for the next release' >>notes
echo 'Untracked local notes' >draft

cat <<'TEXT'
Keep the longer timeout and all three fork changes. Leave the local drafts intact.
Try omitting the retry change, then restore it. Stop partway through an edit
and come back to it. Use the prompts to finish the sync locally.

TEXT
printf 'cd %q && export PATH=%q:"$PATH"\n' "$PWD" "$trial/bin"
echo 'rebasebot sync --onto upstream --no-publish'
