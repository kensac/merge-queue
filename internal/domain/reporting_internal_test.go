package domain

import (
	"testing"
	"time"
)

// minutes is the durations 1m, 2m, ... up to count minutes.
func minutes(count int) []time.Duration {
	durations := make([]time.Duration, count)
	for i := range durations {
		durations[i] = time.Duration(i+1) * time.Minute
	}
	return durations
}

// The percentiles are the value at index n*percent/100, or the last: the
// upper median of an even count, and for the 90th of ten or twenty values
// the one above the nearest rank. These are the figures the queue has always
// reported.
func TestAPercentileIsTheValueThatFarThroughTheSortedOnes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		count, percent int
		want           time.Duration
	}{
		{count: 0, percent: medianPercent, want: 0},
		{count: 0, percent: p90Percent, want: 0},
		{count: 1, percent: medianPercent, want: time.Minute},
		{count: 1, percent: p90Percent, want: time.Minute},
		{count: 2, percent: medianPercent, want: 2 * time.Minute},
		{count: 3, percent: medianPercent, want: 2 * time.Minute},
		{count: 3, percent: p90Percent, want: 3 * time.Minute},
		{count: 10, percent: medianPercent, want: 6 * time.Minute},
		{count: 10, percent: p90Percent, want: 10 * time.Minute},
		{count: 20, percent: medianPercent, want: 11 * time.Minute},
		{count: 20, percent: p90Percent, want: 19 * time.Minute},
	}
	for _, tc := range cases {
		if got := percentile(minutes(tc.count), tc.percent); got != tc.want {
			t.Errorf("percentile %d of %d values = %s, want %s", tc.percent, tc.count, got, tc.want)
		}
	}
}

// The median sorts a copy: the charts hand it a day's waits in the order
// they landed.
func TestTheMedianLeavesItsDurationsInTheirOrder(t *testing.T) {
	t.Parallel()
	waits := []time.Duration{3 * time.Minute, time.Minute, 2 * time.Minute}
	if got := median(waits); got != 2*time.Minute {
		t.Errorf("median = %s", got)
	}
	if waits[0] != 3*time.Minute {
		t.Errorf("the median sorted its argument: %v", waits)
	}
}
