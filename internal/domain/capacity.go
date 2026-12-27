package domain

import (
	"fmt"
	"strings"
)

// WorkflowJobs is the jobs one attempt of a check workflow takes, measured
// from WorkflowRun, its last successful workflow run on the base; a
// WorkflowRun of 0 is a workflow with none to measure.
type WorkflowJobs struct {
	Workflow    string
	WorkflowRun WorkflowRunID
	Jobs        int
}

// unmeasuredJobs is what a workflow with no successful workflow run to
// measure counts as: one job, the least a workflow that runs can take.
const unmeasuredJobs = 1

// MeasuredCapacity is the capacity [capacity] runner_concurrency allows, and
// why: the runner's concurrent jobs over the jobs one batch's CI takes, and
// never less than one batch, since a queue that tests nothing lands nothing.
func MeasuredCapacity(runnerConcurrency int, workflows []WorkflowJobs) (int, string) {
	jobs := 0
	parts := make([]string, len(workflows))
	for i, measured := range workflows {
		if measured.WorkflowRun == 0 {
			jobs += unmeasuredJobs
			parts[i] = fmt.Sprintf("%s: unmeasured, counted as %d %s", measured.Workflow, unmeasuredJobs,
				plural(unmeasuredJobs, "job", "jobs"))
			continue
		}
		jobs += measured.Jobs
		parts[i] = fmt.Sprintf("%s: %d jobs in workflow run %d", measured.Workflow, measured.Jobs, measured.WorkflowRun)
	}
	batches := max(1, runnerConcurrency/max(jobs, 1))
	reason := fmt.Sprintf("%d concurrent runner jobs / %d jobs per batch (%s)",
		runnerConcurrency, jobs, strings.Join(parts, "; "))
	return batches, reason
}
