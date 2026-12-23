// Package wire provides shared HTTP JSON, multipart, and WebSocket helpers for chat app adapters.
package wire

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// maxAnswer caps response body reads at 32 MiB.
const maxAnswer = 32 << 20

// Error represents a non-2xx HTTP response.
type Error struct {
	Status int
	Header http.Header
	// Body contains the raw response body.
	Body string
}

func (e *Error) Error() string {
	if said := strings.TrimSpace(e.Body); said != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, strs.Line(said))
	}
	return fmt.Sprintf("HTTP %d %s", e.Status, http.StatusText(e.Status))
}

// Wait returns the Retry-After duration from the response header, if present.
func (e *Error) Wait() (time.Duration, bool) {
	return httpx.RetryAfter(e.Header.Get("Retry-After"))
}

// Do executes request and stores the response into out (JSON-decoded, raw *[]byte, or discarded if nil).
// Non-2xx responses return *Error containing the full body.
func Do(client *http.Client, request *http.Request, out any) error {
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err != nil {
		return err
	}
	if response.StatusCode/100 != 2 {
		return &Error{Status: response.StatusCode, Header: response.Header, Body: string(data)}
	}
	switch into := out.(type) {
	case nil:
		return nil
	case *[]byte:
		*into = data
		return nil
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("invalid JSON response: %w", err)
	}
	return nil
}

// JSON sends an HTTP request with an optional JSON body and reads the response into out.
func JSON(ctx context.Context, client *http.Client, method, address string, header http.Header, body, out any) error {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, address, payload)
	if err != nil {
		return err
	}
	for name, values := range header {
		request.Header[name] = values
	}
	if body != nil && request.Header.Get("Content-Type") == "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if request.Header.Get("Accept") == "" {
		request.Header.Set("Accept", "application/json")
	}
	return Do(client, request, out)
}

// Part describes a file field in a multipart form upload.
type Part struct {
	// Field is the form field name, Name is the filename, and Type defaults to application/octet-stream when empty.
	Field, Name, Type string
	Body              io.Reader
}

// Form posts a multipart form with fields and files and reads the response into out.
func Form(ctx context.Context, client *http.Client, address string, header http.Header, fields map[string]string, files []Part, out any) error {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for name, value := range fields {
		if err := form.WriteField(name, value); err != nil {
			return err
		}
	}
	for _, file := range files {
		head := textproto.MIMEHeader{}
		head.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, file.Field, file.Name))
		head.Set("Content-Type", strs.Filled(file.Type, "application/octet-stream"))
		part, err := form.CreatePart(head)
		if err != nil {
			return err
		}
		if _, err := io.Copy(part, file.Body); err != nil {
			return err
		}
	}
	if err := form.Close(); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, &body)
	if err != nil {
		return err
	}
	for name, values := range header {
		request.Header[name] = values
	}
	request.Header.Set("Content-Type", form.FormDataContentType())
	return Do(client, request, out)
}

// Dial opens a WebSocket connection using the environment's proxy and CA pool, returning *Error on HTTP handshake failure.
func Dial(ctx context.Context, env httpx.Env, address string, header http.Header) (*websocket.Conn, error) {
	dialer := websocket.Dialer{Proxy: httpx.Proxy(env), HandshakeTimeout: 30 * time.Second, NetDialContext: httpx.Dial,
		TLSClientConfig: &tls.Config{RootCAs: httpx.Pool(env), MinVersion: tls.VersionTLS12}}
	conn, response, err := dialer.DialContext(ctx, address, header)
	if err != nil {
		if response != nil {
			data, _ := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
			response.Body.Close()
			return nil, &Error{Status: response.StatusCode, Header: response.Header, Body: string(data)}
		}
		return nil, err
	}
	return conn, nil
}

// Backoff returns exponential backoff starting at 1s and capped at most.
func Backoff(tries int, most time.Duration) time.Duration {
	wait := time.Second
	for range tries {
		if wait *= 2; wait >= most {
			return most
		}
	}
	return wait
}

// Sleep waits for wait or returns false if ctx is canceled first.
func Sleep(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Fatal wraps an unrecoverable WebSocket error that stops Keep retries.
type Fatal struct {
	Err error
}

func (f *Fatal) Error() string { return f.Err.Error() }

func (f *Fatal) Unwrap() error { return f.Err }

// Keep maintains a WebSocket connection until ctx is canceled or Fatal is returned,
// reconnecting with exponential backoff that resets after connections lasting over one minute.
func Keep(ctx context.Context, open func(ctx context.Context) (*websocket.Conn, error), run func(ctx context.Context, conn *websocket.Conn) error,
	fell func(err error, wait time.Duration)) error {
	failed := 0
	for ctx.Err() == nil {
		began := time.Now()
		conn, err := open(ctx)
		if err == nil {
			// Close the connection on context cancellation to unblock any pending read.
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			err = run(ctx, conn)
			stop()
			conn.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		if fatal, ok := errors.AsType[*Fatal](err); ok {
			return fatal
		}
		if time.Since(began) > time.Minute {
			failed = 0
		}
		failed++
		wait := Backoff(failed, time.Minute)
		if fell != nil {
			fell(err, wait)
		}
		if !Sleep(ctx, wait) {
			return nil
		}
	}
	return nil
}
