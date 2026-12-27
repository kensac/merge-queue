package executor_test

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

// told records the kinds of the events each reconcile would tell people
// about, as [notify] sees them.
type told struct {
	mu    sync.Mutex
	kinds []string
}

func (n *told) Notify(_ context.Context, events []domain.Event) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, event := range events {
		if kind := notify.KindOf(event); kind != "" {
			n.kinds = append(n.kinds, kind)
		}
	}
	return nil
}

func (n *told) landings() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(n.kinds), func(kind string) bool { return kind != notify.Landed }))
}

// A later batch passes while the first is testing, and protection refuses
// the landing through it. Nobody is told of a landing until the base moved,
// and then once for each batch.
func TestALandingThroughALaterBatchIsToldOnlyOnceTheBaseMoved(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[checks]\noptimistic = true\n[capacity]\nmax_batch_size = 1\nmax_batch_size_reason = \"a chain\"\n")
	notifier := &told{}
	w.notifier = notifier
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, file("b.txt"), label)
	w.reconcileOK()
	w.gh.FollowPushes()
	second := w.gh.BatchPullRequest("merge-queue/batch-2")
	if second == nil {
		t.Fatalf("no chain of two batches:\n%s", w.output)
	}
	w.gh.SetCheck(second.Head, ci, "success")
	w.gh.Fault = func(call fakegithub.Call, _ int) fakegithub.Failure {
		if call.Method == http.MethodPatch && call.Path == "/repos/o/r/git/refs/heads/main" {
			return fakegithub.Failure{Status: http.StatusUnprocessableEntity}
		}
		return fakegithub.Failure{}
	}
	w.reconcileOK()
	w.gh.Fault = nil
	if len(w.landed()) != 0 || notifier.landings() != 0 {
		t.Fatalf("landed %v, told of %d landings after a refused one:\n%s", w.landed(), notifier.landings(), w.output)
	}
	w.reconcileOK()
	if landed := w.landed(); !slices.Equal(landed, []int{1, 2}) || notifier.landings() != 2 {
		t.Fatalf("landed %v, told of %d landings:\n%s", landed, notifier.landings(), w.output)
	}
}
