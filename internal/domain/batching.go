package domain

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// Composition is the entries the next batch is formed from, and why exactly
// those: every batch says why it holds what it holds.
type Composition struct {
	Entries []*Entry
	Why     string
	// Full: no entry could join it, whatever becomes ready. It is tested
	// alone, or it is at the formation's bound, the size limit or the
	// SizeLimit of one of its entries.
	Full bool
}

// isolation is why a pull request must be tested in a batch of its own, or
// "": it carries [batching] isolate_label, or changes a path matching one of
// [batching] isolate_paths.
func (s Settings) isolation(pullRequest *PullRequest) string {
	if pullRequest == nil {
		return ""
	}
	if s.IsolateLabel != "" && pullRequest.HasLabel(s.IsolateLabel) {
		return fmt.Sprintf("it carries %s", s.IsolateLabel)
	}
	for _, file := range pullRequest.ChangedFiles {
		for _, pattern := range s.IsolatePaths {
			if MatchPathGlob(pattern, file) {
				return fmt.Sprintf("it changes %s, which matches %s", file, pattern)
			}
		}
	}
	return ""
}

// isolationOf is why an entry is tested alone, or "", worked out once a
// reconcile.
func (r *Reconciliation) isolationOf(entry *Entry) string {
	return remembered(&r.derived.isolations, entry.PullRequest, func() string {
		return r.settings.isolation(r.snapshot.PullRequests[entry.PullRequest])
	})
}

// MatchPathGlob reports whether a slash-separated path matches pattern,
// where `*`, `?` and `[...]` match within one path segment (path.Match) and
// a `**` segment matches any number of segments, none included.
func MatchPathGlob(pattern, name string) bool {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

// matchSegments matches segment by segment, in time proportional to the
// pattern's length times the path's whatever the pattern holds: a pull
// request's paths are its author's to choose, and every reconcile matches
// each of them. Since ** matches any run of segments, only the last ** met
// ever needs to take one more: a mismatch after it restarts there, never at
// an earlier one.
func matchSegments(pattern, name []string) bool {
	p, n := 0, 0
	// lastStar is the last ** met, or -1, and taken how many of the path's
	// segments are behind what it has matched so far.
	lastStar, taken := -1, 0
	for n < len(name) {
		switch {
		case p < len(pattern) && pattern[p] == "**":
			lastStar, taken = p, n
			p++
		case p < len(pattern) && matchSegment(pattern[p], name[n]):
			p++
			n++
		case lastStar >= 0:
			taken++
			p, n = lastStar+1, taken
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == "**" {
		p++
	}
	return p == len(pattern)
}

// matchSegment matches one segment; a malformed pattern matches nothing
// (internal/config refuses one).
func matchSegment(pattern, name string) bool {
	matched, err := path.Match(pattern, name)
	return err == nil && matched
}

// sizeLimit is the bound on the next batch's size, and where it comes from:
// [capacity] max_batch_size, tightened by the adaptive size when
// [batching] adaptive is on. 0 is no bound.
func (r *Reconciliation) sizeLimit() (int, string) {
	limit, from := r.settings.MaxBatchSize, "max_batch_size"
	if r.settings.AdaptiveBatchSize && r.state.AdaptiveSize != nil && (limit == 0 || *r.state.AdaptiveSize < limit) {
		limit, from = *r.state.AdaptiveSize, "the adaptive size"
	}
	return limit, from
}

// compose chooses the entries of the next batch from the ready ones, and
// says why. An entry to be isolated is tested alone, and no batch reaches
// past it; the formation chooses within that, under the size limit.
func (r *Reconciliation) compose(ready []*Entry) Composition {
	if len(ready) == 0 {
		return Composition{}
	}
	if why := r.isolationOf(ready[0]); why != "" {
		return Composition{Entries: ready[:1], Full: true, Why: fmt.Sprintf("%s alone: %s", ready[0].PullRequest, why)}
	}
	candidates, stop := ready, ""
	for i, entry := range ready {
		if why := r.isolationOf(entry); why != "" {
			candidates = ready[:i]
			stop = fmt.Sprintf("%s, which is tested alone: %s", entry.PullRequest, why)
			break
		}
	}
	limit, from := r.sizeLimit()
	chosen := r.formation.Form(candidates, limit)
	bound, formationWhy := r.formation.Bound()
	in := ""
	if r.settings.lanesOn() {
		in = "in " + r.laneOf(ready[0]).String() + ", "
	}
	var why string
	switch {
	case formationWhy != "":
		why = formationWhy
	case len(chosen) == len(candidates) && stop != "":
		why = allReady(len(chosen)) + " before " + stop
	case len(chosen) == len(candidates):
		why = allReady(len(chosen))
	case len(chosen) == 1:
		why = "the first ready entry: " + r.boundBy(chosen, candidates[1], limit, from)
	default:
		why = fmt.Sprintf("the first %d ready entries: %s", len(chosen), r.boundBy(chosen, candidates[len(chosen)], limit, from))
	}
	if bound != 0 {
		limit = tighter(limit, &bound)
	}
	return Composition{Entries: chosen, Full: full(chosen, limit), Why: in + why}
}

func allReady(n int) string {
	switch n {
	case 1:
		return "the only ready entry"
	case 2:
		return "both ready entries"
	}
	return fmt.Sprintf("all %d ready entries", n)
}

// boundBy says which size limit stopped a batch at len(chosen), next being
// the first entry left out.
func (r *Reconciliation) boundBy(chosen []*Entry, next *Entry, limit int, from string) string {
	size := len(chosen)
	for _, entry := range append(chosen, next) {
		if entry.SizeLimit != nil && *entry.SizeLimit <= size && (limit == 0 || *entry.SizeLimit < limit) {
			return fmt.Sprintf("%s is retested in batches of at most %d after its batch failed", entry.PullRequest, *entry.SizeLimit)
		}
	}
	return fmt.Sprintf("%s is %d", from, limit)
}

// holdForMore reports whether a composition should wait for more entries:
// [batching] wait is set, the batch could still grow (it holds every ready
// entry and is not full), none of it is a hotfix, and its oldest entry has
// waited less than that. It returns until when.
func (r *Reconciliation) holdForMore(composition Composition, ready []*Entry) (string, bool) {
	if r.settings.BatchWait <= 0 || len(composition.Entries) == 0 || len(composition.Entries) < len(ready) ||
		composition.Full {
		return "", false
	}
	oldest := composition.Entries[0].QueuedAt
	for _, entry := range composition.Entries {
		if entry.Priority >= UrgentPriority {
			return "", false
		}
		if entry.QueuedAt < oldest {
			oldest = entry.QueuedAt
		}
	}
	queued, errQueued := time.Parse(time.RFC3339, oldest)
	now, errNow := time.Parse(time.RFC3339, r.snapshot.Now)
	if errQueued != nil || errNow != nil {
		return "", false
	}
	until := queued.Add(r.settings.BatchWait)
	if !now.Before(until) {
		return "", false
	}
	return until.UTC().Format(time.RFC3339), true
}

// adaptAfterFailure halves the adaptive size after a batch of size failed.
func (r *Reconciliation) adaptAfterFailure(size int) {
	if !r.settings.AdaptiveBatchSize {
		return
	}
	half := max(1, size/2)
	if r.state.AdaptiveSize == nil || half < *r.state.AdaptiveSize {
		r.state.AdaptiveSize = &half
	}
}

// adaptAfterLanding grows the adaptive size by one after a landing, until it
// no longer bounds anything below max_batch_size.
func (r *Reconciliation) adaptAfterLanding() {
	if !r.settings.AdaptiveBatchSize || r.state.AdaptiveSize == nil {
		return
	}
	grown := *r.state.AdaptiveSize + 1
	if r.settings.MaxBatchSize != 0 && grown >= r.settings.MaxBatchSize {
		r.state.AdaptiveSize = nil
		return
	}
	r.state.AdaptiveSize = &grown
}
