package notify_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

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

// Landing through a later batch is recorded before the base is asked to move,
// so it tells no one by itself: a refused landing is no landing, and one that
// happened is told once for each batch, by the batch's own event.
func TestLandingThroughALaterBatchIsToldOnlyOnceTheBaseMoved(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{{Kind: notify.Webhook, Variable: "HOOK", URL: s.URL}}}
	first := &domain.Batch{ID: 1, Entries: []domain.PullRequestNumber{1}, Candidate: "abcdef1234"}
	second := &domain.Batch{ID: 2, Entries: []domain.PullRequestNumber{2}, Candidate: "1234abcdef"}
	through := domain.BatchLandedThrough{Batches: []*domain.Batch{first}, Through: second, Why: "optimistic"}
	if err := n.Notify(context.Background(), []domain.Event{through}); err != nil || len(got()) != 0 {
		t.Fatalf("sent %v for a landing not yet made: %v", got(), err)
	}
	landed := []domain.Event{through, domain.BatchLanded{Batch: first}, domain.BatchLanded{Batch: second}}
	if err := n.Notify(context.Background(), landed); err != nil || len(got()) != 1 {
		t.Fatalf("sent %v: %v", got(), err)
	}
	var payload notify.Payload
	if err := json.Unmarshal([]byte(got()[0].body), &payload); err != nil || len(payload.Items) != 2 ||
		!strings.HasPrefix(payload.Items[0].Text, "landed batch 1") || !strings.HasPrefix(payload.Items[1].Text, "landed batch 2") {
		t.Fatalf("payload %+v: %v", payload, err)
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

// A secret or token named in [notify] but unset in the action step's
// environment is a warning, and nothing is sent: a webhook configured to be
// signed is never sent unsigned.
func TestANamedSecretThatIsUnsetSendsNothing(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{
		{Kind: notify.Webhook, Variable: "HOOK", URL: s.URL, SecretVariable: "HOOK_SECRET"},
		{Kind: notify.Ntfy, Variable: "NTFY", URL: s.URL, TokenVariable: "NTFY_TOKEN"},
	}}
	err := n.Notify(context.Background(), happened)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"[notify] webhook: HOOK_SECRET is not set in the action step's environment",
		"[notify] ntfy: NTFY_TOKEN is not set in the action step's environment"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if sent := got(); len(sent) != 0 {
		t.Fatalf("sent %d messages without their secrets", len(sent))
	}
}

// Discord refuses content over 2,000 characters, so a long message keeps the
// whole items that fit and says how many it left out.
func TestALongDiscordMessageIsCutToDiscordsLimit(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	events := []domain.Event{domain.BatchLanded{Batch: &domain.Batch{ID: 3, Entries: []domain.PullRequestNumber{1}, Candidate: "abcdef1234"}}}
	const evicted = 40
	for i := range evicted {
		events = append(events, domain.EntryDeparted{Entry: domain.PullRequestNumber(10 + i), Reason: domain.EvictedConflict,
			Detail: "the base moved under it and a file it changes no longer applies, " + strings.Repeat("é", 40)})
	}
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{
		{Kind: notify.Discord, Variable: "DISCORD", URL: s.URL},
		{Kind: notify.Slack, Variable: "SLACK", URL: s.URL},
	}}
	if err := n.Notify(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	messages := got()
	var discord struct{ Content string }
	if err := json.Unmarshal([]byte(messages[0].body), &discord); err != nil {
		t.Fatal(err)
	}
	content := discord.Content
	if n := utf8.RuneCountInString(content); n > 2000 {
		t.Fatalf("%d characters", n)
	}
	lines := strings.Split(content, "\n")
	kept := len(lines) - 3 // the header, the landing and the marker
	if !strings.HasPrefix(lines[1], "- landed batch 3") || kept < 1 ||
		lines[len(lines)-1] != fmt.Sprintf("- ... and %d more", evicted-kept) {
		t.Fatalf("content:\n%s", content)
	}
	for _, line := range lines[2 : len(lines)-1] {
		if !strings.HasSuffix(line, strings.Repeat("é", 40)+")") {
			t.Fatalf("a line is cut: %q", line)
		}
	}
	var slack map[string]string
	if err := json.Unmarshal([]byte(messages[1].body), &slack); err != nil || strings.Count(slack["text"], "\n- ") != 1+evicted {
		t.Fatalf("slack lost items: %s", messages[1].body)
	}
}

// An item too long for Discord on its own is cut, marked with an ellipsis.
func TestADiscordItemLongerThanTheLimitIsCut(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{{Kind: notify.Discord, Variable: "DISCORD", URL: s.URL}}}
	events := []domain.Event{
		domain.EntryDeparted{Entry: 4, Reason: domain.EvictedConflict, Detail: strings.Repeat("x", 3000)},
		domain.EntryDeparted{Entry: 5, Reason: domain.EvictedConflict},
	}
	if err := n.Notify(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	var discord struct{ Content string }
	if err := json.Unmarshal([]byte(got()[0].body), &discord); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(discord.Content, "\n")
	if utf8.RuneCountInString(discord.Content) > 2000 || len(lines) != 3 ||
		!strings.HasPrefix(lines[1], "- evicted #4") || !strings.HasSuffix(lines[1], "…") || lines[2] != "- ... and 1 more" {
		t.Fatalf("content:\n%s", discord.Content)
	}
}

// ntfy takes 4,096 bytes as a message and makes a longer body an attachment,
// so a long message is fitted in bytes, never splitting a character.
func TestALongNtfyMessageIsCutToNtfysLimitInBytes(t *testing.T) {
	t.Parallel()
	const limit = 4096
	many := []domain.Event{domain.BatchLanded{Batch: &domain.Batch{ID: 3, Entries: []domain.PullRequestNumber{1}, Candidate: "abcdef1234"}}}
	const evicted = 40
	for i := range evicted {
		many = append(many, domain.EntryDeparted{Entry: domain.PullRequestNumber(10 + i), Reason: domain.EvictedConflict,
			Detail: "a file it changes no longer applies, " + strings.Repeat("é", 60)})
	}
	one := []domain.Event{
		domain.EntryDeparted{Entry: 4, Reason: domain.EvictedConflict, Detail: "x" + strings.Repeat("é", 3000)},
		domain.EntryDeparted{Entry: 5, Reason: domain.EvictedConflict},
	}
	for name, tc := range map[string]struct {
		events []domain.Event
		last   string
	}{
		"many items":    {many, ""},
		"one long item": {one, "- ... and 1 more"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, got := server(t, http.StatusOK)
			n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{{Kind: notify.Ntfy, Variable: "NTFY", URL: s.URL}}}
			if err := n.Notify(context.Background(), tc.events); err != nil {
				t.Fatal(err)
			}
			body := got()[0].body
			lines := strings.Split(body, "\n")
			if len(body) > limit || !utf8.ValidString(body) || !strings.HasPrefix(lines[0], "- ") {
				t.Fatalf("%d bytes, valid UTF-8 %v:\n%s", len(body), utf8.ValidString(body), body)
			}
			want := tc.last
			if want == "" {
				kept := len(lines) - 1 // all but the marker
				want = fmt.Sprintf("- ... and %d more", len(tc.events)-kept)
				if kept < 2 || !strings.HasSuffix(lines[kept-1], "é)") {
					t.Fatalf("kept %d lines, the last cut:\n%s", kept, body)
				}
			} else if !strings.HasSuffix(lines[0], "é…") || len(body) < limit-len("é") {
				t.Fatalf("the long item is not cut to the limit (%d bytes):\n%s", len(body), body)
			}
			if lines[len(lines)-1] != want {
				t.Fatalf("last line %q, want %q", lines[len(lines)-1], want)
			}
		})
	}
}

// Slack reads <!channel>, <@U…> and <url|text> in a message's text, and asks
// for &, < and > to be escaped. What the queue reports holds text other
// people wrote, so it is escaped, for Slack only.
func TestSlackTextIsEscapedSoATitleCannotPingAChannel(t *testing.T) {
	t.Parallel()
	s, got := server(t, http.StatusOK)
	n := notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{
		{Kind: notify.Slack, Variable: "SLACK", URL: s.URL},
		{Kind: notify.Webhook, Variable: "HOOK", URL: s.URL},
		{Kind: notify.Ntfy, Variable: "NTFY", URL: s.URL},
	}}
	frozen := []domain.Event{domain.QueueFrozen{Freezes: []domain.Freeze{{Issue: 9, Title: "<!channel> release & freeze"}}}}
	if err := n.Notify(context.Background(), frozen); err != nil {
		t.Fatal(err)
	}
	messages := got()
	var slack map[string]string
	if err := json.Unmarshal([]byte(messages[0].body), &slack); err != nil {
		t.Fatal(err)
	}
	if text := slack["text"]; !strings.Contains(text, "&lt;!channel&gt; release &amp; freeze") || strings.ContainsAny(text, "<>") {
		t.Errorf("slack text %q", text)
	}
	var payload notify.Payload
	if err := json.Unmarshal([]byte(messages[1].body), &payload); err != nil || !strings.Contains(payload.Items[0].Text, "<!channel> release & freeze") {
		t.Errorf("webhook payload %+v: %v", payload, err)
	}
	if !strings.Contains(messages[2].body, "<!channel> release & freeze") {
		t.Errorf("ntfy body %q", messages[2].body)
	}
}
