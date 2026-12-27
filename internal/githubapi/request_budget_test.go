package githubapi_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
)

// requests are the requests the fake answered, as "METHOD path" without the
// repository or the query.
func requests(gh *fakegithub.Fake) []string {
	var out []string
	for _, call := range gh.Calls {
		path, _, _ := strings.Cut(call.Path, "?")
		out = append(out, call.Method+" "+strings.TrimPrefix(path, "/repos/"+fakegithub.Repository))
	}
	return out
}

// The queue's labels are looked for on one page of the repository's, in one
// request however many the configuration names (a priority level each, and
// the dashboard's), and as GitHub matches them, without regard to case.
func TestMissingLabelsAreFoundInOneRequest(t *testing.T) {
	t.Parallel()
	r, gh := repository(t, 100)
	for _, label := range []string{"Ready-To-Merge", "merge-queue:freeze", "priority:high", "bug"} {
		gh.Labels[label] = true
	}
	asked := []domain.LabelName{"ready-to-merge", "ready-to-merge:hotfix", "merge-queue:freeze", "priority:high", "priority:low"}
	missing, err := r.MissingLabels(context.Background(), asked)
	if err != nil {
		t.Fatal(err)
	}
	if want := []domain.LabelName{"ready-to-merge:hotfix", "priority:low"}; !slices.Equal(missing, want) {
		t.Fatalf("missing = %v, want %v", missing, want)
	}
	if got := requests(gh); !slices.Equal(got, []string{"GET /labels"}) {
		t.Fatalf("requests = %v, want the one list", got)
	}
}

// A repository with more labels than a page: a label past the first page
// is there, though the page does not say so. Only the labels the page does
// not hold are asked for by name.
func TestALabelPastTheFirstPageIsNotMissing(t *testing.T) {
	t.Parallel()
	r, gh := repository(t, 2)
	for _, label := range []string{"a-first", "b-second", "z-past-the-page"} {
		gh.Labels[label] = true
	}
	missing, err := r.MissingLabels(context.Background(), []domain.LabelName{"a-first", "z-past-the-page", "nowhere"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []domain.LabelName{"nowhere"}; !slices.Equal(missing, want) {
		t.Fatalf("missing = %v, want %v", missing, want)
	}
	want := []string{"GET /labels", "GET /labels/z-past-the-page", "GET /labels/nowhere"}
	if got := requests(gh); !slices.Equal(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
}
