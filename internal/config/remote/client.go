package remote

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
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Environment variable names configuring the Remote Config server URL and instance ID.
const (
	URLEnv      = "ICEBATH_CONFIG_REMOTE_URL"
	InstanceEnv = "ICEBATH_CONFIG_INSTANCE_ID"
)

// DeploymentEnv lists deployment-wide environment variables that are never loaded from per-profile .env files.
var DeploymentEnv = []string{URLEnv, InstanceEnv}

// requestTimeout bounds a single Remote Config HTTP request.
const requestTimeout = 15 * time.Second

// Env looks up an environment variable by name.
type Env func(name string) string

// response holds a parsed HTTP response from the Remote Config server.
type response struct {
	status int
	body   map[string]any
	etag   string
	// retryAfter stores the parsed Retry-After duration when present.
	retryAfter    time.Duration
	hasRetryAfter bool
}

// code returns the error code from the response body, falling back to http_<status>.
func (r response) code() string {
	if s, _ := r.body["error"].(string); s != "" {
		return s
	}
	return fmt.Sprintf("http_%d", r.status)
}

// message returns the error message from the response body, falling back to "HTTP <status>".
func (r response) message() string {
	if s, _ := r.body["message"].(string); s != "" {
		return s
	}
	return fmt.Sprintf("HTTP %d", r.status)
}

// TransportError reports a network or protocol failure before a complete HTTP response was received.
type TransportError struct{ Message string }

func (e *TransportError) Error() string { return e.Message }

// baseURL returns the configured server URL with trailing slashes removed.
func baseURL(env Env) string {
	return strings.TrimRight(strings.TrimSpace(env(URLEnv)), "/")
}

// shownURL formats the Remote Config URL for error messages, naming URLEnv when unset.
func shownURL(env Env) string {
	if baseURL(env) == "" {
		return "the URL in " + URLEnv + " (not set)"
	}
	return DisplayURL(baseURL(env))
}

// planeURL validates and returns the Remote Config base URL.
func planeURL(env Env) (string, error) {
	if baseURL(env) == "" {
		return "", destinationError(URLEnv + " is not set. Set it to your remote settings server's https:// URL.")
	}
	return checkedURL(baseURL(env), URLEnv)
}

// phase tracks connection progress for clearer transport error messages.
type phase struct {
	tls       atomic.Bool
	connected atomic.Bool
}

func (p *phase) trace(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		TLSHandshakeStart: func() { p.tls.Store(true) },
		GotConn:           func(httptrace.GotConnInfo) { p.connected.Store(true) },
	})
}

// reason formats a transport error based on how far the request progressed.
func (p *phase) reason(err error) string {
	if netErr, ok := errors.AsType[net.Error](err); errors.Is(err, context.DeadlineExceeded) || ok && netErr.Timeout() {
		switch {
		case p.connected.Load():
			return "the server timed out before completing its response"
		case p.tls.Load():
			return "the TLS handshake timed out"
		}
		return "the connection timed out"
	}
	if p.connected.Load() && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		return "the server closed the connection without responding"
	}
	if ue, ok := errors.AsType[*url.Error](err); ok && ue.Err != nil {
		err = ue.Err
	}
	// Preserve low-level syscall details such as "connect: connection refused".
	if se, ok := errors.AsType[*os.SyscallError](err); ok {
		return se.Syscall + ": " + se.Err.Error()
	}
	return err.Error()
}

// decodeBody decodes a strict UTF-8 JSON object into a map, returning integer numbers as int where exact.
func decodeBody(raw []byte) map[string]any {
	if len(raw) == 0 || !utf8.Valid(raw) {
		return map[string]any{}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) != nil {
		return map[string]any{}
	}
	body, ok := numbers(decoded).(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return body
}

// numbers converts json.Number values in decoded JSON to int when exact or float64 otherwise.
func numbers(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			v[key] = numbers(item)
		}
	case []any:
		for i, item := range v {
			v[i] = numbers(item)
		}
	case json.Number:
		if n, err := strconv.ParseInt(v.String(), 10, 0); err == nil {
			return int(n)
		}
		f, _ := v.Float64()
		return f
	}
	return value
}

// request sends an authenticated HTTP request to the profile's Remote Config endpoint without following redirects.
func request(ctx context.Context, env Env, method, profile, etag string, body any, token string) (response, error) {
	plane, err := planeURL(env)
	if err != nil {
		return response{}, err
	}
	target := plane + "/v1/config/self?" + url.Values{"profile": {profile}}.Encode()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return response{}, err
		}
		reader = bytes.NewReader(data)
	}
	p := &phase{}
	req, err := http.NewRequestWithContext(p.trace(ctx), method, target, reader)
	if err != nil {
		return response{}, &TransportError{Message: fmt.Sprintf("%s %s: %v", method, target, err)}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Icebath-Instance-Id", strings.TrimSpace(env(InstanceEnv)))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := send(req, env, requestTimeout)
	if err != nil {
		if _, refused := errors.AsType[*DestinationError](err); refused {
			return response{}, err
		}
		return response{}, &TransportError{Message: fmt.Sprintf("%s %s: %s", method, target, p.reason(err))}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		ended := fmt.Sprintf("response truncated after %d bytes", len(raw))
		if resp.ContentLength >= 0 {
			ended += fmt.Sprintf(", expected %d more", resp.ContentLength-int64(len(raw)))
		}
		return response{}, &TransportError{Message: fmt.Sprintf("%s %s: %s", method, target, ended)}
	}
	if err != nil {
		return response{}, &TransportError{Message: fmt.Sprintf("%s %s: %s", method, target, p.reason(err))}
	}
	out := response{status: resp.StatusCode, body: decodeBody(raw), etag: resp.Header.Get("ETag")}
	out.retryAfter, out.hasRetryAfter = httpx.RetryAfter(resp.Header.Get("Retry-After"))
	return out, nil
}
