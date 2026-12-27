package domain_test

import (
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The state file is shared with the Python implementation (v1.x), which
// wrote its times with datetime.isoformat: UTC, to the second, +00:00.
func TestATimestampIsWrittenAsThePythonImplementationWroteIt(t *testing.T) {
	t.Parallel()
	const recorded = "2026-01-01T00:10:00+00:00"
	elsewhere := time.Date(2025, time.December, 31, 19, 10, 0, 999, time.FixedZone("EST", -5*60*60))
	if got := domain.Timestamp(elsewhere); got != recorded {
		t.Fatalf("Timestamp = %s, want %s", got, recorded)
	}
	// What the queue writes it reads back: every reader parses RFC 3339.
	read, err := time.Parse(time.RFC3339, recorded)
	if err != nil || !read.Equal(elsewhere.Truncate(time.Second)) {
		t.Fatalf("read back %v, %v", read, err)
	}
}
