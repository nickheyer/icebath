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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	parallelconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/parallel/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const (
	// beta is the beta version that the search and extract endpoints require
	beta = "search-extract-2025-10-10"
	// Retry count for a failed call, and the bounds for the wait before each retry, in seconds
	retries      = 2
	initialDelay = 0.5
	maxDelay     = 8.0
	// Time limits for opening a connection, and for the server's answer or the next part of it
	connectLimit = 5 * time.Second
	idleLimit    = 600 * time.Second
)

// errStalled is the error for an answer with a body that stopped arriving for longer than the idle limit.
var errStalled = errors.New("the answer stopped arriving")

// client returns a client with Parallel's SDK limits on the settings' profile proxy and authorities. It is web.Configured on that
// transport, so it follows up to 10 redirects, web.Redirected keeps the key, the extra headers and the body on the first URL's origin,
// and a redirect to another origin passes the web checks for private addresses. Its transport is shared by every profile with the same
// transport, so connections are reused.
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

// post returns the API's JSON answer to a call, with the SDK's retries: a connection failure or a retryable status is tried twice more,
// after the server's requested wait or a growing backoff. async marks the call as the SDK's async client, which page reads use.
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

// send makes one attempt for the settings' profile and reads the full answer. The idle limit restarts with every arriving part of the
// body.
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
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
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

// Whether an attempt failed for running out of time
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

// endpoint returns an API path's address under the base, which is read as a folder.
func endpoint(base, path string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base + path
	}
	return u.JoinPath(path).String()
}

// headers returns an attempt's headers: the SDK headers, the key, the extra headers, then the beta, the earlier try count and the read
// limit.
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

// extra returns the extra headers, each as Name: value, from the setting's items or the lines in its variable's text. A line without a
// sendable header is left out.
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

// system returns the operating system name in the SDK's format.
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

// architecture returns the processor architecture name in the SDK's format.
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

// delay returns the wait before the next try: the server's requested wait when it is under a minute, otherwise a backoff that doubles
// from half a second up to eight seconds, less a random amount up to a quarter.
func delay(retry int, header http.Header) time.Duration {
	if after, ok := retryAfter(header); ok && after > 0 && after <= 60 {
		return time.Duration(after * float64(time.Second))
	}
	seconds := min(initialDelay*math.Pow(2, float64(retry)), maxDelay) * (1 - 0.25*rand.Float64())
	return time.Duration(max(seconds, 0) * float64(time.Second))
}

// retryAfter returns the server's requested wait in seconds, from retry-after-ms, or from retry-after as seconds or an HTTP date.
func retryAfter(header http.Header) (float64, bool) {
	if ms, err := strconv.ParseFloat(strings.TrimSpace(header.Get("retry-after-ms")), 64); err == nil {
		return ms / 1000, true
	}
	after, ok := httpx.RetryAfter(header.Get("retry-after"))
	return after.Seconds(), ok
}

// Whether a failed status is tried again: as x-should-retry says, otherwise for a timeout, a conflict, a rate limit or a server error
func retryable(response *web.Response) bool {
	return httpx.Retried(response.Status, response.Header)
}

// refused returns the failure for a status that is not retried: the status, then a JSON body, or a JSON string's text. Any other body is
// returned without the status. An empty body returns only the status. What Parallel sent reaches the model and the user, so it goes on
// one line, cut to 300 characters and with every credential and hidden character masked (mcp.BodyHead)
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

// reply returns a successful answer's body in the SDK's format. A JSON answer is returned unchanged. An answer that claims JSON but is
// not JSON returns an error with the body. Other text is returned as a JSON string.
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
