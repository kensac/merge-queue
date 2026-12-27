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

// Every table of the dashboard and the job summary writes its times with
// humanDuration: to the minute, never "0m", and in whole days from two.
func TestADurationIsWrittenToTheMinuteAndInDaysFromTwo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		duration time.Duration
		want     string
	}{
		{-time.Minute, "-"},
		{0, "-"},
		{time.Second, "1m"},
		{59 * time.Second, "1m"},
		{time.Minute, "1m"},
		{59*time.Minute + 59*time.Second, "59m"},
		{time.Hour, "1h 0m"},
		{90 * time.Minute, "1h 30m"},
		{day - time.Second, "23h 59m"},
		{day, "1 day"},
		{2*day - time.Minute, "1 day"},
		{2 * day, "2 days"},
		{3*day - time.Second, "2 days"},
		{AnalyticsWindow, "7 days"},
	}
	for _, tc := range cases {
		if got := humanDuration(tc.duration); got != tc.want {
			t.Errorf("humanDuration(%s) = %q, want %q", tc.duration, got, tc.want)
		}
	}
}

// The dashboard's badge and its flaky checks section say "this week" in
// words, where the summary below them prints the window.
func TestTheAnalyticsWindowIsTheWeekTheDashboardNames(t *testing.T) {
	t.Parallel()
	if AnalyticsWindow != 7*day {
		t.Fatalf("the analytics sum up %s, and the dashboard calls it this week", humanDuration(AnalyticsWindow))
	}
}

// A batch's ETA is what is left of how long recent batches took: none
// without a recent batch or a time it was formed, "any minute" once it has
// taken that long, and nothing at all in the render that leaves times out.
func TestABatchsETAIsWhatIsLeftOfTheTypicalDuration(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 14, 12, 0, 0, 0, time.UTC)
	formed := func(ago time.Duration) *Batch {
		return &Batch{ID: 1, CreatedAt: now.Add(-ago).Format(time.RFC3339)}
	}
	cases := map[string]struct {
		batch   *Batch
		typical time.Duration
		render  dashboardRender
		want    string
	}{
		"time left":                        {batch: formed(4 * time.Minute), typical: 10 * time.Minute, render: renderFull, want: "~6m"},
		"a minute left":                    {batch: formed(9 * time.Minute), typical: 10 * time.Minute, render: renderFull, want: "any minute"},
		"just over a minute left":          {batch: formed(9*time.Minute - time.Second), typical: 10 * time.Minute, render: renderFull, want: "~1m"},
		"longer than is typical":           {batch: formed(time.Hour), typical: 10 * time.Minute, render: renderFull, want: "any minute"},
		"no batch landed recently":         {batch: formed(4 * time.Minute), typical: 0, render: renderFull, want: "-"},
		"a batch formed no one knows when": {batch: &Batch{ID: 1}, typical: 10 * time.Minute, render: renderTimes, want: "-"},
		"the render without times":         {batch: formed(4 * time.Minute), typical: 10 * time.Minute, render: renderStable, want: ""},
	}
	for name, tc := range cases {
		d := &dashboard{now: now, render: tc.render}
		if got := d.eta(tc.batch, tc.typical); got != tc.want {
			t.Errorf("%s: eta = %q, want %q", name, got, tc.want)
		}
	}
}
