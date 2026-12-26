package lanecommand

import (
	"context"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// LanesWithin is LanesOf with a shorter Timeout, for tests.
func (c Command) LanesWithin(ctx context.Context, pullRequest *domain.PullRequest, timeout time.Duration) ([]string, error) {
	return c.lanesWithin(ctx, pullRequest, timeout)
}
