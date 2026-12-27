package domain

// WithdrawalReason is why an entry left because its pull request changed.
// Its text is the sentence shown in the status comment.
type WithdrawalReason string

// The reasons for a withdrawal.
const (
	WithdrawnUnlabelled WithdrawalReason = "the queue label was removed"
	WithdrawnClosed     WithdrawalReason = "the pull request was closed"
	WithdrawnNewPush    WithdrawalReason = "new commits were pushed after it was queued; label it again to requeue"
	WithdrawnDraft      WithdrawalReason = "it is a draft"
	WithdrawnRetargeted WithdrawalReason = "it does not target the queue's base branch"
	// WithdrawnStackLeft is a stacked entry whose parent left the queue.
	WithdrawnStackLeft WithdrawalReason = "the pull request it is stacked on left the queue; label it again once that one is queued"
)

// EvictionReason is why the queue removed an entry. Its text is the sentence
// shown in the status comment.
type EvictionReason string

// The reasons for an eviction.
const (
	EvictedOwnChecksFailed EvictionReason = "a required check failed on the pull request's own head"
	EvictedAdmissionRule   EvictionReason = "its title or body failed an admission rule"
	// EvictedConflict and EvictedNoChanges name no branch: the base is
	// configured, and an entry may conflict with, or add nothing to, the
	// entries ahead of it in its batch rather than the base.
	EvictedConflict       EvictionReason = "it does not apply cleanly; rebase it and label it again"
	EvictedWorkflowChange EvictionReason = "it changes .github/workflows, which the workflow token cannot push; merge it directly"
	EvictedNoChanges      EvictionReason = "it has no changes left to land"
	EvictedFailedAlone    EvictionReason = "its batch failed and it failed again when tested on its own"
)

// DepartureReason is a WithdrawalReason or an EvictionReason.
type DepartureReason interface {
	// Text is the sentence shown in the status comment.
	Text() string
	// Evicted reports whether the queue decided it (an eviction) rather than
	// a change to the pull request (a withdrawal).
	Evicted() bool
}

// Text implements DepartureReason.
func (r WithdrawalReason) Text() string { return string(r) }

// Evicted implements DepartureReason.
func (WithdrawalReason) Evicted() bool { return false }

// Text implements DepartureReason.
func (r EvictionReason) Text() string { return string(r) }

// Evicted implements DepartureReason.
func (EvictionReason) Evicted() bool { return true }

// WithdrawalReasons and EvictionReasons list every reason, for tests that
// check a departure always gives one.
var (
	WithdrawalReasons = []WithdrawalReason{
		WithdrawnUnlabelled, WithdrawnClosed, WithdrawnNewPush, WithdrawnDraft, WithdrawnRetargeted,
		WithdrawnStackLeft,
	}
	EvictionReasons = []EvictionReason{
		EvictedOwnChecksFailed, EvictedAdmissionRule, EvictedConflict, EvictedWorkflowChange,
		EvictedNoChanges, EvictedFailedAlone,
	}
)
