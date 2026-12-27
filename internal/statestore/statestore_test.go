package statestore_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
	"github.com/kensac/merge-queue/v2/internal/statestore"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

func TestTheMemoryStoreRefusesAWriteBasedOnAStaleRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	memory := statestore.NewMemory(nil)
	state, version, err := memory.Load(ctx)
	if err != nil || version != "" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	if _, err := memory.Save(ctx, state, version, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.Save(ctx, state, version, "second"); !errors.Is(err, statestore.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	state.NextBatchID = 5
	if _, err := memory.Save(ctx, state, "1", "third"); err != nil {
		t.Fatal(err)
	}
	loaded, _, _ := memory.Load(ctx)
	if loaded.NextBatchID != 5 {
		t.Fatalf("loaded = %+v", loaded)
	}
	if _, _, err := statestore.NewMemory(domain.NewState()).Load(ctx); err != nil {
		t.Fatal(err)
	}
}

// branchStore is a fake GitHub on a fresh remote, and a store on it whose
// state branch is branch.
func branchStore(t *testing.T, branch domain.BranchName) (*testutil.Remote, *fakegithub.Fake, func() *statestore.Branch) {
	t.Helper()
	remote := testutil.NewRemote(t)
	gh := fakegithub.New(t, remote.Bare)
	store := func() *statestore.Branch {
		client := githubapi.New("token", fakegithub.Repository, gh.URL())
		client.Sleep = func(time.Duration) {}
		return &statestore.Branch{API: client, Branch: branch, Path: "state.json"}
	}
	return remote, gh, store
}

// saveAndReload saves state with NextBatchID next on version and checks it
// reads back, returning the version saved.
func saveAndReload(t *testing.T, store *statestore.Branch, version string, next domain.BatchID) string {
	t.Helper()
	ctx := context.Background()
	state := domain.NewState()
	state.NextBatchID = next
	saved, err := store.Save(ctx, state, version, "save")
	if err != nil {
		t.Fatalf("saving on %q: %v", version, err)
	}
	loaded, current, err := store.Load(ctx)
	if err != nil || current != saved || loaded.NextBatchID != next {
		t.Fatalf("loaded %+v at %q, err = %v; saved %q", loaded, current, err, saved)
	}
	return saved
}

func TestTheBranchStoreCreatesItsBranchOnTheFirstSave(t *testing.T) {
	t.Parallel()
	_, gh, store := branchStore(t, "merge-queue/state")
	_, version, err := store().Load(context.Background())
	if err != nil || version != "" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	version = saveAndReload(t, store(), version, 2)
	saveAndReload(t, store(), version, 3)
	if gh.StateFile() == "" {
		t.Fatal("no state file on the state branch")
	}
}

// An idle queue reconciles to the state it read. Writing that again would
// put an empty commit on the state branch every time.
func TestTheBranchStoreDoesNotWriteAStateItAlreadyHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, gh, store := branchStore(t, "merge-queue/state")
	version := saveAndReload(t, store(), "", 2)
	state, _, err := store().Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writes := len(gh.Writes())
	saved, err := store().Save(ctx, state, version, "no change")
	if err != nil || saved != version {
		t.Fatalf("saved %q on %q, err = %v", saved, version, err)
	}
	if again := gh.Writes()[writes:]; len(again) != 0 {
		t.Fatalf("wrote an unchanged state: %v", again)
	}
	state.NextBatchID = 3
	if saved, err := store().Save(ctx, state, version, "change"); err != nil || saved == version {
		t.Fatalf("saved %q on %q, err = %v", saved, version, err)
	}
}

// The state branch and path are configuration, and reach GitHub in a URL: a
// + in a query is a space unless escaped, and a space or a # ends a path.
func TestTheBranchStoreReadsAndWritesNamesThatNeedEscaping(t *testing.T) {
	t.Parallel()
	for _, name := range []struct {
		branch domain.BranchName
		path   string
	}{
		{"queue+state", "state.json"},
		{"queue&state=1", "state.json"},
		{"merge-queue/state", "queue state#b?c.json"},
	} {
		_, _, store := branchStore(t, name.branch)
		named := func() *statestore.Branch {
			s := store()
			s.Path = name.path
			return s
		}
		version := saveAndReload(t, named(), "", 2)
		saveAndReload(t, named(), version, 3)
	}
}

// A state path in a directory keeps its slashes, and only they go unescaped.
func TestTheBranchStoreEscapesEachSegmentOfItsPath(t *testing.T) {
	t.Parallel()
	var asked string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.RequestURI
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	store := &statestore.Branch{API: githubapi.New("token", "o/r", server.URL), Branch: "queue+state", Path: "queue state/a#b.json"}
	if _, version, err := store.Load(context.Background()); err != nil || version != "" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	if want := "/repos/o/r/contents/queue%20state/a%23b.json?ref=queue%2Bstate"; asked != want {
		t.Fatalf("asked for %s, want %s", asked, want)
	}
}

// A state branch made by hand, or one whose file moved to another path,
// holds no state file: the first save writes it there.
func TestTheBranchStoreWritesItsFileOnAStateBranchThatHasNone(t *testing.T) {
	t.Parallel()
	remote, gh, store := branchStore(t, "merge-queue/state")
	testutil.Git(t, remote.Bare, "update-ref", "refs/heads/merge-queue/state", remote.Base)
	_, version, err := store().Load(context.Background())
	if err != nil || version != "" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	version = saveAndReload(t, store(), version, 2)
	saveAndReload(t, store(), version, 3)
	if gh.StateFile() == "" {
		t.Fatal("no state file on the state branch")
	}
}

// Two reconciles that both found no state race to write the first: the one
// that loses changes nothing and says so.
func TestTheBranchStoreRefusesAFirstSaveAnotherReconcileBeat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, branchExists := range []bool{false, true} {
		remote, _, store := branchStore(t, "merge-queue/state")
		if branchExists {
			testutil.Git(t, remote.Bare, "update-ref", "refs/heads/merge-queue/state", remote.Base)
		}
		loser := store()
		state, version, err := loser.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The winner saves after the loser has read, and before the loser
		// writes anything.
		saveAndReload(t, store(), "", 7)
		if _, err := loser.Save(ctx, state, version, "lost"); !errors.Is(err, statestore.ErrConflict) {
			t.Errorf("branch existed: %v: err = %v", branchExists, err)
		}
		if loaded, _, _ := store().Load(ctx); loaded.NextBatchID != 7 {
			t.Errorf("branch existed: %v: the loser overwrote the winner: %+v", branchExists, loaded)
		}
	}
}

// The race the reference cannot settle by itself: the branch appears between
// the loser's look for it and its creating it.
func TestTheBranchStoreRefusesABranchCreatedUnderItsFirstSave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, gh, store := branchStore(t, "merge-queue/state")
	raced := false
	gh.OnWrite = func(call fakegithub.Call) {
		if raced || !strings.HasSuffix(call.Path, "/git/trees") {
			return
		}
		raced = true
		if _, err := store().Save(ctx, domain.NewState(), "", "won"); err != nil {
			t.Error(err)
		}
	}
	if _, err := store().Save(ctx, domain.NewState(), "", "lost"); !errors.Is(err, statestore.ErrConflict) || !raced {
		t.Fatalf("raced = %v, err = %v", raced, err)
	}
}

// GitHub refusing the branch for any other reason is an error, not a race.
func TestTheBranchStoreReportsAStateBranchGitHubRefuses(t *testing.T) {
	t.Parallel()
	_, _, store := branchStore(t, "merge-queue..state")
	_, err := store().Save(context.Background(), domain.NewState(), "", "first")
	if err == nil || errors.Is(err, statestore.ErrConflict) || githubapi.StatusOf(err) != http.StatusUnprocessableEntity {
		t.Fatalf("err = %v", err)
	}
}

// GitHub answers a write it will not take (a ruleset covering the state
// branch, say) as it answers a lost race. With the file still as this
// reconcile read it, nobody else wrote: the refusal is an error to report.
func TestTheBranchStoreReportsAWriteGitHubRefusesWithNobodyElseWriting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, gh, store := branchStore(t, "merge-queue/state")
	version := saveAndReload(t, store(), "", 2)
	gh.Fault = func(call fakegithub.Call, _ int) fakegithub.Failure {
		if call.Method == http.MethodPut {
			return fakegithub.Failure{Status: http.StatusConflict}
		}
		return fakegithub.Failure{}
	}
	state := domain.NewState()
	state.NextBatchID = 3
	_, err := store().Save(ctx, state, version, "refused")
	if err == nil || errors.Is(err, statestore.ErrConflict) || githubapi.StatusOf(err) != http.StatusConflict ||
		!strings.Contains(err.Error(), "writing the state file on merge-queue/state") {
		t.Fatalf("err = %v", err)
	}
}

// A write GitHub applied but answered with a 5xx is sent again, naming the
// blob it has just replaced. The refusal that gets is this save's own doing.
func TestTheBranchStoreKnowsItsOwnWriteWhenTheAnswerWasLost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, fileExists := range []bool{true, false} {
		remote, gh, store := branchStore(t, "merge-queue/state")
		version := ""
		if fileExists {
			version = saveAndReload(t, store(), "", 2)
		} else {
			testutil.Git(t, remote.Bare, "update-ref", "refs/heads/merge-queue/state", remote.Base)
		}
		lost := false
		gh.Fault = func(call fakegithub.Call, _ int) fakegithub.Failure {
			if call.Method != http.MethodPut || lost {
				return fakegithub.Failure{}
			}
			lost = true
			return fakegithub.Failure{Status: http.StatusBadGateway, Applied: true}
		}
		state := domain.NewState()
		state.NextBatchID = 3
		saved, err := store().Save(ctx, state, version, "answer lost")
		if err != nil || !lost {
			t.Fatalf("file existed: %v: lost = %v, err = %v", fileExists, lost, err)
		}
		if loaded, current, err := store().Load(ctx); err != nil || current != saved || loaded.NextBatchID != 3 {
			t.Fatalf("file existed: %v: loaded %+v at %q, err = %v; saved %q", fileExists, loaded, current, err, saved)
		}
	}
}

// The first save creates the state branch from a tree and a commit, which a
// repeat cannot double, so a 5xx on either is retried; the ref, whose repeat
// would read as a conflict, is sent once.
func TestTheFirstSaveRetriesTheTreeAndCommitButNotTheRef(t *testing.T) {
	t.Parallel()
	failed := map[string]bool{}
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/repos/o/r/git/refs" || !failed[r.URL.Path] {
			failed[r.URL.Path] = true
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"sha": "object"}`)
	}))
	t.Cleanup(server.Close)
	api := githubapi.New("token", "o/r", server.URL)
	api.Sleep = func(time.Duration) {}
	store := &statestore.Branch{API: api, Branch: "merge-queue/state", Path: "state.json"}

	if _, err := store.Save(context.Background(), domain.NewState(), "", "first"); githubapi.StatusOf(err) != http.StatusBadGateway {
		t.Fatalf("err = %v", err)
	}
	want := []string{
		"GET /repos/o/r/git/ref/heads/merge-queue/state",
		"POST /repos/o/r/git/trees", "POST /repos/o/r/git/trees",
		"POST /repos/o/r/git/commits", "POST /repos/o/r/git/commits",
		"POST /repos/o/r/git/refs",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v", calls)
	}
}

// The version of a first save is worked out, not read back: a read that
// races the new ref finds nothing, and would report no version at all.
func TestTheFirstSaveKnowsItsVersionWithoutReadingItBack(t *testing.T) {
	t.Parallel()
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"sha": "object"}`)
	}))
	t.Cleanup(server.Close)
	api := githubapi.New("token", "o/r", server.URL)
	api.Sleep = func(time.Duration) {}
	store := &statestore.Branch{API: api, Branch: "merge-queue/state", Path: "state.json"}

	version, err := store.Save(context.Background(), domain.NewState(), "", "first")
	if err != nil || version == "" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	want := []string{
		"GET /repos/o/r/git/ref/heads/merge-queue/state",
		"POST /repos/o/r/git/trees", "POST /repos/o/r/git/commits", "POST /repos/o/r/git/refs",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v", calls)
	}
}
