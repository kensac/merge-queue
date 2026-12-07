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
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git clone --quiet "https://x-access-token:$GITHUB_TOKEN@github.com/$SANDBOX_REPOSITORY.git" "$work/sandbox"
cd "$work/sandbox"
git config user.name "merge-queue e2e"
git config user.email "e2e@users.noreply.github.com"
branch="e2e/$(date +%Y%m%d%H%M%S)-$$"
git switch --quiet -c "$branch"
echo "$branch" > "e2e-$$.txt"
git add . && git commit --quiet -m "e2e $branch"
git push --quiet origin "$branch"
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
subject=$(gh api "repos/$SANDBOX_REPOSITORY/commits/main" --jq .commit.message | head -n 1)
if [ "$subject" != "e2e $branch (#$number)" ]; then
	echo "the queue did not land #$number: main's head is \"$subject\"" >&2
	gh pr close "$number" --repo "$SANDBOX_REPOSITORY" --delete-branch >/dev/null || true
	exit 1
fi
echo "landed #$number as main's head"
