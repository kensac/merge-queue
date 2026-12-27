package domain

import (
	"slices"
	"strings"
)

// LaneSeparator joins the names of the lanes a pull request is in, so no
// lane's name may hold it.
const LaneSeparator = "+"

// Lane is the set of lanes a pull request is in, its names joined by
// LaneSeparator; "" is no lane. Entries share a batch only with entries of
// the same lane, so a batch that fails is bisected among one lane's pull
// requests.
type Lane string

// lanesOn reports whether [lanes] is configured.
func (s Settings) lanesOn() bool { return len(s.LanePaths) > 0 || s.LaneCommand != "" }

// NeedsChangedFiles reports whether a decision depends on the files a pull
// request changes, which cost a request each to read: [isolate] paths, and
// either way of naming lanes.
func (s Settings) NeedsChangedFiles() bool { return len(s.IsolatePaths) > 0 || s.lanesOn() }

// LaneOf is a pull request's lane: what [lanes] command printed for it, or
// else every lane in [lanes] paths with a glob one of its changed files
// matches.
func (s Settings) LaneOf(pullRequest *PullRequest) Lane {
	if pullRequest == nil || !s.lanesOn() {
		return ""
	}
	var names []string
	if s.LaneCommand != "" {
		// A copy: sorting must not reorder what the snapshot holds.
		names = slices.Clone(pullRequest.CommandLanes)
	} else {
		names = s.pathLanes(pullRequest.ChangedFiles)
	}
	slices.Sort(names)
	return Lane(strings.Join(slices.Compact(names), LaneSeparator))
}

// pathLanes are the lanes of [lanes] paths with a glob one of the files
// matches, in no order.
func (s Settings) pathLanes(files []string) []string {
	var names []string
	for name, patterns := range s.LanePaths {
		if slices.ContainsFunc(files, func(file string) bool {
			return slices.ContainsFunc(patterns, func(pattern string) bool { return MatchPathGlob(pattern, file) })
		}) {
			names = append(names, name)
		}
	}
	return names
}

// String names the lane for people.
func (l Lane) String() string {
	if l == "" {
		return "no lane"
	}
	return "lane " + string(l)
}

// laneOf is an entry's lane.
func (r *Reconciliation) laneOf(entry *Entry) Lane { return r.laneOfPullRequest(entry.PullRequest) }

// laneOfPullRequest is the lane of a pull request of the snapshot, worked
// out once a reconcile.
func (r *Reconciliation) laneOfPullRequest(number PullRequestNumber) Lane {
	return remembered(&r.derived.lanes, number, func() Lane {
		return r.settings.LaneOf(r.snapshot.PullRequests[number])
	})
}

// inLane keeps the ready entries in the given lane, leaving out any stacked
// on one left out: the next batch takes only that lane's entries, and a
// stack never lands out of order.
func (r *Reconciliation) inLane(ready []*Entry, lane Lane) []*Entry {
	if !r.settings.lanesOn() {
		return ready
	}
	return r.keepInStackOrder(ready, func(entry *Entry) bool { return r.laneOf(entry) == lane })
}

// notHeld leaves out the ready entries of lanes held for more entries in
// this reconcile, and any stacked on one left out.
func (r *Reconciliation) notHeld(ready []*Entry) []*Entry {
	return r.keepInStackOrder(ready, func(entry *Entry) bool { return !r.heldLanes[r.laneOf(entry)] })
}
