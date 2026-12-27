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
	// The lowest-numbered other pull request with that head branch.
	for _, number := range r.headOwners()[pullRequest.BaseBranch] {
		if number != pullRequest.Number {
			return number
		}
	}
	return 0
}

// headOwners indexes this repository's pull requests by head branch, once a
// reconcile: stackedOn is asked for every pull request, often many times.
func (r *Reconciliation) headOwners() map[BranchName][]PullRequestNumber {
	if r.derived.headOwners == nil {
		owners := map[BranchName][]PullRequestNumber{}
		for _, number := range sortedNumbers(r.snapshot.PullRequests) {
			if owner := r.snapshot.PullRequests[number]; owner.HeadRepository == r.snapshot.Repository {
				owners[owner.HeadBranch] = append(owners[owner.HeadBranch], number)
			}
		}
		r.derived.headOwners = owners
	}
	return r.derived.headOwners
}

// stackedOnHead is the pull request one that does not target the base is
// stacked on, and the head its change is added to: the queued head of the
// one below while it is queued, or its landed head once it landed. The head
// is empty otherwise, when the pull request may not be queued.
func (r *Reconciliation) stackedOnHead(pullRequest *PullRequest) (parent PullRequestNumber, head CommitSHA) {
	parent = r.stackedOn(pullRequest)
	if parent == 0 {
		return 0, ""
	}
	if entry := r.state.Entries[parent]; entry != nil {
		return parent, entry.QueuedHead
	}
	if r.snapshot.PullRequests[parent].State == PullRequestOpen {
		return parent, ""
	}
	return parent, r.state.LandedHead(parent)
}

// inStackOrder orders pull request numbers so that each comes after the one
// it is stacked on, and otherwise by number.
func (r *Reconciliation) inStackOrder(numbers []PullRequestNumber) []PullRequestNumber {
	// Worked out before sorting, not in each comparison.
	depths := make(map[PullRequestNumber]int, len(numbers))
	for _, number := range numbers {
		depths[number] = r.stackDepth(number)
	}
	ordered := slices.Clone(numbers)
	slices.SortStableFunc(ordered, func(a, b PullRequestNumber) int { return depths[a] - depths[b] })
	return ordered
}

// stackDepth is how many pull requests are below one in its stack. Pull
// requests targeting each other's head branches are a cycle, counted once
// around.
func (r *Reconciliation) stackDepth(number PullRequestNumber) int {
	depth := 0
	for seen := map[PullRequestNumber]bool{}; !seen[number]; depth++ {
		seen[number] = true
		if number = r.stackedOn(r.snapshot.PullRequests[number]); number == 0 {
			return depth
		}
	}
	return depth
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
// head for GitHub to mark it merged. The landed head branches are deleted
// after every entry of the batch is closed or retargeted. One the queue
// does not know about yet keeps its base (the landed head branch is kept for
// it) until it is queued.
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
	parent, head := r.stackedOnHead(pullRequest)
	entry.StackedOnHead = head
	if head == "" || r.state.Entries[parent] != nil {
		return
	}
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

// keepInStackOrder keeps the ready entries keep accepts, leaving out any
// stacked on one left out. The ready entries are in stack order, each after
// the unbatched entry it is stacked on, so whatever leaves out the one below
// leaves out the stack above it too: no batch tests a stacked entry ahead of
// the one below.
func (r *Reconciliation) keepInStackOrder(ready []*Entry, keep func(*Entry) bool) []*Entry {
	var kept []*Entry
	left := map[PullRequestNumber]bool{}
	for _, entry := range ready {
		if !keep(entry) || left[r.stackedOn(r.snapshot.PullRequests[entry.PullRequest])] {
			left[entry.PullRequest] = true
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}
