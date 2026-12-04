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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest a service takes to take a result posted to its webhook
const webhookLimit = 30 * time.Second

// Most bytes of a service's refusal read into what the delivery says
const webhookRefusal = 2048

// What a webhook of a service is handed: the result as text, which the incoming webhooks of Teams and Slack read, and what it is of
type posted struct {
	// Id of the result, the same for each try of it, by which a service tells a result sent again from a new one
	ID      string `json:"id,omitempty"`
	Text    string `json:"text"`
	Title   string `json:"title,omitempty"`
	Source  string `json:"source,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Session string `json:"session,omitempty"`
	Failure bool   `json:"failure,omitempty"`
}

// The address of a webhook: https, or http to this computer alone
func checkWebhook(_ *config.Config, rest string) error {
	address, err := url.Parse(strings.TrimSpace(rest))
	switch {
	case err != nil || address.Host == "":
		return runner.Permanent(fmt.Errorf("%s is not a webhook address. Use a full address such as https://example.com/hooks/123.", rest))
	case address.Scheme == "https":
		return nil
	case address.Scheme == "http" && httpx.Loopback(address.Hostname()):
		return nil
	}
	return runner.Permanent(errors.New("A webhook is posted to over https, so what is delivered can't be read on the way. Give its https address."))
}

// Posts the result as JSON to the webhook: a refusal of the service is final, a failure to reach it or an answer of 429 or 5xx is tried
// again by the runner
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
	// The same result tried again carries the same key, which a service that keeps them takes once
	if delivery.ID != "" {
		request.Header.Set("Idempotency-Key", delivery.ID)
	}
	client := httpx.Client(cfg.Getenv, webhookLimit)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	answer, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("The webhook could not be reached: %s", httpx.Unaddressed(err).Error())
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
	failed := fmt.Errorf("The webhook answered %d %s. %s", answer.StatusCode, http.StatusText(answer.StatusCode), strs.Line(reason))
	if httpx.Retried(answer.StatusCode, answer.Header) {
		// The wait the service asks for is the one the runner takes before it tries again
		if wait, ok := httpx.RetryAfter(answer.Header.Get("Retry-After")); ok {
			return runner.Later(failed, wait)
		}
		return failed
	}
	return runner.Permanent(failed)
}
