package domain

// PullRequestState is a pull request's state on GitHub.
type PullRequestState string

// The states a pull request can be in.
const (
	PullRequestOpen   PullRequestState = "OPEN"
	PullRequestClosed PullRequestState = "CLOSED"
	PullRequestMerged PullRequestState = "MERGED"
)

// PullRequest is a pull request as read this reconcile.
type PullRequest struct {
	Number         PullRequestNumber
	State          PullRequestState
	Draft          bool
	Head           CommitSHA
	HeadBranch     BranchName
	HeadRepository string // owner/name; another for a fork
	BaseBranch     BranchName
	Labels         []LabelName
	Title          string
	Body           string
	Author         string
	// Checks are what GitHub reports on the head commit; OwnVerdict is them
	// judged against the CheckRequirements.
	Checks     []Check
	OwnVerdict Verdict
	// NodeID is the GraphQL id, for turning off auto-merge.
	NodeID string
	// ChangedFiles are the paths the pull request changes, read only when
	// [batching] isolate_paths or [lanes] need them (one more request per
	// pull request).
	ChangedFiles []string
	// CommandLanes are the lanes [lanes] command printed for it, when one is
	// configured.
	CommandLanes []string
	AutoMerge    bool
}

// derived is what a reconcile has worked out about the snapshot's pull
// requests and keeps: no step changes the snapshot, and forming batches asks
// for each many times. Its maps are made when first written.
type derived struct {
	// lanes is each pull request's lane, and isolations why each is tested
	// alone or "": both match globs against every changed file.
	lanes      map[PullRequestNumber]Lane
	isolations map[PullRequestNumber]string
	// headOwners are this repository's pull requests by head branch,
	// ascending, in any state: what a stacked pull request is stacked on.
	headOwners map[BranchName][]PullRequestNumber
}

// remembered is the value kept for a pull request, worked out the first time
// it is asked for.
func remembered[T any](kept *map[PullRequestNumber]T, number PullRequestNumber, workOut func() T) T {
	if value, ok := (*kept)[number]; ok {
		return value
	}
	if *kept == nil {
		*kept = map[PullRequestNumber]T{}
	}
	value := workOut()
	(*kept)[number] = value
	return value
}

// HasLabel reports whether the pull request carries any of the labels,
// matched as GitHub matches them, without regard to case.
func (p *PullRequest) HasLabel(labels ...LabelName) bool {
	for _, carried := range p.Labels {
		for _, label := range labels {
			if carried.Is(label) {
				return true
			}
		}
	}
	return false
}

// LabelsAmong is the labels the pull request carries out of those given,
// spelled as given.
func (p *PullRequest) LabelsAmong(labels ...LabelName) []LabelName {
	var out []LabelName
	for _, label := range labels {
		if p.HasLabel(label) {
			out = append(out, label)
		}
	}
	return out
}
