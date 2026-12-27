#!/bin/sh
# A live end-to-end run against a sandbox repository the queue may write to:
# open a pull request, label it, reconcile until the queue lands it, and
# check the base holds its commit.
#
#   SANDBOX_REPOSITORY=owner/name GITHUB_TOKEN=... scripts/e2e-live.sh <binary>
#
# The sandbox needs .github/merge-queue.toml, a CI workflow its required
# checks come from (on pull_request), and branch protection or a ruleset
# requiring them, and no merge-queue workflow of its own (this script is the
# queue). The token needs contents, pull requests, issues, statuses
# and actions write on the sandbox only.
set -eu
binary=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
: "${SANDBOX_REPOSITORY:?}" "${GITHUB_TOKEN:?}"
export GH_TOKEN=$GITHUB_TOKEN GITHUB_REPOSITORY=$SANDBOX_REPOSITORY
# How many of the base's newest commits are searched for this run's: GitHub's
# largest page, far more than other runs sharing the sandbox land meanwhile.
recent_commits=100
work=$(mktemp -d)
number="" pushed="" landed=""
# A run that stops before its pull request landed takes it out of the
# sandbox, or the next run's queue would batch and land it. Nothing here may
# fail: the exit status is the run's.
cleanup() {
	rm -rf "$work"
	if [ -n "$landed" ]; then
		return
	fi
	if [ -n "$number" ]; then
		gh pr close "$number" --repo "$SANDBOX_REPOSITORY" --delete-branch >/dev/null || true
	elif [ -n "$pushed" ]; then
		gh api --method DELETE "repos/$SANDBOX_REPOSITORY/git/refs/heads/$branch" >/dev/null || true
	fi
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
url=$(gh pr create --repo "$SANDBOX_REPOSITORY" --head "$branch" --title "e2e $branch" --body "Opened by the merge queue's e2e run.")
number=${url##*/}
gh pr edit "$number" --repo "$SANDBOX_REPOSITORY" --add-label ready-to-merge >/dev/null
echo "opened #$number"
# Each reconcile watches the batch for up to five minutes; six are enough for
# a batch to be built, tested and landed.
for round in 1 2 3 4 5 6; do
	echo "reconcile $round"
	"$binary" event --watch-minutes 5 || true
	state=$(gh pr view "$number" --repo "$SANDBOX_REPOSITORY" --json state --jq .state)
	if [ "$state" != OPEN ]; then
		break
	fi
done
# Its commit is looked for among the base's newest, not only at its head:
# another run sharing the sandbox may have landed after this one.
subjects=$(gh api "repos/$SANDBOX_REPOSITORY/commits?sha=main&per_page=$recent_commits" \
	--jq '.[].commit.message | split("\n")[0]')
if ! printf '%s\n' "$subjects" | grep -Fqx "e2e $branch (#$number)"; then
	echo "the queue did not land #$number: main's newest commit is \"$(printf '%s\n' "$subjects" | head -n 1)\"" >&2
	exit 1
fi
landed=yes
echo "landed #$number on main"
