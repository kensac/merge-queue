package domain_test

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

func TestMeasuredCapacityIsTheRunnerJobsOverTheJobsOfOneBatch(t *testing.T) {
	t.Parallel()
	ci := domain.WorkflowJobs{Workflow: "ci.yml", WorkflowRun: 41, Jobs: 6}
	e2e := domain.WorkflowJobs{Workflow: "e2e.yml", WorkflowRun: 42, Jobs: 3}
	for name, test := range map[string]struct {
		runnerConcurrency int
		workflows         []domain.WorkflowJobs
		batches           int
		reason            string
	}{
		"one workflow": {
			20, []domain.WorkflowJobs{ci}, 3,
			"20 concurrent runner jobs / 6 jobs per batch (ci.yml: 6 jobs in workflow run 41)",
		},
		"every check workflow's jobs count": {
			20, []domain.WorkflowJobs{ci, e2e}, 2,
			"20 concurrent runner jobs / 9 jobs per batch (ci.yml: 6 jobs in workflow run 41; e2e.yml: 3 jobs in workflow run 42)",
		},
		"a workflow never run counts as one job": {
			20, []domain.WorkflowJobs{ci, {Workflow: "new.yml"}}, 2,
			"20 concurrent runner jobs / 7 jobs per batch (ci.yml: 6 jobs in workflow run 41; new.yml: unmeasured, counted as 1 job)",
		},
		"more jobs than the runner takes still test one batch": {
			4, []domain.WorkflowJobs{ci}, 1,
			"4 concurrent runner jobs / 6 jobs per batch (ci.yml: 6 jobs in workflow run 41)",
		},
		"a workflow run whose jobs were all skipped takes none": {
			20, []domain.WorkflowJobs{{Workflow: "ci.yml", WorkflowRun: 41}}, 20,
			"20 concurrent runner jobs / 0 jobs per batch (ci.yml: 0 jobs in workflow run 41)",
		},
		"no check workflow": {
			20, nil, 20, "20 concurrent runner jobs / 0 jobs per batch ()",
		},
	} {
		batches, reason := domain.MeasuredCapacity(test.runnerConcurrency, test.workflows)
		if batches != test.batches || reason != test.reason {
			t.Errorf("%s: capacity = %d (%s), want %d (%s)", name, batches, reason, test.batches, test.reason)
		}
	}
}
