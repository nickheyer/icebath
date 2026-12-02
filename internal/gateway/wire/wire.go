// Package wire holds what the adapters of the chat apps share on the way to their services: JSON calls and uploads over HTTP, and sockets
// that go through the proxy and trust the authorities of a profile's environment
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

	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most of an answer that is read, far more than any service's JSON
const maxAnswer = 32 << 20

// Most of a failed answer kept to say what went wrong
const shownBody = 600

// An answer of a service that is no success
type Error struct {
	Status int
	Header http.Header
	// Start of what the service said
	Body string
}

func (e *Error) Error() string {
	if said := strings.TrimSpace(e.Body); said != "" {
		return fmt.Sprintf("the service answered %d: %s", e.Status, strs.Line(said))
	}
	return fmt.Sprintf("the service answered %d %s", e.Status, http.StatusText(e.Status))
}

// How long the service asks to be left alone, false when the answer names no wait
func (e *Error) Wait() (time.Duration, bool) {
	return httpx.RetryAfter(e.Header.Get("Retry-After"))
}

// Sends the request and reads its answer into out: JSON decoded into a value, the bytes as they are into a *[]byte, nothing kept for nil.
// An answer that is no success is an *Error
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
		return &Error{Status: response.StatusCode, Header: response.Header, Body: strs.Head(string(data), shownBody)}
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
		return fmt.Errorf("the service answered what is no JSON: %w", err)
	}
	return nil
}

// Calls a JSON API: the body sent as JSON, none for nil, and the answer read into out as Do reads it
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

// One file of a form
type Part struct {
	// Field of the form, the name the file is sent under and its media type, application/octet-stream when empty
	Field, Name, Type string
	Body              io.Reader
}

// Posts a form of fields and files, the answer read into out as Do reads it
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

// Opens a socket to the address through the proxy and with the authorities of the environment
func Dial(ctx context.Context, env httpx.Env, address string, header http.Header) (*websocket.Conn, error) {
	dialer := websocket.Dialer{Proxy: httpx.Proxy(env), HandshakeTimeout: 30 * time.Second, NetDialContext: httpx.Dial,
		TLSClientConfig: &tls.Config{RootCAs: httpx.Pool(env), MinVersion: tls.VersionTLS12}}
	conn, response, err := dialer.DialContext(ctx, address, header)
	if err != nil {
		if response != nil {
			data, _ := io.ReadAll(io.LimitReader(response.Body, shownBody))
			response.Body.Close()
			return nil, &Error{Status: response.StatusCode, Header: response.Header, Body: string(data)}
		}
		return nil, err
	}
	return conn, nil
}

// How long to wait before the try that follows so many failed ones: a second, doubled each time up to the most given
func Backoff(tries int, most time.Duration) time.Duration {
	wait := time.Second
	for range tries {
		if wait *= 2; wait >= most {
			return most
		}
	}
	return wait
}

// Waits so long, false when the context ended first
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

// A failure of a socket that opening it again does not mend, such as a token the service took away
type Fatal struct {
	Err error
}

func (f *Fatal) Error() string { return f.Err.Error() }

func (f *Fatal) Unwrap() error { return f.Err }

// Keeps a socket open until the context ends: opens it, hands it to run, and once run returns opens it again after a wait that grows
// with each failure in a row and starts over once a socket held for a minute. Each fall is told with the wait before the next try. A
// failure that is Fatal ends the keeping and is given back, as nil is when the context ended
func Keep(ctx context.Context, open func(ctx context.Context) (*websocket.Conn, error), run func(ctx context.Context, conn *websocket.Conn) error,
	fell func(err error, wait time.Duration)) error {
	failed := 0
	for ctx.Err() == nil {
		began := time.Now()
		conn, err := open(ctx)
		if err == nil {
			// The socket closes as the context ends, which wakes a read waiting on it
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
