#!/bin/sh
# A live end-to-end run against a sandbox repository the queue may write to:
# open a pull request, label it, reconcile until the queue lands it, and
# check the base holds its commit.
#
#   SANDBOX_REPOSITORY=owner/name GITHUB_TOKEN=... scripts/e2e-live.sh <binary>
#
# It runs on Actions only (.github/workflows/e2e.yml): anywhere else the
# queue leaves landing to the reconcile on Actions, so nothing would land.
#
# The sandbox needs .github/merge-queue.toml, a CI workflow its required
# checks come from (on pull_request), and branch protection or a ruleset
# requiring them, and no merge-queue workflow of its own (this script is the
# queue). The token needs contents, pull requests, issues, statuses
# and actions write on the sandbox only. SANDBOX_BASE and SANDBOX_LABEL name
# the base branch and queue label of the sandbox's configuration when they
# are not the defaults.
set -eu
binary=${1:?usage: SANDBOX_REPOSITORY=owner/name GITHUB_TOKEN=... $0 <binary>}
binary=$(cd "$(dirname "$binary")" && pwd)/$(basename "$binary")
: "${SANDBOX_REPOSITORY:?}" "${GITHUB_TOKEN:?}"
if [ "${GITHUB_ACTIONS:-}" != true ]; then
	echo "run this on Actions (the e2e workflow's live job): off Actions the queue does not land" >&2
	exit 2
fi
export GH_TOKEN=$GITHUB_TOKEN GITHUB_REPOSITORY=$SANDBOX_REPOSITORY
# The workflow this runs in is not the sandbox's: a watch that runs out with
# a batch in flight has no reconcile to dispatch there. The rounds below are
# the hand-over.
unset GITHUB_WORKFLOW_REF
# How many of the base's newest commits are searched for this run's: GitHub's
# largest page, far more than other runs sharing the sandbox land meanwhile.
recent_commits=100
# [queue] base and label in the sandbox's .github/merge-queue.toml; these are
# the configuration's defaults.
base=${SANDBOX_BASE:-main}
label=${SANDBOX_LABEL:-ready-to-merge}
# Each reconcile watches the batch for up to watch_minutes, and rounds of
# them are enough for a batch to be built, tested and landed. Their product
# must stay under the live job's timeout-minutes in e2e.yml (45).
watch_minutes=5
rounds=6
work=$(mktemp -d)
number="" pushed="" landed=""
# A run that stops before its pull request landed takes it out of the
# sandbox, or the next run's queue would batch and land it. Nothing here may
# fail: the exit status is the run's.
cleanup() {
	if [ -z "$landed" ] && [ -n "$number" ]; then
		gh pr close "$number" --repo "$SANDBOX_REPOSITORY" --delete-branch >/dev/null || true
	elif [ -z "$landed" ] && [ -n "$pushed" ]; then
		gh api --method DELETE "repos/$SANDBOX_REPOSITORY/git/refs/heads/$branch" >/dev/null || true
	fi
	cd /
	rm -rf "$work"
}
trap cleanup EXIT
git clone --quiet "https://x-access-token:$GITHUB_TOKEN@github.com/$SANDBOX_REPOSITORY.git" "$work/sandbox"
cd "$work/sandbox"
git config user.name "merge-queue e2e"
git config user.email "e2e@users.noreply.github.com"
branch="e2e/$(date +%Y%m%d%H%M%S)-$$"
git switch --quiet -c "$branch"
echo "$branch" > "e2e-$$.txt"
git add . && git commit --quiet -m "e2e $branch"
git push --quiet origin "$branch"
pushed=yes
url=$(gh pr create --repo "$SANDBOX_REPOSITORY" --base "$base" --head "$branch" --title "e2e $branch" --body "Opened by the merge queue's e2e run.")
number=${url##*/}
gh pr edit "$number" --repo "$SANDBOX_REPOSITORY" --add-label "$label" >/dev/null
echo "opened #$number"
round=1
while [ "$round" -le "$rounds" ]; do
	echo "reconcile $round"
	# Not a failure of the run: a watch that runs out with a batch in flight
	# exits non-zero for want of a workflow to hand over to. Whether the pull
	# request landed is what decides.
	status=0
	"$binary" event --watch-minutes "$watch_minutes" || status=$?
	echo "reconcile $round exited $status"
	state=$(gh pr view "$number" --repo "$SANDBOX_REPOSITORY" --json state --jq .state)
	if [ "$state" != OPEN ]; then
		break
	fi
	round=$((round + 1))
done
# Its commit is looked for among the base's newest, not only at its head:
# another run sharing the sandbox may have landed after this one.
subjects=$(gh api "repos/$SANDBOX_REPOSITORY/commits?sha=$base&per_page=$recent_commits" \
	--jq '.[].commit.message | split("\n")[0]')
if ! printf '%s\n' "$subjects" | grep -Fqx "e2e $branch (#$number)"; then
	echo "the queue did not land #$number: $base's newest commit is \"$(printf '%s\n' "$subjects" | head -n 1)\"" >&2
	exit 1
fi
landed=yes
echo "landed #$number on $base"
