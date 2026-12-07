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
	// Secret signs a webhook's body; Token authenticates to ntfy.
	Secret, Token string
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
		return fmt.Errorf("%s is not set in the action step's environment", destination.Variable)
	}
	lines := make([]string, len(items))
	for i, item := range items {
		lines[i] = "- " + item.Text
	}
	text := "Merge queue on " + n.Repository + ":\n" + strings.Join(lines, "\n")
	header := http.Header{"Content-Type": {"application/json"}}
	var body []byte
	switch destination.Kind {
	case Slack:
		body, _ = json.Marshal(map[string]string{"text": text})
	case Discord:
		// Discord would ping a mention; the queue only reports.
		body, _ = json.Marshal(map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}}})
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

// Sign is a webhook body's signature header value.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
