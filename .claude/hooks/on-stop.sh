#!/usr/bin/env bash
# Stop hook: run scripts/check.sh before Claude finishes a turn, so the
# pre-PR checks do not depend on Claude remembering them after a compaction.
#
# - Runs in Claude Code on the web (CLAUDE_CODE_REMOTE=true), where the
#   container is disposable. Locally it runs only when AKF_CLAUDE_STOP_CHECK=1,
#   because hooks run outside the sandbox and check.sh may start Docker.
# - Does nothing when the working tree matches the last state that passed, so
#   a turn that only answers a question costs nothing.
# - Exit 2 sends the failure (on stderr) back to Claude to fix. After three
#   failures on the same state of the tree it lets Claude stop, so a check that cannot pass
#   here (no database, no network) does not hold the session; Claude must then
#   say which check failed.
set -u

if [ "${CLAUDE_CODE_REMOTE:-}" != "true" ] && [ "${AKF_CLAUDE_STOP_CHECK:-}" != 1 ]; then
	exit 0
fi

cd "${CLAUDE_PROJECT_DIR:-.}" || exit 2
input=$(cat)
session=$(jq -r '.session_id // "default"' <<<"$input" 2>/dev/null || echo default)
session=${session//[^A-Za-z0-9_-]/_}

git_dir=$(git rev-parse --absolute-git-dir 2>/dev/null) || exit 0
state_dir="$git_dir/claude-stop-check"
mkdir -p "$state_dir"

# A fingerprint of everything check.sh would look at: HEAD, the diff from it
# and the untracked files.
fingerprint=$({
	git rev-parse HEAD
	git diff --binary HEAD
	git ls-files --others --exclude-standard -z | xargs -0 -r sha256sum
} 2>/dev/null | sha256sum | cut -d' ' -f1)

if [ -f "$state_dir/passed" ] && [ "$(cat "$state_dir/passed")" = "$fingerprint" ]; then
	exit 0
fi

# Three tries per state of the tree: a new edit gets a fresh count. The try
# is counted before the run, so a run the hook timeout kills still counts.
tries_file="$state_dir/$session.tries"
tries=0
if [ -f "$tries_file" ] && [ "$(sed -n 1p "$tries_file")" = "$fingerprint" ]; then
	tries=$(sed -n 2p "$tries_file")
fi
if [ "$tries" -ge 3 ]; then
	exit 0
fi
printf '%s\n%s\n' "$fingerprint" $((tries + 1)) >"$tries_file"

log="$state_dir/last.log"
if scripts/check.sh >"$log" 2>&1; then
	echo "$fingerprint" >"$state_dir/passed"
	rm -f "$tries_file"
	exit 0
fi

{
	echo "scripts/check.sh failed (attempt $((tries + 1)) of 3). Fix it before you finish, or say which check cannot pass here and why. Last lines of $log:"
	tail -n 60 "$log"
	echo "Checks failed"
} >&2
exit 2
