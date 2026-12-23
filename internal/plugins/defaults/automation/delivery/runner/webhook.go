package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// webhookLimit is the HTTP timeout for webhook deliveries.
const webhookLimit = 30 * time.Second

// webhookRefusal caps error body bytes read from a rejected webhook response.
const webhookRefusal = 2048

// posted is the JSON payload sent to incoming webhooks.
type posted struct {
	// ID deduplicates retried deliveries on supporting webhook receivers.
	ID      string `json:"id,omitempty"`
	Text    string `json:"text"`
	Title   string `json:"title,omitempty"`
	Source  string `json:"source,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Session string `json:"session,omitempty"`
	Failure bool   `json:"failure,omitempty"`
}

// checkWebhook validates that a webhook URL uses HTTPS or loopback HTTP.
func checkWebhook(_ *config.Config, rest string) error {
	address, err := url.Parse(strings.TrimSpace(rest))
	switch {
	case err != nil || address.Host == "":
		return runner.Permanent(fmt.Errorf("%s is not a valid webhook URL. Use a full URL such as https://example.com/hooks/123.", rest))
	case address.Scheme == "https":
		return nil
	case address.Scheme == "http" && httpx.Loopback(address.Hostname()):
		return nil
	}
	return runner.Permanent(errors.New("Webhooks must use https (or http for localhost). Provide an https URL."))
}

// webhook posts the delivery JSON payload, returning permanent errors on 4xx rejections and retryable errors on 429/5xx or network failures.
func (t targets) webhook(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	if err := checkWebhook(cfg, rest); err != nil {
		return err
	}
	text := strings.TrimSpace(delivery.Text)
	if heading := delivery.Heading(); heading != "" {
		text = "**" + heading + "**\n\n" + text
	}
	body, err := json.Marshal(posted{ID: delivery.ID, Text: text, Title: delivery.Title, Source: delivery.Source, Origin: delivery.Origin,
		Session: delivery.Session, Failure: delivery.Failure})
	if err != nil {
		return runner.Permanent(err)
	}
	ctx, cancel := context.WithTimeout(ctx, webhookLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(rest), bytes.NewReader(body))
	if err != nil {
		return runner.Permanent(err)
	}
	request.Header.Set("Content-Type", "application/json")
	// Send delivery ID as Idempotency-Key so receivers can deduplicate retries.
	if delivery.ID != "" {
		request.Header.Set("Idempotency-Key", delivery.ID)
	}
	client := httpx.Client(cfg.Getenv, webhookLimit)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	answer, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("Webhook unreachable: %s", httpx.Unaddressed(err).Error())
	}
	defer answer.Body.Close()
	said, _ := io.ReadAll(io.LimitReader(answer.Body, webhookRefusal))
	if answer.StatusCode >= 200 && answer.StatusCode < 300 {
		return nil
	}
	var parsed any
	reason := strings.TrimSpace(strings.ToValidUTF8(string(said), ""))
	if json.Unmarshal(said, &parsed) == nil {
		reason = strs.Filled(httpx.Message(parsed), reason)
	}
	failed := fmt.Errorf("Webhook returned %d %s. %s", answer.StatusCode, http.StatusText(answer.StatusCode), strs.Line(reason))
	if httpx.Retried(answer.StatusCode, answer.Header) {
		// Respect Retry-After delay when provided by the receiver.
		if wait, ok := httpx.RetryAfter(answer.Header.Get("Retry-After")); ok {
			return runner.Later(failed, wait)
		}
		return failed
	}
	return runner.Permanent(failed)
}
