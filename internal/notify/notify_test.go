package notify_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

type received struct {
	header http.Header
	body   string
}

func server(t *testing.T, status int) (*httptest.Server, func() []received) {
	t.Helper()
	var mu sync.Mutex
	var got []received
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, received{r.Header, string(body)})
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte("nope"))
	}))
	t.Cleanup(s.Close)
	return s, func() []received { mu.Lock(); defer mu.Unlock(); return copied(got) }
}

func copied(r []received) []received { return append([]received(nil), r...) }

var happened = []domain.Event{
	domain.EntryQueued{Entry: 1},
	domain.BatchLanded{Batch: &domain.Batch{ID: 3, Entries: []domain.PullRequestNumber{1, 2}, Candidate: "abcdef1234"}},
	domain.EntryDeparted{Entry: 4, Reason: domain.EvictedConflict},
	domain.EntryDeparted{Entry: 5, Reason: domain.WithdrawnClosed},
	domain.FlakeRecorded{Batch: &domain.Batch{ID: 3}, Checks: []domain.CheckName{"e2e"}},
	domain.QueueFrozen{Freezes: []domain.Freeze{{Issue: 9, Title: "Release"}}},
	domain.QueueUnfrozen{},
}

func TestEachDestinationGetsOneMessageInItsOwnShape(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{
		{Kind: notify.Slack, Variable: "SLACK", URL: s.URL + "/slack"},
		{Kind: notify.Discord, Variable: "DISCORD", URL: s.URL + "/discord"},
		{Kind: notify.Ntfy, Variable: "NTFY", URL: s.URL + "/topic", Token: "tk"},
		{Kind: notify.Webhook, Variable: "HOOK", URL: s.URL + "/hook", Secret: "shh"},
	}}
	if err := n.Notify(context.Background(), happened); err != nil {
		t.Fatal(err)
	}
	messages := got()
	if len(messages) != 4 {
		t.Fatalf("%d messages", len(messages))
	}
	var slack map[string]string
	if err := json.Unmarshal([]byte(messages[0].body), &slack); err != nil || !strings.HasPrefix(slack["text"], "Merge queue on o/r:\n- landed batch 3") ||
		strings.Contains(slack["text"], "queued #1") || strings.Contains(slack["text"], "#5") || strings.Count(slack["text"], "\n- ") != 5 {
		t.Errorf("slack: %s", messages[0].body)
	}
	if !strings.Contains(messages[1].body, `"content":"Merge queue on o/r`) || !strings.Contains(messages[1].body, `"allowed_mentions":{"parse":[]}`) {
		t.Errorf("discord: %s", messages[1].body)
	}
	if ntfy := messages[2]; ntfy.header.Get("Title") != "Merge queue on o/r" || ntfy.header.Get("Authorization") != "Bearer tk" ||
		!strings.HasPrefix(ntfy.body, "- landed batch 3") {
		t.Errorf("ntfy: %v %s", ntfy.header, ntfy.body)
	}
	hook := messages[3]
	if hook.header.Get(notify.SignatureHeader) != notify.Sign("shh", []byte(hook.body)) {
		t.Errorf("webhook signature %q", hook.header.Get(notify.SignatureHeader))
	}
	var payload notify.Payload
	if err := json.Unmarshal([]byte(hook.body), &payload); err != nil || payload.Repository != "o/r" || len(payload.Items) != 5 ||
		payload.Items[1].Kind != notify.Evicted || payload.Items[4].Kind != notify.Unfrozen {
		t.Errorf("webhook payload %+v", payload)
	}
}

func TestOnlyTheChosenEventsAreSent(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	n := notify.Notifier{Repository: "o/r", Events: []string{notify.Frozen},
		Destinations: []notify.Destination{{Kind: notify.Slack, Variable: "SLACK", URL: s.URL}}}
	if err := n.Notify(context.Background(), happened[:2]); err != nil || len(got()) != 0 {
		t.Fatalf("sent %d for nothing chosen: %v", len(got()), err)
	}
	if err := n.Notify(context.Background(), happened); err != nil || len(got()) != 1 || strings.Contains(got()[0].body, "landed") {
		t.Fatalf("sent %v: %v", got(), err)
	}
}

func TestAFailedDeliveryNamesTheVariableNotTheURL(t *testing.T) {
	t.Parallel()
	s, _ := server(t, http.StatusForbidden)
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{
		{Kind: notify.Slack, Variable: "SLACK", URL: s.URL + "/secret-path"},
		{Kind: notify.Discord, Variable: "DISCORD"},
		{Kind: notify.Webhook, Variable: "HOOK", URL: "http://127.0.0.1:1/secret-path"},
		{Kind: notify.Ntfy, Variable: "NTFY", URL: "://secret-path"},
		{Kind: "pigeon", Variable: "PIGEON", URL: s.URL},
	}}
	err := n.Notify(context.Background(), happened)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"[notify] slack: sending to SLACK: 403 Forbidden: nope", "DISCORD is not set",
		"[notify] webhook: sending to HOOK", "NTFY does not hold a URL", `unknown kind "pigeon"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "secret-path") {
		t.Errorf("the error leaks the URL: %v", err)
	}
}
