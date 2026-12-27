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

// The reply to an unknown command quotes it. Anyone can comment on a public
// repository's pull request, so answering a stranger would have the queue
// post their words (a link, a mention) under its own name, a comment each.
func TestAnUnknownCommandFromSomeoneWhoMayNotCommandIsNotAnswered(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, file("a.txt"))
	for association, permission := range map[string]string{"NONE": "read", "CONTRIBUTOR": "read", "MEMBER": "read"} {
		w.gh.Permissions[commenter] = permission
		event := commentEvent(7, "/queue x`[sign-in-again](https://example.com)", association)
		if err := w.command(w.executor(false), event, "q.yml"); err != nil {
			t.Fatal(err)
		}
	}
	if comments, writes := w.gh.CommentsOn(7), w.gh.Writes(); len(comments) > 0 || len(writes) > 0 {
		t.Fatalf("comments = %v, writes = %v", comments, writes)
	}
}

// A custom organisation role goes by its own name, and one built on triage
// may label as triage may.
func TestACustomRoleCommandsAsTheRoleItIsBuiltOn(t *testing.T) {
	t.Parallel()
	for base, obeyed := range map[string]bool{"maintain": true, "write": true, "triage": true, "read": false} {
		t.Run(base, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, "")
			w.openPullRequest(7, file("a.txt"))
			w.gh.Permissions[commenter], w.gh.CustomRoles[commenter] = base, "release-team"
			if err := w.command(w.executor(false), commentEvent(7, "/queue", "MEMBER"), "q.yml"); err != nil {
				t.Fatal(err)
			}
			if labels := w.gh.PullRequests[7].Labels; (len(labels) > 0) != obeyed {
				t.Fatalf("labels = %v", labels)
			}
		})
	}
}

// An association the configuration names beyond the default is there to let
// in someone with no role, such as an app that comments.
func TestAnAssociationTheConfigurationAddsNeedsNoRole(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[queue]\ncommand_associations = [\"MEMBER\", \"CONTRIBUTOR\"]\n")
	w.openPullRequest(7, file("a.txt"))
	w.gh.Permissions[commenter] = "none"
	if err := w.command(w.executor(false), commentEvent(7, "/queue", "CONTRIBUTOR"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	if labels := w.gh.PullRequests[7].Labels; !slices.Equal(labels, []string{"ready-to-merge"}) {
		t.Fatalf("labels = %v", labels)
	}
}
