package web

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
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	parallelconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/parallel/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const (
	// beta is the required parallel-beta header value for search and extract requests.
	beta = "search-extract-2025-10-10"
	// Retry count and backoff bounds (in seconds) for failed requests.
	retries      = 2
	initialDelay = 0.5
	maxDelay     = 8.0
	// Connection, idle read, and response size limits.
	connectLimit = 5 * time.Second
	idleLimit    = 600 * time.Second
	maxBody      = 64 << 20
)

// errStalled is returned when a response body stalls past idleLimit, and errTooLarge when it exceeds maxBody.
var (
	errStalled  = errors.New("the answer stopped arriving")
	errTooLarge = fmt.Errorf("The Parallel response body exceeded the %d MB limit.", maxBody>>20)
)

// client returns a cached HTTP client configured with Parallel timeouts and redirect safety checks.
func (b backends) client(cfg *config.Config) *http.Client {
	base := httpx.Transport(cfg.Getenv)
	transport, ok := b.transports.Load(base)
	if !ok {
		tuned := base.Clone()
		tuned.DialContext = httpx.Dialing(&net.Dialer{Timeout: connectLimit, KeepAlive: 30 * time.Second})
		tuned.TLSHandshakeTimeout = connectLimit
		tuned.ResponseHeaderTimeout = idleLimit
		tuned.MaxIdleConns = 32
		tuned.IdleConnTimeout = 90 * time.Second
		tuned.ForceAttemptHTTP2 = true
		transport, _ = b.transports.LoadOrStore(base, tuned)
	}
	return web.Configured(cfg, transport.(*http.Transport))
}

// post sends a JSON POST request with retries and backoff, marking async requests when async is true.
func (b backends) post(ctx context.Context, cfg *config.Config, token, path string, payload any, async bool) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	target := endpoint(strings.TrimSpace(cfg.GetString(parallelconfig.BaseURL)), path)
	custom := extra(cfg)
	for retry := 0; ; retry++ {
		response, err := b.send(ctx, cfg, target, body, headers(token, custom, async, retry))
		var wait time.Duration
		switch left := retry < retries; {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, errTooLarge):
			return nil, err
		case err != nil && left:
			wait = delay(retry, nil)
		case err != nil && timedOut(err):
			return nil, errors.New("Request timed out.")
		case err != nil:
			return nil, errors.New("Connection error.")
		case response.Status >= 400 && left && retryable(response):
			wait = delay(retry, response.Header)
		case response.Status >= 400:
			return nil, refused(response)
		default:
			return reply(response)
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// send executes a single POST attempt and reads the response body, resetting the idle timer on each chunk.
func (b backends) send(ctx context.Context, cfg *config.Config, target string, body []byte, header http.Header) (*web.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = header
	resp, err := b.client(cfg).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var stalled atomic.Bool
	timer := time.AfterFunc(idleLimit, func() {
		stalled.Store(true)
		cancel()
	})
	defer timer.Stop()
	var data bytes.Buffer
	chunk := make([]byte, 32<<10)
	limited := io.LimitReader(resp.Body, maxBody+1)
	for {
		n, err := limited.Read(chunk)
		if n > 0 {
			if data.Len()+n > maxBody {
				return nil, errTooLarge
			}
			data.Write(chunk[:n])
			timer.Reset(idleLimit)
		}
		switch {
		case err == io.EOF:
			return &web.Response{Status: resp.StatusCode, Header: resp.Header, Body: data.Bytes(), URL: resp.Request.URL.String()}, nil
		case err != nil && stalled.Load():
			return nil, errStalled
		case err != nil:
			return nil, err
		}
	}
}

// timedOut reports whether err is a timeout or stall error.
func timedOut(err error) bool {
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	return errors.Is(err, errStalled)
}

func sleep(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// endpoint joins path onto base.
func endpoint(base, path string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base + path
	}
	return u.JoinPath(path).String()
}

// headers constructs the SDK, authentication, custom, and retry headers for a request attempt.
func headers(token string, custom http.Header, async bool, retry int) http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", provider.UserAgent("icebath"))
	h.Set("X-Stainless-Lang", "go")
	h.Set("X-Stainless-Package-Version", provider.Version())
	h.Set("X-Stainless-OS", system())
	h.Set("X-Stainless-Arch", architecture())
	h.Set("X-Stainless-Runtime", "go")
	h.Set("X-Stainless-Runtime-Version", runtime.Version())
	h.Set("x-api-key", token)
	h.Set("X-Stainless-Async", "false")
	if async {
		h.Set("X-Stainless-Async", "async:goroutine")
	}
	for name, values := range custom {
		h[name] = values
	}
	h.Set("parallel-beta", beta)
	h.Set("x-stainless-retry-count", strconv.Itoa(retry))
	h.Set("x-stainless-read-timeout", strconv.Itoa(int(idleLimit/time.Second)))
	return h
}

// extra parses valid Name: value custom headers from configuration.
func extra(cfg *config.Config) http.Header {
	lines := cfg.GetStringSlice(parallelconfig.Headers)
	if text, ok := cfg.Get(parallelconfig.Headers).(string); ok {
		lines = strings.Split(text, "\n")
	}
	h := http.Header{}
	for _, line := range lines {
		name, value, ok := strings.Cut(line, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if ok && httpguts.ValidHeaderFieldName(name) && httpguts.ValidHeaderFieldValue(value) {
			h.Set(name, value)
		}
	}
	return h
}

// system maps runtime.GOOS to the Stainless OS header value.
func system() string {
	switch runtime.GOOS {
	case "darwin":
		return "MacOS"
	case "windows":
		return "Windows"
	case "android":
		return "Android"
	case "ios":
		return "iOS"
	case "freebsd":
		return "FreeBSD"
	case "openbsd":
		return "OpenBSD"
	case "linux":
		return "Linux"
	}
	return "Other:" + runtime.GOOS
}

// architecture maps runtime.GOARCH to the Stainless architecture header value.
func architecture() string {
	switch runtime.GOARCH {
	case "arm64", "arm":
		return runtime.GOARCH
	case "amd64":
		return "x64"
	case "386":
		return "x32"
	}
	return "other:" + runtime.GOARCH
}

// delay computes the retry wait from Retry-After headers or jittered exponential backoff.
func delay(retry int, header http.Header) time.Duration {
	if after, ok := retryAfter(header); ok && after > 0 && after <= 60 {
		return time.Duration(after * float64(time.Second))
	}
	seconds := min(initialDelay*math.Pow(2, float64(retry)), maxDelay) * (1 - 0.25*rand.Float64())
	return time.Duration(max(seconds, 0) * float64(time.Second))
}

// retryAfter parses retry-after-ms or retry-after headers into seconds.
func retryAfter(header http.Header) (float64, bool) {
	if ms, err := strconv.ParseFloat(strings.TrimSpace(header.Get("retry-after-ms")), 64); err == nil {
		return ms / 1000, true
	}
	after, ok := httpx.RetryAfter(header.Get("retry-after"))
	return after.Seconds(), ok
}

// retryable reports whether an HTTP error response should be retried.
func retryable(response *web.Response) bool {
	return httpx.Retried(response.Status, response.Header)
}

// refused formats a sanitized single-line error from a non-retryable error response.
func refused(response *web.Response) error {
	text := strings.TrimSpace(response.Text())
	var value any
	if json.Unmarshal([]byte(text), &value) == nil {
		if s, ok := value.(string); ok {
			text = s
		}
		return fmt.Errorf("Error code: %d - %s", response.Status, mcp.BodyHead(text))
	}
	if text != "" {
		return errors.New(mcp.BodyHead(text))
	}
	return fmt.Errorf("Error code: %d", response.Status)
}

// reply validates JSON responses or wraps non-JSON text responses as JSON strings.
func reply(response *web.Response) ([]byte, error) {
	contentType := response.Header.Get("Content-Type")
	body := web.Decoded(contentType, response.Body)
	media, _, _ := strings.Cut(cmp.Or(contentType, "*"), ";")
	err := json.Unmarshal(body, new(json.RawMessage))
	switch {
	case err == nil:
		return body, nil
	case strings.HasSuffix(media, "json"):
		return nil, web.Verbatim(err.Error())
	}
	return json.Marshal(response.Text())
}
