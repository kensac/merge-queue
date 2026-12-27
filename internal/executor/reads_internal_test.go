package executor

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A snapshot one read failed is no snapshot: the reads still going are
// stopped rather than waited for, and the error kept is the one that failed
// it, not the "context canceled" of those it stopped.
func TestAFailedReadStopsTheOthers(t *testing.T) {
	t.Parallel()
	// outlasts is how long the slow read would take were it not stopped:
	// longer than the test may.
	const outlasts = time.Minute
	failed := errors.New("GET /x -> 502")
	reads, ctx := readsWithin(context.Background())
	defer reads.stop()
	started := make(chan struct{})
	reads.do(func() error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(outlasts):
			return nil
		}
	})
	reads.do(func() error {
		<-started
		return failed
	})
	begun := time.Now()
	if err := reads.wait(); !errors.Is(err, failed) {
		t.Fatalf("err = %v, want the read that failed", err)
	}
	if took := time.Since(begun); took >= outlasts {
		t.Fatalf("waited %s for a read whose answer nothing uses", took)
	}
}

// Reads that all succeed are not stopped, and the context they shared ends
// only with stop.
func TestReadsThatSucceedAreLeftToFinish(t *testing.T) {
	t.Parallel()
	reads, ctx := readsWithin(context.Background())
	done := 0
	for range 3 {
		reads.do(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			reads.mu.Lock()
			defer reads.mu.Unlock()
			done++
			return nil
		})
	}
	if err := reads.wait(); err != nil || done != 3 || ctx.Err() != nil {
		t.Fatalf("err = %v, done = %d, context = %v", err, done, ctx.Err())
	}
	reads.stop()
	if ctx.Err() == nil {
		t.Fatal("stop left the reads' context going")
	}
}
