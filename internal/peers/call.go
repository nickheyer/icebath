package peers

import (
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

	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How an exchange with another icebath is bounded
const (
	// Longest one takes when the call names no time
	callTimeout = 30 * time.Second
	// Most bytes of an answer read when the call names no limit, and of the answer of a refusal
	answerLimit  = 16 << 20
	refusalLimit = 16 << 10
)

// One request to another icebath
type Call struct {
	Method, Path string
	// What the Authorization header carries, such as Bearer and a key. None when empty
	Auth string
	// Sent as JSON, nothing for nil
	Body any
	// More headers, each one line
	Header map[string]string
	// Longest the exchange takes, 30 s when zero
	Timeout time.Duration
	// Most bytes of the answer read, 16 MiB when zero
	Limit int64
	// Variables of the environment the request is made in, which name its proxy and the authorities it trusts. This process's for nil
	Env httpx.Env
	// What the other icebath is called in a failure, its address when empty
	Name string
}

// A call that did not get the answer it wanted: what the other icebath answered, when it answered, and whether the request may have
// reached it
type Failure struct {
	// What the other icebath is called
	Name string
	// HTTP status of its answer, 0 when nothing answered
	Status int
	// Code and words of its refusal, as its answer gave them
	Code, Message string
	// The request was written to the connection, so the other icebath may have acted on it
	Sent bool
	// The exchange ran out of time
	Timeout bool
	Err     error
}

func (f *Failure) Error() string {
	switch {
	case f.Status != 0 && f.Message != "":
		return fmt.Sprintf("%s refused the request: %s", f.Name, strs.Full(f.Message))
	case f.Status != 0:
		return fmt.Sprintf("%s answered with %d %s.", f.Name, f.Status, http.StatusText(f.Status))
	case f.Timeout:
		return fmt.Sprintf("%s did not answer in time.", f.Name)
	case f.Err != nil:
		return fmt.Sprintf("%s could not be reached: %s", f.Name, strs.Full(httpx.Unaddressed(f.Err).Error()))
	}
	return f.Name + " could not be reached."
}

func (f *Failure) Unwrap() error { return f.Err }

// Whether the same call made again may get through: nothing answered, or the other icebath was busy or failed on its side
func (f *Failure) Retryable() bool {
	return f.Status == 0 || f.Status == http.StatusRequestTimeout || f.Status == http.StatusTooEarly ||
		f.Status == http.StatusTooManyRequests || f.Status >= 500
}

// Makes the call to the server at the base address and decodes its JSON answer into out, which nil leaves unread. A redirect is not
// followed, as the credentials of the call are for the address given alone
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
			return &Failure{Name: name, Err: fmt.Errorf("the %s header holds a line break", key)}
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
		return &Failure{Name: name, Sent: true, Err: fmt.Errorf("its answer was longer than the %d bytes taken", limit)}
	case out == nil:
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Failure{Name: name, Sent: true, Err: fmt.Errorf("its answer was not JSON in the requested shape: %s",
			strs.Clip(strs.Line(string(raw)), 120))}
	}
	return nil
}

// The failure of an answer that refused the request, with the code and the words its body gives
func refusal(name string, answer *http.Response, raw []byte) *Failure {
	failure := &Failure{Name: name, Status: answer.StatusCode, Sent: true}
	if answer.StatusCode >= 300 && answer.StatusCode < 400 {
		failure.Message = fmt.Sprintf("It sends requests on to %s. Give that as its address.", strs.Filled(answer.Header.Get("Location"),
			"another address"))
		return failure
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) == nil {
		failure.Message = httpx.Message(body)
		if inner, ok := body["error"].(map[string]any); ok {
			failure.Code, _ = inner["code"].(string)
		}
		if failure.Code == "" {
			failure.Code, _ = body["code"].(string)
		}
	} else if text := strings.TrimSpace(string(raw)); text != "" && !strings.HasPrefix(text, "<") {
		failure.Message = strs.Clip(strs.Line(text), 200)
	}
	return failure
}

// Whether the failure is the exchange running out of time
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	failed, ok := errors.AsType[net.Error](err)
	return ok && failed.Timeout()
}

// Makes the call to the bot of the peer with the key its profile there takes, in the environment of the profile here
func (t Target) Call(ctx context.Context, call Call, out any) error {
	call.Auth = "Bearer " + t.key
	call.Env = t.cfg.Getenv
	call.Name = "The peer " + t.String()
	return Exchange(ctx, t.Base, call, out)
}
