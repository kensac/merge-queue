package domain

import "slices"

// stackedOn is the pull request a pull request is stacked on: the one in
// this repository whose head branch it targets, if it does not target the
// base. Zero when it targets the base, when its stack's pull request landed
// in this reconcile, or when no known pull request has that head branch.
func (r *Reconciliation) stackedOn(pullRequest *PullRequest) PullRequestNumber {
	if pullRequest == nil || pullRequest.BaseBranch == r.settings.Base || r.retargeted[pullRequest.Number] != 0 {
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
	for _, child := range r.stackedAbove(number) {
		// Withdrawing one withdraws what is stacked on it in turn, so by now
		// it may have left already.
		if r.state.Entries[child] != nil {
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
	for _, child := range r.stackedAbove(number) {
		if r.snapshot.PullRequests[child].State != PullRequestOpen ||
			batch.Holds(child) && r.settings.landingStyle() == SquashLanding {
			continue
		}
		r.retargeted[child] = number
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
// else targets it; stacked on one whose landing this reconcile completed, it
// is retargeted already.
func (r *Reconciliation) admitStacked(entry *Entry, pullRequest *PullRequest) {
	if landed := r.retargeted[pullRequest.Number]; landed != 0 {
		entry.StackedOnHead = r.state.LandedHead(landed)
		return
	}
	parent, head := r.stackedOnHead(pullRequest)
	entry.StackedOnHead = head
	if head == "" || r.state.Entries[parent] != nil {
		return
	}
	r.retargeted[pullRequest.Number] = parent
	r.act(RetargetPullRequest{Entry: pullRequest.Number, Base: r.settings.Base, Landed: parent})
	// The one below is in this repository, or it would not be stacked on
	// (stackedOn): its head branch is the queue's to delete.
	if r.settings.DeleteHeadBranch {
		r.act(DeleteHeadBranch{Entry: parent, Branch: r.snapshot.PullRequests[parent].HeadBranch})
	}
}

// inStackOrderReady keeps a stacked entry out of the ready entries until
// the one it is stacked on is in a batch or ahead of it among them: a stack
// lands in order. holding is the batch holding each batched entry.
func (r *Reconciliation) inStackOrderReady(ordered []*Entry, holding map[PullRequestNumber]*Batch) []*Entry {
	placed := map[PullRequestNumber]bool{}
	var ready []*Entry
	// waiting are the entries passed over, by the entry each waits for, in
	// serving order: placing an entry places those waiting for it without
	// searching every entry passed over.
	waiting := map[PullRequestNumber][]*Entry{}
	var place func(entry *Entry)
	place = func(entry *Entry) {
		ready = append(ready, entry)
		placed[entry.PullRequest] = true
		stacked := waiting[entry.PullRequest]
		delete(waiting, entry.PullRequest)
		for _, next := range stacked {
			place(next)
		}
	}
	for _, entry := range ordered {
		parent := r.stackedOn(r.snapshot.PullRequests[entry.PullRequest])
		if parent == 0 || r.state.Entries[parent] == nil || placed[parent] || holding[parent] != nil {
			place(entry)
		} else {
			waiting[parent] = append(waiting[parent], entry)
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

// stackedAbove are the pull requests stacked on one, ascending. Who is
// stacked on whom is read from the snapshot once a reconcile, on the first
// call: it is asked for every entry that leaves or lands, and going through
// every pull request for each made that cost grow with the square of the
// queue. The snapshot does not change while a reconcile is planned; a pull
// request the reconcile retargets is stacked on nothing from then on, so it
// is left out here as stackedOn leaves it out.
func (r *Reconciliation) stackedAbove(number PullRequestNumber) []PullRequestNumber {
	if r.above == nil {
		r.above = map[PullRequestNumber][]PullRequestNumber{}
		for _, child := range sortedNumbers(r.snapshot.PullRequests) {
			if below := r.stackedOn(r.snapshot.PullRequests[child]); below != 0 {
				r.above[below] = append(r.above[below], child)
			}
		}
	}
	var above []PullRequestNumber
	for _, child := range r.above[number] {
		if r.retargeted[child] == 0 {
			above = append(above, child)
		}
	}
	return above
}
