package runner_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/internal/config"
	"github.com/kensac/merge-queue/internal/fakegithub"
	"github.com/kensac/merge-queue/internal/github"
	"github.com/kensac/merge-queue/internal/gitops"
	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/runner"
	"github.com/kensac/merge-queue/internal/store"
	"github.com/kensac/merge-queue/internal/testutil"
)

// world is a repository on a fake GitHub, and the clone the queue runs in.
type world struct {
	t      *testing.T
	remote *testutil.Remote
	gh     *fakegithub.Fake
	config config.Config
	clock  time.Time
	// output is what the last run printed.
	output string
}

const ci = "check"

// newWorld is a protected base requiring `check`, with the queue configured
// as in the example.
func newWorld(t *testing.T, toml string) *world {
	t.Helper()
	remote := testutil.NewRemote(t)
	gh := fakegithub.New(t, remote.Bare)
	gh.Protection = []string{ci}
	gh.WorkflowJobs["ci.yml"] = 4
	c, err := config.ParseTOML("[checks]\nworkflows = [\"ci.yml\"]\n" + toml)
	if err != nil {
		t.Fatal(err)
	}
	return &world{t: t, remote: remote, gh: gh, config: c,
		clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// pr opens pull request number on the base with files, its own checks
// passed, carrying labels.
func (w *world) pr(number int, files map[string]string, labels ...string) *fakegithub.PR {
	w.t.Helper()
	head := w.remote.PullRequest(number, w.gh.Ref("main"), files)
	w.gh.Pass(head, ci)
	return w.gh.AddPR(&fakegithub.PR{Number: number, Head: head, Labels: labels})
}

func (w *world) api(token string) *github.Client {
	client := github.New(token, fakegithub.Repository, w.gh.URL())
	client.Sleep = func(time.Duration) {}
	return client
}

// context is one run's context, as the action builds it on Actions with a
// pull request token.
func (w *world) context(dryRun bool) *runner.Context {
	api := w.api("workflow-token")
	repo := runner.NewRepo(api, w.api("pull-request-token"), &w.config, dryRun)
	repo.CanOpenPullRequests = true
	repo.MayLand = true
	w.clock = w.clock.Add(time.Minute)
	now := w.clock
	return &runner.Context{
		Config: &w.config,
		Repo:   repo,
		Store:  &store.Branch{API: api, Branch: w.config.StateBranch, Path: w.config.StatePath},
		Git:    gitops.New(context.Background(), w.remote.Clone),
		Now:    func() time.Time { return now },
	}
}

// run reconciles once and fails the test if the run failed.
func (w *world) run() {
	w.t.Helper()
	if failed := w.reconcile(); failed {
		w.t.Fatalf("the run failed:\n%s", w.output)
	}
}

// reconcile runs once and reports whether the run failed.
func (w *world) reconcile() bool {
	var out bytes.Buffer
	failed := runner.RunOnce(context.Background(), w.context(false), &out, nil)
	w.output = out.String()
	return failed
}

// state is the saved state.
func (w *world) state() *model.State {
	w.t.Helper()
	text := w.gh.StateFile()
	if text == "" {
		return model.NewState()
	}
	state, err := model.Decode([]byte(text + "\n"))
	if err != nil {
		w.t.Fatal(err)
	}
	return state
}

// batch is the batch in flight at index, failing the test if there is none.
func (w *world) batch(index int) *model.Batch {
	w.t.Helper()
	state := w.state()
	if index >= len(state.Batches) {
		w.t.Fatalf("no batch %d in flight: %+v", index, state.Batches)
	}
	return state.Batches[index]
}

// commitsOnMain is the subjects of the commits the queue put on the base.
func (w *world) commitsOnMain() []string {
	w.t.Helper()
	log := testutil.Git(w.t, w.remote.Bare, "log", "--format=%s", w.remote.Base+"..main")
	if log == "" {
		return nil
	}
	return strings.Split(log, "\n")
}

func (w *world) expectComment(number int, says string) {
	w.t.Helper()
	if comment := w.gh.Comment(number); !strings.Contains(comment, says) {
		w.t.Fatalf("#%d's status comment does not say %q:\n%s", number, says, comment)
	}
}
