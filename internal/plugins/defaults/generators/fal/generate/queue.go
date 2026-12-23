package generate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const (
	// pollEvery is the interval between queue status checks.
	pollEvery = 2 * time.Second
	// submitTimeout is the HTTP timeout for submitting a job to the queue.
	submitTimeout = 120 * time.Second
	// Retry limits and backoff bounds in seconds for transient queue errors.
	maxRetries = 10
	baseDelay  = 0.1
	maxDelay   = 30.0
	userAgent  = "icebath-fal"
)

// key returns the FAL API key, joining KeyID and KeySecret if APIKey is empty.
func key(cfg *config.Config) string {
	if key := strings.TrimSpace(cfg.GetString(falconfig.APIKey)); key != "" {
		return key
	}
	id, secret := strings.TrimSpace(cfg.GetString(falconfig.KeyID)), strings.TrimSpace(cfg.GetString(falconfig.KeySecret))
	if id != "" && secret != "" {
		return id + ":" + secret
	}
	return ""
}

// ready reports whether a FAL API key is configured.
func ready(cfg *config.Config) bool {
	return key(cfg) != ""
}

// queue returns the base FAL queue URL from settings, defaulting to fal.run. A host given as a full URL (a self-hosted queue-compatible
// proxy) is the queue origin as written; a bare host is reached as https://queue.<host>.
func queue(cfg *config.Config) string {
	host := cmp.Or(strings.TrimSpace(cfg.GetString(falconfig.RunHost)), falconfig.QueueRun)
	if strings.Contains(host, "://") {
		return strings.TrimRight(host, "/") + "/"
	}
	return "https://queue." + host + "/"
}

// statusError represents a non-2xx FAL HTTP response with message and raw body.
type statusError struct {
	Status  int
	Message string
	Body    string
	// After is the wait a refusal asked for in Retry-After, or zero when it gave none.
	After time.Duration
}

func (e *statusError) Error() string { return e.Message }

// permanent wraps an error that send must not retry.
type permanent struct{ err error }

func (e permanent) Error() string { return e.err.Error() }
func (e permanent) Unwrap() error { return e.err }

// retryable reports whether a transport or read error from attempt warrants a retry.
func retryable(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[permanent](err); ok {
		return false
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); ok {
		return false
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return false
	}
	if _, ok := errors.AsType[url.EscapeError](err); ok {
		return false
	}
	if _, ok := errors.AsType[url.InvalidHostError](err); ok {
		return false
	}
	if uerr, ok := errors.AsType[*url.Error](err); ok {
		if uerr.Op == "parse" || uerr.Err == nil || strings.Contains(uerr.Err.Error(), "unsupported protocol scheme") {
			return false
		}
		return retryable(uerr.Err)
	}
	return true
}

// errInterrupted is returned when a queued call is canceled mid-flight.
var errInterrupted = errors.New("interrupted")

// handle tracks a submitted FAL queue job and its origin-validated URLs.
type handle struct {
	env                              httpx.Env
	key                              string
	id, response, status, cancelling string
	report                           func(status string)
}

// submit enqueues an application request on the configured FAL queue host.
func submit(ctx context.Context, cfg *config.Config, application string, arguments map[string]any) (*handle, error) {
	k := key(cfg)
	if k == "" {
		return nil, errors.New("Please set the FAL_KEY environment variable to your API key.")
	}
	return enqueue(ctx, cfg.Getenv, k, queue(cfg), application, arguments)
}

// enqueue submits a job to base and verifies that response, status, and cancel URLs share the base origin so the API key is never sent elsewhere.
func enqueue(ctx context.Context, env httpx.Env, key, base, application string, arguments map[string]any) (*handle, error) {
	body, err := json.Marshal(arguments)
	if err != nil {
		return nil, err
	}
	raw, err := send(ctx, env, key, http.MethodPost, base+application, body, submitTimeout, map[string]string{"x-idempotency-key": uuid.NewString()})
	if err != nil {
		return nil, err
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, err
	}
	h := &handle{env: env, key: key}
	for _, field := range []struct {
		name string
		into *string
	}{{"request_id", &h.id}, {"response_url", &h.response}, {"status_url", &h.status}, {"cancel_url", &h.cancelling}} {
		text, ok := reply[field.name].(string)
		if !ok {
			return nil, fmt.Errorf("fal.ai queue response missing %s, cannot track job.", field.name)
		}
		*field.into = text
	}
	for _, field := range []struct{ name, address string }{{"result", h.response}, {"status", h.status}, {"cancel", h.cancelling}} {
		if !httpx.SameBaseOrigin(base, field.address) {
			return nil, strayed(field.name, field.address, base, key)
		}
	}
	return h, nil
}

// strayed formats an error when a queue URL points outside the expected origin, redacting the API key.
func strayed(name, address, base, key string) error {
	at := fmt.Sprintf("%s URL is on %s.", name, origin(address))
	if httpx.BaseHost(address) == "" {
		at = fmt.Sprintf("%s URL has no host.", name)
	}
	return errors.New(hidden(fmt.Sprintf("fal.ai queue returned a %s URL outside queue origin %s, so the job was refused without sending the FAL key there. %s",
		name, origin(base), at), key))
}

// origin returns the scheme, host, and port of address, omitting userinfo, path, and query.
func origin(address string) string {
	o := httpx.BaseOrigin(address)
	shown := net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
	if o.Scheme == "" {
		return shown
	}
	return o.Scheme + "://" + shown
}

// hidden masks the FAL key and its components in both original and lowercase form.
func hidden(text, key string) string {
	known := []string{key, strings.ToLower(key)}
	for part := range strings.SplitSeq(key, ":") {
		known = append(known, part, strings.ToLower(part))
	}
	return redact.Known(text, known...)
}

const (
	// maxWait bounds total queue polling for a single FAL job.
	maxWait = 30 * time.Minute
	// pollTimeout bounds each individual status or result HTTP poll.
	pollTimeout = 30 * time.Second
)

// wait polls the queue until the job completes and returns its result.
func (h *handle) wait(ctx context.Context) (map[string]any, error) {
	return h.waitWithin(ctx, maxWait)
}

// waitWithin polls the queue for up to limit, canceling the remote job if limit expires before completion.
func (h *handle) waitWithin(ctx context.Context, limit time.Duration) (map[string]any, error) {
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	timedOut := func() error {
		h.abandon(ctx)
		return fmt.Errorf("FAL did not finish the job within %s, so it was canceled: %w", limit, context.DeadlineExceeded)
	}
	for {
		raw, err := send(waitCtx, h.env, h.key, http.MethodGet, polled(h.status), nil, pollTimeout, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil, h.stopped(ctx, ctx.Err())
			}
			if waitCtx.Err() != nil {
				return nil, timedOut()
			}
			return nil, err
		}
		var state struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, err
		}
		switch state.Status {
		case "COMPLETED":
			raw, err := send(waitCtx, h.env, h.key, http.MethodGet, h.response, nil, pollTimeout, nil)
			if err != nil {
				if ctx.Err() != nil {
					return nil, h.stopped(ctx, ctx.Err())
				}
				if waitCtx.Err() != nil {
					return nil, timedOut()
				}
				return nil, err
			}
			var result map[string]any
			if err := json.Unmarshal(raw, &result); err != nil {
				return nil, err
			}
			return result, nil
		case "IN_QUEUE", "IN_PROGRESS":
			if h.report != nil {
				h.report(state.Status)
			}
		default:
			return nil, fmt.Errorf("Unknown status: %s", state.Status)
		}
		select {
		case <-ctx.Done():
			return nil, h.stopped(ctx, ctx.Err())
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, h.stopped(ctx, ctx.Err())
			}
			return nil, timedOut()
		case <-time.After(pollEvery):
		}
	}
}

// polled sets logs=0 on the status URL while preserving other query parameters.
func polled(status string) string {
	u, err := url.Parse(status)
	if err != nil {
		return status
	}
	query := u.Query()
	query.Set("logs", "0")
	u.RawQuery = query.Encode()
	return u.String()
}

// abandon sends a best-effort cancel request for the remote FAL job under a short uncanceled timeout.
func (h *handle) abandon(ctx context.Context) {
	cancel, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	send(cancel, h.env, h.key, http.MethodPut, h.cancelling, nil, 0, nil)
}

// stopped cancels the remote FAL job on context cancellation and returns errInterrupted.
func (h *handle) stopped(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	h.abandon(ctx)
	return errInterrupted
}

// reply is one HTTP answer from the FAL queue.
type reply struct {
	status         int
	kind, location string
	// after is the wait the answer asked for in Retry-After, or zero when it gave none.
	after time.Duration
	raw   []byte
}

// send executes an HTTP request with retries on transient errors and redacts the key on failure. A Retry-After on a retried answer
// replaces the backoff; one longer than maxDelay is reported instead of waited out inside a tool call.
func send(ctx context.Context, env httpx.Env, key, method, address string, body []byte, timeout time.Duration, headers map[string]string) ([]byte, error) {
	for retry := 0; ; retry++ {
		got, err := attempt(ctx, env, key, method, address, body, timeout, headers)
		again := err != nil && ctx.Err() == nil && retryable(err) || err == nil && (got.status == 408 || got.status == 409 || got.status == 429 ||
			(got.status == 502 || got.status == 503 || got.status == 504) && !strings.Contains(got.kind, "application/json"))
		if again && err == nil && got.after > time.Duration(maxDelay*float64(time.Second)) {
			again = false
		}
		if !again || retry >= maxRetries {
			if err != nil {
				if perm, ok := errors.AsType[permanent](err); ok {
					return nil, perm.err
				}
				return nil, err
			}
			if got.status < 200 || got.status > 299 {
				return nil, failure(got, key)
			}
			return got.raw, nil
		}
		delay := time.Duration(math.Min(baseDelay*math.Pow(2, float64(retry)), maxDelay) * (0.5 + rand.Float64()) * float64(time.Second))
		if got.after > 0 {
			delay = got.after
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(delay, time.Duration(maxDelay*float64(time.Second)))):
		}
	}
}

// retryAfter parses a Retry-After header given in seconds or as an HTTP date, returning zero when it is absent or unreadable.
func retryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds > 0 {
		return time.Duration(seconds * float64(time.Second))
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}

// attempt performs a single HTTP request without following redirects so the API key is only sent to the target URL.
func attempt(ctx context.Context, env httpx.Env, key, method, address string, body []byte, timeout time.Duration,
	headers map[string]string) (reply, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return reply{}, permanent{err}
	}
	request.Header.Set("Authorization", "Key "+key)
	request.Header.Set("User-Agent", userAgent)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	client := &http.Client{Transport: httpx.Transport(env), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return reply{}, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, generation.MaxReply+1))
	if err != nil {
		return reply{}, err
	}
	if len(raw) > generation.MaxReply {
		return reply{}, permanent{&generation.TooLarge{Most: generation.MaxReply}}
	}
	got := reply{status: response.StatusCode, kind: strings.ToLower(response.Header.Get("Content-Type")), after: retryAfter(response.Header.Get("Retry-After")),
		raw: raw}
	if moved, err := response.Location(); err == nil {
		got.location = moved.String()
	}
	return got, nil
}

// failure builds a statusError from an HTTP failure response, rejecting redirects and redacting the key.
func failure(got reply, key string) error {
	status, location, raw := got.status, got.location, got.raw
	message := strings.TrimSpace(strings.ToValidUTF8(string(raw), "�"))
	var reply map[string]any
	if json.Unmarshal(raw, &reply) == nil {
		if detail, ok := reply["detail"]; ok {
			if text, ok := detail.(string); ok {
				message = text
			} else if encoded, err := json.Marshal(detail); err == nil {
				message = string(encoded)
			}
		}
	}
	switch {
	case status >= 300 && status < 400 && location != "":
		message = fmt.Sprintf("FAL queue redirected request to %s, and redirects are not followed so the FAL key was not forwarded.", origin(location))
	case status >= 300 && status < 400:
		message = "FAL queue returned a redirect without a Location header, and redirects are not followed."
	case message == "":
		message = fmt.Sprintf("FAL answered %d %s", status, http.StatusText(status))
	}
	return &statusError{Status: status, Message: hidden(message, key), Body: strings.ToValidUTF8(string(raw), "�"), After: got.after}
}
