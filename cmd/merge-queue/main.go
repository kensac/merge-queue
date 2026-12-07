// Command merge-queue runs the merge queue.
//
//	merge-queue run [--dry-run]   one reconcile run
//	merge-queue event             reconcile for an Actions event
//	merge-queue command           apply the /queue command in an issue_comment event
//	merge-queue check-setup       check the calling repository's wiring
//	merge-queue version           print the version
//
// Locally the token comes from `gh auth token`; on Actions from GITHUB_TOKEN.
// MERGE_QUEUE_TOKEN, when set, is used only to open each batch's pull
// request, because a pull request the workflow token opens starts no CI.
// Pushing batches and moving the base stay with the workflow token, which
// branch protection judges.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/kensac/merge-queue/internal/cli"
)

// version is set at build time.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Main(ctx, os.Args[1:], cli.Env{
		Getenv:  os.Getenv,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Version: version,
	})
	stop()
	os.Exit(code)
}
