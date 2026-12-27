// Package lanecommand runs [lanes] command, which names the lanes a pull
// request is in: a monorepo's own tool for what a change affects.
//
// The command runs with sh in the workflow's checkout of the base branch,
// never pull request code. It gets the pull request's changed files on
// standard input, one per line, and MERGE_QUEUE_PULL_REQUEST, its number, in
// its environment; it prints the lanes, one per line (none is no lane).
package lanecommand

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Timeout bounds one run of the command and of everything it starts.
const Timeout = time.Minute

// waitDelay is how long a run waits, once the command is killed, for the
// output pipes to close: a descendant that left the command's process group
// can hold them open, and is not waited for.
const waitDelay = 5 * time.Second

// Command is [lanes] command, run in Dir.
type Command struct {
	Command string
	Dir     string
}

// LanesOf implements the executor's port.
func (c Command) LanesOf(ctx context.Context, pullRequest *domain.PullRequest) ([]string, error) {
	return c.lanesWithin(ctx, pullRequest, Timeout)
}

func (c Command) lanesWithin(ctx context.Context, pullRequest *domain.PullRequest, timeout time.Duration) ([]string, error) {
	within, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	run := exec.CommandContext(within, "sh", "-c", c.Command)
	run.Dir = c.Dir
	killsItsGroup(run)
	run.WaitDelay = waitDelay
	run.Env = append(os.Environ(), "MERGE_QUEUE_PULL_REQUEST="+strconv.Itoa(int(pullRequest.Number)))
	run.Stdin = strings.NewReader(input(pullRequest.ChangedFiles))
	var stdout, stderr bytes.Buffer
	run.Stdout, run.Stderr = &stdout, &stderr
	if err := run.Run(); err != nil {
		// Run reports the kill ("signal: killed"), not what asked for it.
		switch {
		case ctx.Err() != nil:
			err = context.Cause(ctx)
		case within.Err() != nil:
			err = fmt.Errorf("it did not finish within %s: %w", timeout, within.Err())
		}
		if said := strings.TrimSpace(stderr.String()); said != "" {
			err = fmt.Errorf("%w: %s", err, said)
		}
		return nil, fmt.Errorf("[lanes] command %q for %s: %w", c.Command, pullRequest.Number, err)
	}
	var lanes []string
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if lane := strings.TrimSpace(line); lane != "" {
			if strings.Contains(lane, domain.LaneSeparator) {
				return nil, fmt.Errorf("[lanes] command %q for %s printed %q: a lane name cannot hold %s",
					c.Command, pullRequest.Number, lane, domain.LaneSeparator)
			}
			lanes = append(lanes, lane)
		}
	}
	return lanes, nil
}

// input is the changed files, one per line: none is no line, not an empty
// one, which a command reading lines would take for a file with no name.
func input(changedFiles []string) string {
	if len(changedFiles) == 0 {
		return ""
	}
	return strings.Join(changedFiles, "\n") + "\n"
}
