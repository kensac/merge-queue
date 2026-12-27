package domain

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Ordering puts entries in the order they are served.
type Ordering interface {
	Order(entries []*Entry) []*Entry
}

// Formation chooses the next batch from the ready entries, already in
// serving order.
//
// It returns a prefix of ready (formation never lets a later entry overtake
// an earlier one; ordering is the Ordering's job) and honours each chosen
// entry's SizeLimit. maxSize 0 is no limit.
//
// Bound is the formation's own bound on a batch's size, whatever is ready,
// and how a batch says so in its Why; 0 and "" when it has none. A batch at
// that bound cannot grow, so it is not held for more entries.
type Formation interface {
	Form(ready []*Entry, maxSize int) []*Entry
	Bound() (size int, why string)
}

// The names of the orderings ([queue] ordering) and the formations
// ([queue] formation).
const (
	OrderingPriorityFIFO = "priority-fifo"
	OrderingFIFO         = "fifo"
	FormationGreedy      = "greedy"
	FormationSingle      = "single"
)

var (
	orderings  = map[string]Ordering{OrderingPriorityFIFO: PriorityThenFIFO{}, OrderingFIFO: FIFO{}}
	formations = map[string]Formation{FormationGreedy: Greedy{}, FormationSingle: Single{}}
)

// OrderingNamed is the ordering registered under name ([queue] ordering).
func OrderingNamed(name string) (Ordering, error) {
	if ordering, ok := orderings[name]; ok {
		return ordering, nil
	}
	return nil, fmt.Errorf("unknown ordering %q; known: %s", name, registered(orderings))
}

// FormationNamed is the formation registered under name ([queue] formation).
func FormationNamed(name string) (Formation, error) {
	if formation, ok := formations[name]; ok {
		return formation, nil
	}
	return nil, fmt.Errorf("unknown formation %q; known: %s", name, registered(formations))
}

func registered[T any](registry map[string]T) string {
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// PriorityThenFIFO serves higher priority first, then first queued first.
type PriorityThenFIFO struct{}

// Order implements Ordering.
func (PriorityThenFIFO) Order(entries []*Entry) []*Entry {
	out := slices.Clone(entries)
	slices.SortStableFunc(out, func(a, b *Entry) int {
		if a.Priority != b.Priority {
			return b.Priority - a.Priority
		}
		return fifo(a, b)
	})
	return out
}

// FIFO serves first queued first, ignoring priority.
type FIFO struct{}

// Order implements Ordering.
func (FIFO) Order(entries []*Entry) []*Entry {
	out := slices.Clone(entries)
	slices.SortStableFunc(out, fifo)
	return out
}

func fifo(a, b *Entry) int {
	if c := strings.Compare(a.QueuedAt, b.QueuedAt); c != 0 {
		return c
	}
	return int(a.PullRequest - b.PullRequest)
}

// Greedy takes every ready entry, in order, while every size limit holds.
//
// No size limit of its own: bisection bounds what a failure costs (log2 of
// the batch in extra rounds), and a smaller batch only makes the queue wait
// for CI more times. A limit comes from [capacity] max_batch_size.
type Greedy struct{}

// Form implements Formation.
func (Greedy) Form(ready []*Entry, maxSize int) []*Entry {
	var chosen []*Entry
	limit := maxSize
	for _, entry := range ready {
		candidate := tighter(limit, entry.SizeLimit)
		if candidate != 0 && len(chosen)+1 > candidate {
			break
		}
		chosen = append(chosen, entry)
		limit = candidate
	}
	return chosen
}

// Bound implements Formation: greedy has no bound of its own.
func (Greedy) Bound() (int, string) { return 0, "" }

// Single forms batches of one entry: the serial queue.
type Single struct{}

// Form implements Formation.
func (Single) Form(ready []*Entry, _ int) []*Entry {
	if len(ready) == 0 {
		return nil
	}
	return ready[:1]
}

// Bound implements Formation: one entry, always.
func (Single) Bound() (int, string) {
	return 1, "one entry at a time (formation " + FormationSingle + ")"
}

// full reports whether a batch of these entries has no room for one more
// under limit and each entry's own SizeLimit: the test Greedy makes of the
// next entry, before that entry's own limit is known.
func full(entries []*Entry, limit int) bool {
	for _, entry := range entries {
		limit = tighter(limit, entry.SizeLimit)
	}
	return limit != 0 && len(entries) >= limit
}

// tighter is the smaller of two size limits, where 0 and nil are none.
func tighter(limit int, sizeLimit *int) int {
	if sizeLimit == nil {
		return limit
	}
	if limit == 0 || *sizeLimit < limit {
		return *sizeLimit
	}
	return limit
}
