package domain

import "fmt"

// NextStep is the sentence a departed pull request's status comment ends
// with: what its author does now, which differs by reason. Removing the
// label needs no fix, a workflow change can never be queued, and a conflict
// with the entries ahead is not cured by rebasing onto the base as it is. It
// names the base branch and the queue label, so nobody has to look up either.
func NextStep(reason DepartureReason, base BranchName, queueLabel LabelName) string {
	relabel := fmt.Sprintf("label it `%s` again, or comment `/queue`", queueLabel)
	switch reason {
	case WithdrawnUnlabelled:
		return "To requeue, " + relabel + "."
	case WithdrawnClosed:
		// Closing leaves the queue labels on (announceDeparture), so
		// reopening is enough while they stay.
		return fmt.Sprintf("If it is reopened with `%s` still on it, it is queued again.", queueLabel)
	case WithdrawnNewPush:
		return "To queue its new head, " + relabel + "."
	case WithdrawnDraft:
		return "Mark it ready for review, then " + relabel + ", to requeue."
	case WithdrawnRetargeted:
		return fmt.Sprintf("Point it at `%s`, or queue the pull request it is stacked on first, then %s, to requeue.",
			base, relabel)
	case WithdrawnStackLeft:
		return "Once the pull request it is stacked on is queued again, " + relabel + ", to requeue this one."
	case EvictedOwnChecksFailed:
		return "Push a fix, or rerun the check if it is flaky, then " + relabel + ", to requeue."
	case EvictedAdmissionRule:
		return "Edit its title or body, then " + relabel + ", to requeue."
	case EvictedConflict:
		return fmt.Sprintf("Rebase it onto `%s` (once they have landed, if it conflicts with pull requests ahead of it), "+
			"then %s, to requeue.", base, relabel)
	case EvictedWorkflowChange:
		return "Merge it yourself: the queue would only remove it again."
	case EvictedNoChanges:
		return fmt.Sprintf("If its change is already on `%s`, close it. Otherwise push the change, then %s, to requeue.",
			base, relabel)
	case EvictedFailedAlone:
		return "Push a fix, then " + relabel + ", to requeue. If the failure was a flake, requeue it as it is."
	}
	return "Fix it, then " + relabel + ", to requeue."
}
