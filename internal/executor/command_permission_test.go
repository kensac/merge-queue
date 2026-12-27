package executor_test

import (
	"slices"
	"testing"
)

// An author association says who someone is, not what they may do: every
// member of an organisation is a MEMBER of its repositories, and anyone
// invited is a COLLABORATOR, whatever role they were given. A /queue from
// one who can only read would otherwise label a pull request they could not
// label by hand, and so have the queue push its commits (their own, from a
// fork) to a batch branch for CI to run with the repository's secrets.
func TestACommandIsObeyedOnlyFromSomeoneWhoMayLabel(t *testing.T) {
	t.Parallel()
	for permission, obeyed := range map[string]bool{
		"admin": true, "maintain": true, "write": true, "triage": true, "read": false, "none": false,
	} {
		for _, association := range []string{"MEMBER", "COLLABORATOR"} {
			t.Run(permission+" "+association, func(t *testing.T) {
				t.Parallel()
				w := newWorld(t, "")
				w.openPullRequest(7, file("a.txt"))
				w.gh.Permissions[commenter] = permission
				for _, body := range []string{"/queue", "/queue hotfix", "/queue freeze"} {
					if err := w.command(w.executor(false), commentEvent(7, body, association), "q.yml"); err != nil {
						t.Fatal(err)
					}
				}
				labels := w.gh.PullRequests[7].Labels
				want := []string(nil)
				if obeyed {
					want = []string{"ready-to-merge", "ready-to-merge:hotfix", "merge-queue:freeze"}
				}
				if !slices.Equal(labels, want) || (len(w.gh.Writes()) > 0) != obeyed {
					t.Fatalf("labels = %v, writes = %v", labels, w.gh.Writes())
				}
			})
		}
	}
}

// Someone the fake has never heard of is not a collaborator at all.
func TestACommandFromSomeoneGitHubDoesNotKnowIsIgnored(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, file("a.txt"))
	event := commentEvent(7, "/queue", "MEMBER")
	event.Comment.User.Login = "stranger"
	if err := w.command(w.executor(false), event, "q.yml"); err != nil {
		t.Fatal(err)
	}
	if len(w.gh.PullRequests[7].Labels) > 0 || len(w.gh.Writes()) > 0 {
		t.Fatalf("labels = %v, writes = %v", w.gh.PullRequests[7].Labels, w.gh.Writes())
	}
}
