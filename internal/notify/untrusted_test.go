package notify_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

// What happened names things their authors chose: a conflicting path, a
// freezing issue's title. Slack reads <!channel>, <@U123> and <url|text> in
// a message as a ping or a link, so a pull request with a file of that name
// would have the queue ping the channel it reports to.
func TestSlackGetsTextItCannotReadAsMarkup(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{
		{Kind: notify.Slack, Variable: "SLACK", URL: s.URL},
	}}
	err := n.Notify(context.Background(), []domain.Event{
		domain.EntryDeparted{Entry: 4, Reason: domain.EvictedWorkflowChange, Detail: ".github/workflows/<!channel>.yml"},
		domain.QueueFrozen{Freezes: []domain.Freeze{{Issue: 9, Title: "R&D <https://example.com|sign in>"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var message map[string]string
	if err := json.Unmarshal([]byte(got()[0].body), &message); err != nil {
		t.Fatal(err)
	}
	want := "Merge queue on o/r:\n" +
		"- evicted #4: " + domain.EvictedWorkflowChange.Text() + " (.github/workflows/&lt;!channel&gt;.yml)\n" +
		"- froze the queue for #9 (R&amp;D &lt;https://example.com|sign in&gt;): it lands nothing until each is unfrozen or closed"
	if message["text"] != want {
		t.Fatalf("text = %q\nwant   %q", message["text"], want)
	}
}
