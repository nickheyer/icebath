package peers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default limits for peer HTTP requests.
const (
	// callTimeout is the default timeout per request
	callTimeout = 30 * time.Second
	// answerLimit and refusalLimit cap response body reads for success and error responses
	answerLimit  = 16 << 20
	refusalLimit = 16 << 10
)

// Call configures an HTTP request to a peer.
type Call struct {
	Method, Path string
	// Auth sets the Authorization header value, omitted when empty
	Auth string
	// Body is marshaled as JSON when non-nil
	Body any
	// Header adds extra request headers
	Header map[string]string
	// Timeout overrides callTimeout when positive
	Timeout time.Duration
	// Limit overrides answerLimit when positive
	Limit int64
	// Env resolves proxy and CA environment variables, defaulting to os.Getenv
	Env httpx.Env
	// Name identifies the peer in error messages, defaulting to the base URL
	Name string
}

// Failure describes a failed peer HTTP exchange. Remote error text is sanitized with safetext.SanitizeDisplay before storage.
type Failure struct {
	// Name identifies the peer
	Name string
	// Status is the HTTP status code, or 0 if no response was received
	Status int
	// Code and Message contain the sanitized error code and message from the response body
	Code, Message string
	// Sent reports whether the request was written to the connection
	Sent bool
	// Timeout reports whether the request timed out
	Timeout bool
	Err     error
}

func (f *Failure) Error() string {
	switch {
	case f.Status != 0 && f.Message != "":
		return fmt.Sprintf("%s refused the request: %s", f.Name, strs.Full(f.Message))
	case f.Status != 0:
		return fmt.Sprintf("%s returned HTTP %d %s.", f.Name, f.Status, http.StatusText(f.Status))
	case f.Timeout:
		return fmt.Sprintf("%s did not answer in time.", f.Name)
	case f.Err != nil:
		return fmt.Sprintf("%s could not be reached: %s", f.Name, strs.Full(safetext.SanitizeDisplay(httpx.Unaddressed(f.Err).Error())))
	}
	return f.Name + " could not be reached."
}

func (f *Failure) Unwrap() error { return f.Err }

// Retryable reports whether the failed request may succeed on retry.
func (f *Failure) Retryable() bool {
	return f.Status == 0 || f.Status == http.StatusRequestTimeout || f.Status == http.StatusTooEarly ||
		f.Status == http.StatusTooManyRequests || f.Status >= 500
}

// Exchange sends an HTTP request to base and decodes its JSON response into out (if non-nil) without following redirects.
func Exchange(ctx context.Context, base string, call Call, out any) error {
	name := strs.Filled(call.Name, base)
	timeout := call.Timeout
	if timeout <= 0 {
		timeout = callTimeout
	}
	limit := call.Limit
	if limit <= 0 {
		limit = answerLimit
	}
	var body io.Reader
	if call.Body != nil {
		encoded, err := json.Marshal(call.Body)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn:      func(string) { sent.Store(false) },
		WroteRequest: func(info httptrace.WroteRequestInfo) { sent.Store(info.Err == nil) },
	}
	request, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), strs.Filled(call.Method, http.MethodGet),
		strings.TrimRight(base, "/")+call.Path, body)
	if err != nil {
		return &Failure{Name: name, Err: err}
	}
	headers := map[string]string{"Accept": "application/json", "User-Agent": "icebath-peers"}
	if call.Body != nil {
		headers["Content-Type"] = "application/json"
	}
	if call.Auth != "" {
		headers["Authorization"] = call.Auth
	}
	for key, value := range call.Header {
		headers[key] = value
	}
	for key, value := range headers {
		if strings.ContainsAny(value, "\r\n") {
			return &Failure{Name: name, Err: fmt.Errorf("%s header contains a newline", key)}
		}
		request.Header.Set(key, value)
	}
	env := call.Env
	if env == nil {
		env = os.Getenv
	}
	client := &http.Client{Transport: httpx.Transport(env), CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	answer, err := client.Do(request)
	if err != nil {
		return &Failure{Name: name, Sent: sent.Load(), Timeout: timedOut(err), Err: err}
	}
	defer answer.Body.Close()
	if answer.StatusCode < 200 || answer.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(answer.Body, refusalLimit))
		return refusal(name, answer, raw)
	}
	raw, err := io.ReadAll(io.LimitReader(answer.Body, limit+1))
	switch {
	case err != nil:
		return &Failure{Name: name, Sent: true, Timeout: timedOut(err), Err: err}
	case int64(len(raw)) > limit:
		return &Failure{Name: name, Sent: true, Err: fmt.Errorf("response exceeded %d byte limit", limit)}
	case out == nil:
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Failure{Name: name, Sent: true, Err: fmt.Errorf("response was not valid JSON: %s",
			strs.Line(safetext.SanitizeDisplay(string(raw))))}
	}
	return nil
}

// refusal constructs a sanitized Failure from a non-2xx HTTP response.
func refusal(name string, answer *http.Response, raw []byte) *Failure {
	failure := &Failure{Name: name, Status: answer.StatusCode, Sent: true}
	if answer.StatusCode >= 300 && answer.StatusCode < 400 {
		failure.Message = fmt.Sprintf("Peer redirects to %s. Configure that URL directly.",
			strs.Filled(strs.Line(safetext.SanitizeDisplay(answer.Header.Get("Location"))), "another address"))
		return failure
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) == nil {
		failure.Message = strings.TrimSpace(safetext.SanitizeDisplay(httpx.Message(body)))
		if inner, ok := body["error"].(map[string]any); ok {
			failure.Code, _ = inner["code"].(string)
		}
		if failure.Code == "" {
			failure.Code, _ = body["code"].(string)
		}
		failure.Code = strs.Line(safetext.SanitizeDisplay(failure.Code))
	}
	if text := strings.TrimSpace(string(raw)); failure.Message == "" && text != "" && !strings.HasPrefix(text, "<") {
		failure.Message = strs.Line(safetext.SanitizeDisplay(text))
	}
	return failure
}

// timedOut reports whether err represents a request timeout.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	failed, ok := errors.AsType[net.Error](err)
	return ok && failed.Timeout()
}

// Call sends an authenticated request to the target peer using the profile's stored key and environment.
func (t Target) Call(ctx context.Context, call Call, out any) error {
	call.Auth = "Bearer " + t.key
	call.Env = t.cfg.Getenv
	call.Name = "Peer " + t.String()
	return Exchange(ctx, t.Base, call, out)
}

// events follows the server-sent events at path of the target peer until the stream ends, ctx ends or the connection fails, and calls
// each for every event. It resumes after the event whose ID last holds, and keeps the ID of every event it reads there. A stream that
// ends, or one ctx ended, returns nil.
func (t Target) events(ctx context.Context, path string, last *string, each func()) error {
	name := "Peer " + t.String()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(t.Base, "/")+path, nil)
	if err != nil {
		return &Failure{Name: name, Err: err}
	}
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("User-Agent", "icebath-peers")
	request.Header.Set("Authorization", "Bearer "+t.key)
	if seen := strings.TrimSpace(*last); seen != "" && !strings.ContainsAny(seen, "\r\n") {
		request.Header.Set("Last-Event-ID", seen)
	}
	client := &http.Client{Transport: httpx.Transport(t.cfg.Getenv), CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	answer, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return &Failure{Name: name, Timeout: timedOut(err), Err: err}
	}
	defer answer.Body.Close()
	if answer.StatusCode < 200 || answer.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(answer.Body, refusalLimit))
		return refusal(name, answer, raw)
	}
	lines := bufio.NewScanner(answer.Body)
	lines.Buffer(make([]byte, 0, 64<<10), answerLimit)
	data := false
	for lines.Scan() {
		line := lines.Text()
		switch {
		case line == "":
			if data {
				each()
			}
			data = false
		case strings.HasPrefix(line, "id:"):
			*last = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "data:"):
			data = true
		}
	}
	if err := lines.Err(); err != nil && ctx.Err() == nil {
		return &Failure{Name: name, Sent: true, Timeout: timedOut(err), Err: err}
	}
	return nil
}
