package domain

import "slices"

// stackedOn is the pull request a pull request is stacked on: the one in
// this repository whose head branch it targets, if it does not target the
// base. Zero when it targets the base, when its stack's pull request landed
// in this reconcile, or when no known pull request has that head branch.
func (r *Reconciliation) stackedOn(pullRequest *PullRequest) PullRequestNumber {
	if pullRequest == nil || pullRequest.BaseBranch == r.settings.Base || r.retargeted[pullRequest.Number] {
		return 0
	}
	for _, number := range sortedNumbers(r.snapshot.PullRequests) {
		parent := r.snapshot.PullRequests[number]
		if number != pullRequest.Number && parent.HeadBranch == pullRequest.BaseBranch &&
			parent.HeadRepository == r.snapshot.Repository {
			return number
		}
	}
	return 0
}

// stackedOnQueued is the pull request one that does not target the base is
// stacked on, and whether that makes it eligible: it is queued, or it has
// landed (then landedHead is where).
func (r *Reconciliation) stackedOnQueued(pullRequest *PullRequest) (parent PullRequestNumber, queued bool) {
	parent = r.stackedOn(pullRequest)
	if parent == 0 {
		return 0, false
	}
	if r.state.Entries[parent] != nil {
		return parent, true
	}
	landed := r.snapshot.PullRequests[parent]
	return parent, landed.State != PullRequestOpen && r.state.LandedHead(parent) != ""
}

// inStackOrder orders pull request numbers so that each comes after the one
// it is stacked on, and otherwise by number.
func (r *Reconciliation) inStackOrder(numbers []PullRequestNumber) []PullRequestNumber {
	depth := func(number PullRequestNumber) int {
		d := 0
		for seen := map[PullRequestNumber]bool{}; !seen[number]; d++ {
			seen[number] = true
			if number = r.stackedOn(r.snapshot.PullRequests[number]); number == 0 {
				return d
			}
		}
		return d
	}
	ordered := slices.Clone(numbers)
	slices.SortStableFunc(ordered, func(a, b PullRequestNumber) int { return depth(a) - depth(b) })
	return ordered
}

// withdrawStackedOn withdraws the entries stacked on one that left the
// queue: their changes include its changes.
func (r *Reconciliation) withdrawStackedOn(number PullRequestNumber) {
	for _, child := range r.state.QueuedEntries() {
		if r.state.Entries[child] != nil && r.stackedOn(r.snapshot.PullRequests[child]) == number {
			r.removeEntry(child, WithdrawnStackLeft, "it is stacked on "+number.String())
		}
	}
}

// retargetStackedOn points the pull requests the queue knows are stacked on
// a landed entry at the base. Under the squash landing, one in the same
// batch is closed instead; under the merge landing, its base must hold its
// head for GitHub to mark it merged. One the queue does not know about yet
// keeps its base (the landed head branch is kept for it) until it is
// queued.
func (r *Reconciliation) retargetStackedOn(batch *Batch, number PullRequestNumber) {
	for _, child := range sortedNumbers(r.snapshot.PullRequests) {
		pullRequest := r.snapshot.PullRequests[child]
		if pullRequest.State != PullRequestOpen || r.stackedOn(pullRequest) != number ||
			batch.Holds(child) && r.settings.landingStyle() == SquashLanding {
			continue
		}
		r.retargeted[child] = true
		r.act(RetargetPullRequest{Entry: child, Base: r.settings.Base, Landed: number})
	}
}

// rememberLanded keeps an entry's landed head for the pull requests stacked
// on it.
func (r *Reconciliation) rememberLanded(number PullRequestNumber, head CommitSHA) {
	r.state.Landed = append(r.state.Landed, LandedEntry{PullRequest: number, Head: head})
	if excess := len(r.state.Landed) - MaxLanded; excess > 0 {
		r.state.Landed = slices.Delete(r.state.Landed, 0, excess)
	}
}

// admitStacked queues a pull request stacked on an entry, remembering the
// head it adds its change to. Stacked on one that already landed, it is
// retargeted at the base, and the landed head branch deleted when nothing
// else targets it.
func (r *Reconciliation) admitStacked(entry *Entry, pullRequest *PullRequest) {
	parent, queued := r.stackedOnQueued(pullRequest)
	switch {
	case !queued:
		return
	case r.state.Entries[parent] != nil:
		entry.StackedOnHead = r.state.Entries[parent].QueuedHead
		return
	}
	entry.StackedOnHead = r.state.LandedHead(parent)
	r.retargeted[pullRequest.Number] = true
	r.act(RetargetPullRequest{Entry: pullRequest.Number, Base: r.settings.Base, Landed: parent})
	if landed := r.snapshot.PullRequests[parent]; r.settings.DeleteHeadBranch && landed.HeadRepository == r.snapshot.Repository {
		r.act(DeleteHeadBranch{Entry: parent, Branch: landed.HeadBranch})
	}
}

// inStackOrderReady keeps a stacked entry out of the ready entries until
// the one it is stacked on is in a batch or ahead of it among them: a stack
// lands in order.
func (r *Reconciliation) inStackOrderReady(ordered []*Entry) []*Entry {
	placed := map[PullRequestNumber]bool{}
	var ready, waiting []*Entry
	var place func(entry *Entry)
	place = func(entry *Entry) {
		ready = append(ready, entry)
		placed[entry.PullRequest] = true
		for i := 0; i < len(waiting); i++ {
			if r.stackedOn(r.snapshot.PullRequests[waiting[i].PullRequest]) == entry.PullRequest {
				next := waiting[i]
				waiting = slices.Delete(waiting, i, i+1)
				place(next)
				i = -1
			}
		}
	}
	for _, entry := range ordered {
		parent := r.stackedOn(r.snapshot.PullRequests[entry.PullRequest])
		if parent == 0 || r.state.Entries[parent] == nil || placed[parent] || r.state.BatchHolding(parent) != nil {
			place(entry)
		} else {
			waiting = append(waiting, entry)
		}
	}
	return ready
}
