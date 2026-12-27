package executor_test

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/executor"
)

// A log line about a batch or an entry carries its key (docs/design.md,
// Vocabulary in logs), so the lines of one batch can be found by batch=N
// whatever happened to it.
func TestAnEventIsLoggedWithTheBatchOrEntryItIsAbout(t *testing.T) {
	t.Parallel()
	batch, through := &domain.Batch{ID: 7}, &domain.Batch{ID: 8}
	for name, test := range map[string]struct {
		event      domain.Event
		key        string
		identifier int
	}{
		"queued":         {domain.EntryQueued{Entry: 3}, "entry", 3},
		"departed":       {domain.EntryDeparted{Entry: 3, Reason: domain.WithdrawnUnlabelled}, "entry", 3},
		"formed":         {domain.BatchFormed{Batch: batch}, "batch", 7},
		"abandoned":      {domain.BatchAbandoned{Batch: batch}, "batch", 7},
		"landed":         {domain.BatchLanded{Batch: batch}, "batch", 7},
		"attempt":        {domain.AttemptStarted{Batch: batch, Attempt: 2}, "batch", 7},
		"second stage":   {domain.SecondStageStarted{Batch: batch}, "batch", 7},
		"landing frozen": {domain.LandingFrozen{Batch: batch}, "batch", 7},
		"landed through": {domain.BatchLandedThrough{Batches: []*domain.Batch{batch}, Through: through}, "batch", 8},
		"flake":          {domain.FlakeRecorded{Batch: batch}, "batch", 7},
	} {
		attributes := executor.EventAttributes(test.event)
		if len(attributes)%2 != 0 {
			t.Fatalf("%s: attributes %v are not pairs of key and value", name, attributes)
		}
		found := false
		for i := 0; i < len(attributes); i += 2 {
			if attributes[i] == test.key {
				found = attributes[i+1] == test.identifier
			}
		}
		if !found {
			t.Errorf("%s: attributes %v lack %s=%d", name, attributes, test.key, test.identifier)
		}
	}
}
