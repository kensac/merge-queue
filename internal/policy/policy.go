// Package policy holds the pluggable policies: the order entries are served
// in, and how batches form.
//
// A policy is registered under a name and chosen in .github/merge-queue.toml.
// To add one, implement the interface and register it in init.
package policy

import (
	"fmt"
	"sort"
	"strings"

	"github.com/kensac/merge-queue/internal/model"
)

// Ordering puts entries in the order they are served.
type Ordering interface {
	Order(entries []*model.Entry) []*model.Entry
}

// Formation chooses the next batch from the ready entries, already in
// serving order.
//
// It must return a prefix of ready (the queue never lets a later entry
// overtake an earlier one inside formation; ordering is the ordering policy's
// job), and must honour each chosen entry's BatchLimit. maxSize 0 is no cap.
type Formation interface {
	Form(ready []*model.Entry, maxSize int) []*model.Entry
}

var (
	orderings  = map[string]Ordering{"priority-fifo": PriorityFIFO{}, "fifo": FIFO{}}
	formations = map[string]Formation{"greedy": Greedy{}, "single": Single{}}
)

// GetOrdering is the ordering policy registered under name.
func GetOrdering(name string) (Ordering, error) {
	if policy, ok := orderings[name]; ok {
		return policy, nil
	}
	return nil, fmt.Errorf("unknown ordering policy %q; known: %s", name, keys(orderings))
}

// GetFormation is the formation policy registered under name.
func GetFormation(name string) (Formation, error) {
	if policy, ok := formations[name]; ok {
		return policy, nil
	}
	return nil, fmt.Errorf("unknown formation policy %q; known: %s", name, keys(formations))
}

func keys[T any](registry map[string]T) string {
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// PriorityFIFO serves higher priority first (the hotfix label), then first
// enqueued first.
type PriorityFIFO struct{}

// Order implements Ordering.
func (PriorityFIFO) Order(entries []*model.Entry) []*model.Entry {
	out := append([]*model.Entry(nil), entries...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if a.EnqueuedAt != b.EnqueuedAt {
			return a.EnqueuedAt < b.EnqueuedAt
		}
		return a.PR < b.PR
	})
	return out
}

// FIFO serves first enqueued first, ignoring priority.
type FIFO struct{}

// Order implements Ordering.
func (FIFO) Order(entries []*model.Entry) []*model.Entry {
	out := append([]*model.Entry(nil), entries...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.EnqueuedAt != b.EnqueuedAt {
			return a.EnqueuedAt < b.EnqueuedAt
		}
		return a.PR < b.PR
	})
	return out
}

// Greedy takes every ready entry, in order, while every limit still holds.
//
// No size cap of its own: bisection bounds what a failure costs (log2 of the
// batch in extra rounds), and a smaller batch only makes the queue wait for
// CI more times. A cap comes from [capacity] max_batch_size, with a reason.
type Greedy struct{}

// Form implements Formation.
func (Greedy) Form(ready []*model.Entry, maxSize int) []*model.Entry {
	var chosen []*model.Entry
	limit := maxSize
	for _, entry := range ready {
		candidate := tighter(limit, entry.BatchLimit)
		if candidate != 0 && len(chosen)+1 > candidate {
			break
		}
		chosen = append(chosen, entry)
		limit = candidate
	}
	return chosen
}

// Single forms one pull request per batch: the serial queue, for comparison
// or caution.
type Single struct{}

// Form implements Formation.
func (Single) Form(ready []*model.Entry, _ int) []*model.Entry {
	if len(ready) == 0 {
		return nil
	}
	return ready[:1]
}

// tighter is the smaller of two limits, where 0 (or nil) is no limit.
func tighter(a int, b *int) int {
	if b == nil {
		return a
	}
	if a == 0 || *b < a {
		return *b
	}
	return a
}
