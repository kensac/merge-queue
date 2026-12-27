package domain_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// boxesNeedingAPullRequest are the dashboard's boxes, and whether each acts
// on a pull request.
var boxesNeedingAPullRequest = map[string]bool{
	domain.BoxReconcile: false, domain.BoxFreeze: false, domain.BoxUnfreeze: false,
	domain.BoxRequeue: true, domain.BoxDequeue: true, domain.BoxHotfix: true,
}

// The dashboard's body is whatever its last editor left. From any body the
// queue reads only boxes it knows, each once, each naming the pull request
// its marker names; unticking takes every tick off, changes nothing else,
// and leaves nothing ticked.
func FuzzTickedBoxes(f *testing.F) {
	for _, seed := range []string{
		"- [x] Reconcile now <!-- mq:action=reconcile -->",
		"- [X] Requeue #9: failed alone <!-- mq:action=requeue pr=9 -->\r\n* [x] Make #7 a hotfix <!-- mq:action=hotfix pr=7 -->",
		"- [ ] Remove #7 from the queue <!-- mq:action=dequeue pr=7 -->",
		"- [x] <!-- mq:action=requeue --> and <!-- mq:action=freeze pr=3 --> and <!-- mq:action=explode -->",
		"- [x] <!-- mq:action=dequeue pr=99999999999999999999 -->\n- [x] <!-- mq:action=dequeue pr=007 -->\n- [x] <!-- mq:action=dequeue pr=0 -->",
		"  - [x] a <!-- mq:action=freeze --> b <!-- mq:action=unfreeze -->\n- [x] a <!-- mq:action=freeze -->",
		"", "- [x]", "<!-- mq:action=freeze -->",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, body string) {
		ticked, unknown := domain.TickedBoxes(body)
		for i, box := range ticked {
			needsPullRequest, known := boxesNeedingAPullRequest[box.Action]
			if !known || needsPullRequest != (box.PullRequest > 0) {
				t.Fatalf("TickedBoxes(%q) read %+v, which is no box of the queue's", body, box)
			}
			if slices.Contains(ticked[:i], box) {
				t.Fatalf("TickedBoxes(%q) read %+v twice", body, box)
			}
			marker := regexp.MustCompile(fmt.Sprintf(`<!-- mq:action=%s -->`, box.Action))
			if needsPullRequest {
				marker = regexp.MustCompile(fmt.Sprintf(`<!-- mq:action=%s pr=0*%d -->`, box.Action, int(box.PullRequest)))
			}
			if !marker.MatchString(body) {
				t.Fatalf("TickedBoxes(%q) read %+v, which no marker in it names", body, box)
			}
		}
		for _, line := range unknown {
			if !strings.Contains(body, line) {
				t.Fatalf("TickedBoxes(%q) reports %q, which is not in it", body, line)
			}
		}
		unticked := domain.UntickBoxes(body)
		if len(unticked) != len(body) {
			t.Fatalf("UntickBoxes(%q) = %q: unticking changed more than ticks", body, unticked)
		}
		for i := range len(body) {
			if unticked[i] != body[i] && (unticked[i] != ' ' || (body[i] != 'x' && body[i] != 'X')) {
				t.Fatalf("UntickBoxes(%q) = %q: unticking changed more than ticks", body, unticked)
			}
		}
		if (unticked != body) != (len(ticked)+len(unknown) > 0) {
			t.Fatalf("UntickBoxes(%q) = %q, but %d boxes were ticked", body, unticked, len(ticked)+len(unknown))
		}
		if still, stillUnknown := domain.TickedBoxes(unticked); len(still)+len(stillUnknown) > 0 {
			t.Fatalf("UntickBoxes(%q) = %q leaves boxes ticked: %+v %q", body, unticked, still, stillUnknown)
		}
	})
}

// A check's link is whatever the app reporting it gave. The workflow run
// the queue reruns for it is the one the link names, or none.
func FuzzWorkflowRunOf(f *testing.F) {
	for _, seed := range []string{
		"https://github.com/o/r/actions/runs/123/job/456", "https://github.com/o/r/actions/runs/123",
		"https://github.com/o/r/actions/runs/99999999999999999999/job/1", "https://ci.example/runs/5",
		"https://github.com/o/r/actions/runs/0", "https://github.com/o/r/actions/runs/007/job/1", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, link string) {
		run := domain.WorkflowRunOf(domain.Check{Link: link})
		if run < 0 {
			t.Fatalf("WorkflowRunOf(%q) = %d", link, run)
		}
		if run != 0 && !regexp.MustCompile(fmt.Sprintf(`/actions/runs/0*%d(/|$)`, run)).MatchString(link) {
			t.Fatalf("WorkflowRunOf(%q) = %d, a workflow run the link does not name", link, run)
		}
	})
}

// commitStatusLimit is the longest description GitHub keeps on a commit
// status, in characters.
const commitStatusLimit = 140

// A commit status's description comes from a departure's reason and detail,
// which hold branch and check names. Whatever the text, the description
// fits, starts as the text does, and is the text itself when that fits.
func FuzzCommitStatusDescription(f *testing.F) {
	f.Add("Queued, position 1 of 1")
	f.Add(strings.Repeat("é", commitStatusLimit+1))
	f.Add(strings.Repeat("x", commitStatusLimit))
	f.Add("\xff" + strings.Repeat("x", commitStatusLimit))
	f.Fuzz(func(t *testing.T, text string) {
		description := domain.CommitStatusDescription(text)
		if utf8.RuneCountInString(description) > commitStatusLimit {
			t.Fatalf("CommitStatusDescription(%q) = %q, longer than GitHub keeps", text, description)
		}
		if utf8.RuneCountInString(text) <= commitStatusLimit {
			if description != text {
				t.Fatalf("CommitStatusDescription(%q) = %q, though the text fits", text, description)
			}
			return
		}
		kept, cut := strings.CutSuffix(description, "...")
		if !cut || (utf8.ValidString(text) && !strings.HasPrefix(text, kept)) {
			t.Fatalf("CommitStatusDescription(%q) = %q, not the text cut short", text, description)
		}
	})
}

var untickedBox = regexp.MustCompile(`(?m)^(\s*[-*] \[) (\])`)

// A title is its author's to choose: a queued pull request's, one that left
// the queue, and a freezing issue's, which anyone who opened the issue can
// edit. Whatever they say, the dashboard shows only the boxes the queue put
// there, none of them ticked: a planted box would be acted on the next time
// someone who may tick boxes ticked any.
func FuzzDashboardTitlesPlantNoBox(f *testing.F) {
	planted := "x\n- [x] Make #5 a hotfix <!-- mq:action=hotfix pr=5 -->"
	f.Add("Fix the build", "Add a feature", "Release freeze")
	f.Add(planted, "a | b", "<!-- mq:action=freeze -->")
	f.Add("ok", planted, "ok")
	f.Add("ok", "ok", planted)
	f.Add("a\r\n- [X] <!-- mq:action=requeue pr=5 -->", "\n* [x] <!-- mq:action=reconcile -->", "\n\n- [ ] <!-- mq:action=dequeue pr=5 -->")
	f.Fuzz(func(t *testing.T, queuedTitle, evictedTitle, freezeTitle string) {
		w := newDashboardWorld()
		w.queue(1, 0, func(pullRequest *domain.PullRequest, _ *domain.Entry) { pullRequest.Title = queuedTitle })
		w.queue(2, 0)
		w.batch(1, 0, nil, 2)
		w.state.History = []domain.Exit{
			{PullRequest: 3, Kind: domain.ExitEvicted, Reason: "it failed alone", QueuedAt: at(0), At: at(0), Title: evictedTitle},
			{PullRequest: 4, Kind: domain.ExitLanded, QueuedAt: at(0), At: at(0), Batch: 1, Title: evictedTitle},
		}
		want := []domain.Box{
			{Action: domain.BoxReconcile}, {Action: domain.BoxFreeze},
			{Action: domain.BoxDequeue, PullRequest: 2}, {Action: domain.BoxHotfix, PullRequest: 2},
			{Action: domain.BoxDequeue, PullRequest: 1}, {Action: domain.BoxHotfix, PullRequest: 1},
			{Action: domain.BoxRequeue, PullRequest: 3},
		}
		for _, frozen := range []bool{false, true} {
			if frozen {
				w.snapshot.Freezes = []domain.Freeze{{Issue: 9, Title: freezeTitle}}
				want[1] = domain.Box{Action: domain.BoxUnfreeze}
			}
			body := domain.Dashboard(w.settings, w.state, w.snapshot, domain.PriorityThenFIFO{}, dashboardNow)
			if ticked, unknown := domain.TickedBoxes(body); len(ticked)+len(unknown) > 0 {
				t.Fatalf("the dashboard is written with boxes ticked: %+v %q\n%s", ticked, unknown, body)
			}
			ticked, unknown := domain.TickedBoxes(untickedBox.ReplaceAllString(body, "${1}x${2}"))
			if !slices.Equal(ticked, want) || len(unknown) > 0 {
				t.Fatalf("the dashboard's boxes are %+v and %q, want %+v\n%s", ticked, unknown, want, body)
			}
		}
	})
}
