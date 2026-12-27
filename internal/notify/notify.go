// Package notify tells people what the queue did: Slack and Discord
// incoming webhooks, an ntfy topic, and a generic webhook taking signed
// JSON ([notify]).
//
// Each reconcile sends at most one message to each destination, listing what
// happened, and only once its state is saved, so a reconcile that lost a race
// for the state tells no one. Delivery is best effort: a failure is reported,
// not retried, and never fails the reconcile.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Kind is a destination's kind, a key of [notify].
type Kind string

// The kinds of destination.
const (
	Slack   Kind = "slack"
	Discord Kind = "discord"
	Ntfy    Kind = "ntfy"
	Webhook Kind = "webhook"
)

// Kinds are every kind of destination.
var Kinds = []Kind{Slack, Discord, Ntfy, Webhook}

// The kinds of event a destination is told about ([notify] events).
const (
	Landed   = "landed"
	Evicted  = "evicted"
	Flaky    = "flaky"
	Frozen   = "frozen"
	Unfrozen = "unfrozen"
)

// EventKinds are every kind of event, and the default.
var EventKinds = []string{Landed, Evicted, Flaky, Frozen, Unfrozen}

// SignatureHeader carries a webhook body's HMAC-SHA256, keyed by
// [notify] webhook_secret's secret, as sha256=<hex>.
const SignatureHeader = "X-Merge-Queue-Signature-256"

// Timeout bounds one delivery.
const Timeout = 10 * time.Second

// Destination is where to send: Variable names the environment variable that
// held URL, which is a secret (a webhook URL is its own credential).
type Destination struct {
	Kind     Kind
	Variable string
	URL      string
	// Secret signs a webhook's body, from the variable SecretVariable names
	// ([notify] webhook_secret); Token authenticates to ntfy, from the
	// variable TokenVariable names ([notify] ntfy_token). A variable named
	// but unset sends nothing: a webhook configured to be signed is never
	// sent unsigned.
	SecretVariable, Secret string
	TokenVariable, Token   string
}

// Notifier implements the executor's port.
type Notifier struct {
	Repository   string
	Destinations []Destination
	// Events are the kinds of event sent; empty is all.
	Events []string
	Client *http.Client
}

// Item is one thing that happened, as a generic webhook receives it.
type Item struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Payload is a generic webhook's body.
type Payload struct {
	Repository string `json:"repository"`
	Items      []Item `json:"items"`
}

// KindOf is the kind of an event worth telling people about, or "".
func KindOf(event domain.Event) string {
	switch e := event.(type) {
	case domain.BatchLanded, domain.BatchLandedThrough:
		return Landed
	case domain.EntryDeparted:
		if e.Reason.Evicted() {
			return Evicted
		}
	case domain.FlakeRecorded:
		return Flaky
	case domain.QueueFrozen:
		return Frozen
	case domain.QueueUnfrozen:
		return Unfrozen
	}
	return ""
}

// Notify sends the events worth telling to every destination.
func (n Notifier) Notify(ctx context.Context, events []domain.Event) error {
	var items []Item
	for _, event := range events {
		kind := KindOf(event)
		if kind != "" && (len(n.Events) == 0 || slices.Contains(n.Events, kind)) {
			items = append(items, Item{Kind: kind, Text: event.Describe()})
		}
	}
	if len(items) == 0 {
		return nil
	}
	var errs []error
	for _, destination := range n.Destinations {
		if err := n.send(ctx, destination, items); err != nil {
			errs = append(errs, fmt.Errorf("[notify] %s: %w", destination.Kind, err))
		}
	}
	return errors.Join(errs...)
}

func (n Notifier) send(ctx context.Context, destination Destination, items []Item) error {
	if destination.URL == "" {
		return unset(destination.Variable)
	}
	if destination.SecretVariable != "" && destination.Secret == "" {
		return unset(destination.SecretVariable)
	}
	if destination.TokenVariable != "" && destination.Token == "" {
		return unset(destination.TokenVariable)
	}
	lines := make([]string, len(items))
	for i, item := range items {
		lines[i] = "- " + item.Text
	}
	heading := "Merge queue on " + n.Repository + ":\n"
	text := heading + strings.Join(lines, "\n")
	header := http.Header{"Content-Type": {"application/json"}}
	var body []byte
	switch destination.Kind {
	case Slack:
		body, _ = json.Marshal(map[string]string{"text": slackEscaper.Replace(text)})
	case Discord:
		// Discord would ping a mention; the queue only reports.
		body, _ = json.Marshal(map[string]any{"content": fit(heading, lines, discordLimit), "allowed_mentions": map[string]any{"parse": []string{}}})
	case Ntfy:
		body = []byte(strings.Join(lines, "\n"))
		header.Set("Content-Type", "text/plain")
		header.Set("Title", "Merge queue on "+n.Repository)
		if destination.Token != "" {
			header.Set("Authorization", "Bearer "+destination.Token)
		}
	case Webhook:
		body, _ = json.Marshal(Payload{Repository: n.Repository, Items: items})
		if destination.Secret != "" {
			header.Set(SignatureHeader, Sign(destination.Secret, body))
		}
	default:
		return fmt.Errorf("unknown kind %q", destination.Kind)
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, destination.URL, bytes.NewReader(body))
	if err != nil {
		// The URL is a secret: say which variable held it, not what it was.
		return fmt.Errorf("%s does not hold a URL", destination.Variable)
	}
	request.Header = header
	client := n.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		// A *url.Error quotes the URL, which is a secret.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("sending to %s: %w", destination.Variable, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 500))
		return fmt.Errorf("sending to %s: %s: %s", destination.Variable, response.Status, strings.TrimSpace(string(detail)))
	}
	return nil
}

// slackEscaper makes text Slack shows as it is. Slack reads <!channel>,
// <@U123> and <url|text> in a message as a ping or a link, and what happened
// names things their authors chose (a conflicting path, a freezing issue's
// title); the queue only reports. These three are the characters Slack says
// to escape, and the only ones (https://api.slack.com/reference/surfaces/formatting#escaping).
var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func unset(variable string) error {
	return fmt.Errorf("%s is not set in the action step's environment", variable)
}

// discordLimit is the most characters (runes) Discord takes in a message's
// content; it refuses a longer one whole.
const discordLimit = 2000

// fit is heading and the lines, one to a line, in at most limit runes: the
// whole lines that fit, then "- ... and N more" for those left out. A first
// line too long by itself is cut, ending in an ellipsis.
func fit(heading string, lines []string, limit int) string {
	if text := heading + strings.Join(lines, "\n"); utf8.RuneCountInString(text) <= limit {
		return text
	}
	more := func(left int) string { return fmt.Sprintf("- ... and %d more", left) }
	room := limit - utf8.RuneCountInString(heading)
	kept := 0
	for used := 0; kept < len(lines); kept++ {
		// Each line kept leaves room for its newline and the marker's.
		used += utf8.RuneCountInString(lines[kept]) + 1
		if used+utf8.RuneCountInString(more(len(lines)-kept-1)) > room {
			break
		}
	}
	if kept > 0 {
		return heading + strings.Join(lines[:kept], "\n") + "\n" + more(len(lines)-kept)
	}
	tail := ""
	if len(lines) > 1 {
		tail = "\n" + more(len(lines)-1)
	}
	first := []rune(lines[0])
	if cut := room - utf8.RuneCountInString(tail) - 1; cut > 0 && cut < len(first) {
		first = append(first[:cut], '…')
	}
	return heading + string(first) + tail
}

// Sign is a webhook body's signature header value.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
