package generation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const (
	// openAIRetries is the maximum number of retry attempts.
	openAIRetries = 2
	// openAITimeout is the per-request read timeout.
	openAITimeout = 600 * time.Second
)

// OpenAI is a client for OpenAI-compatible image and video generation APIs.
// Redirects follow httpx.Redirect so the API key and extra headers stay on BaseURL's origin.
type OpenAI struct {
	BaseURL string
	Key     string
	// Headers specifies extra request headers, such as an organization header.
	Headers map[string]string
	// Env provides proxy and TLS configuration; if nil, requests use direct system defaults.
	Env httpx.Env
}

// Upload represents an image file for an edit multipart request.
type Upload struct {
	Name string
	Data []byte
}

// Images sends a POST request to images/generations.
func (c OpenAI) Images(ctx context.Context, body map[string]any) (map[string]any, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	raw, err := c.send(ctx, http.MethodPost, "images/generations", nil, MaxReply, func() (io.Reader, string) {
		return bytes.NewReader(encoded), "application/json"
	})
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// Edit sends a multipart POST request to images/edits.
func (c OpenAI) Edit(ctx context.Context, fields map[string]any, images []Upload) (map[string]any, error) {
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	for name, value := range fields {
		if err := field(w, name, value); err != nil {
			return nil, err
		}
	}
	name := "image"
	if len(images) > 1 {
		name = "image[]"
	}
	for _, image := range images {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, name, strings.ReplaceAll(image.Name, `"`, "")))
		header.Set("Content-Type", cmp.Or(TypeOf(image.Name), "application/octet-stream"))
		part, err := w.CreatePart(header)
		if err != nil {
			return nil, err
		}
		part.Write(image.Data)
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	payload, kind := form.Bytes(), w.FormDataContentType()
	raw, err := c.send(ctx, http.MethodPost, "images/edits", nil, MaxReply, func() (io.Reader, string) { return bytes.NewReader(payload), kind })
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// field encodes nested values into multipart form fields.
func field(w *multipart.Writer, name string, value any) error {
	switch v := value.(type) {
	case nil:
		return nil
	case []any:
		for _, item := range v {
			if err := field(w, name+"[]", item); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for key, item := range v {
			if err := field(w, name+"["+key+"]", item); err != nil {
				return err
			}
		}
		return nil
	}
	return w.WriteField(name, fmt.Sprint(value))
}

// CreateVideo starts a video generation job via POST to videos.
func (c OpenAI) CreateVideo(ctx context.Context, body map[string]any) (map[string]any, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	raw, err := c.send(ctx, http.MethodPost, "videos", nil, MaxReply, func() (io.Reader, string) { return bytes.NewReader(encoded), "application/json" })
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// Video fetches the status of a video generation job.
func (c OpenAI) Video(ctx context.Context, id string) (map[string]any, error) {
	if id == "" {
		return nil, fmt.Errorf("Expected a non-empty value for `video_id` but received ''")
	}
	raw, err := c.send(ctx, http.MethodGet, "videos/"+url.PathEscape(id), nil, MaxReply, nil)
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// Content downloads the generated video bytes for a completed job.
func (c OpenAI) Content(ctx context.Context, id string) ([]byte, error) {
	if id == "" {
		return nil, fmt.Errorf("Expected a non-empty value for `video_id` but received ''")
	}
	return c.send(ctx, http.MethodGet, "videos/"+url.PathEscape(id)+"/content", http.Header{"Accept": {"application/binary"}}, MaxVideo, nil)
}

// reply unmarshals raw JSON into a map, returning an empty map on invalid JSON.
func reply(raw []byte) map[string]any {
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// send executes a request with retries honoring x-should-retry and Retry-After.
func (c OpenAI) send(ctx context.Context, method, path string, header http.Header, most int64, body func() (io.Reader, string)) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		status, h, raw, away, retry, err := c.attempt(ctx, method, path, header, attempt, most, body)
		left := openAIRetries - attempt
		if err == nil && status >= 200 && status < 300 {
			return raw, nil
		}
		if err == nil && (left <= 0 || !httpx.Retried(status, h)) {
			return nil, apiError(status, raw, away)
		}
		if err != nil && (!retry || left <= 0 || ctx.Err() != nil) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, fmt.Errorf("Request canceled: %w", ctx.Err())
			}
			return nil, fmt.Errorf("Request timed out: %w", ctx.Err())
		case <-time.After(httpx.Backoff(attempt, h)):
		}
	}
}

// attempt executes a single HTTP request and returns status, headers, body, any cross-origin redirect message, and whether transport failures can retry.
func (c OpenAI) attempt(parent context.Context, method, path string, header http.Header, attempt int, most int64, body func() (io.Reader, string)) (int, http.Header, []byte,
	string, bool, error) {
	var reader io.Reader
	var kind string
	if body != nil {
		reader, kind = body()
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	base := strings.TrimSpace(c.BaseURL)
	if base == "" {
		return 0, nil, nil, "", false, errors.New("The provider has no Base URL for generation requests. Set its Base URL in /providers.")
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+"/"+path, reader)
	if err != nil {
		return 0, nil, nil, "", false, fmt.Errorf("Invalid request URL: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", Agent())
	request.Header.Set("X-Stainless-Retry-Count", strconv.Itoa(attempt))
	if c.Key != "" {
		request.Header.Set("Authorization", "Bearer "+c.Key)
	}
	if kind != "" {
		request.Header.Set("Content-Type", kind)
	}
	for name, value := range c.Headers {
		request.Header.Set(name, value)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	env := c.Env
	if env == nil {
		env = func(string) string { return "" }
	}
	transport := httpx.Transport(env).Clone()
	transport.ResponseHeaderTimeout = openAITimeout
	defer transport.CloseIdleConnections()
	response, err := (&http.Client{Transport: transport, CheckRedirect: httpx.Redirect}).Do(request)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) && (strings.Contains(u.Err.Error(), "unsupported protocol scheme") || strings.Contains(u.Err.Error(), "no Host in request URL")) {
			return 0, nil, nil, "", false, fmt.Errorf("Invalid request URL: %w", err)
		}
		if errors.Is(parent.Err(), context.Canceled) {
			return 0, nil, nil, "", false, fmt.Errorf("Request canceled: %w", err)
		}
		if parent.Err() != nil {
			return 0, nil, nil, "", false, fmt.Errorf("Request timed out: %w", err)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &u) && u.Timeout() {
			return 0, nil, nil, "", method == http.MethodGet || method == http.MethodHead, fmt.Errorf("Request timed out: %w", err)
		}
		return 0, nil, nil, "", true, fmt.Errorf("Connection error: %w", err)
	}
	defer response.Body.Close()
	raw, err := Idle(response.Body, openAITimeout, most, cancel)
	if err != nil {
		if _, large := errors.AsType[*TooLarge](err); large {
			return 0, nil, nil, "", false, err
		}
		retry := (method == http.MethodGet || method == http.MethodHead) && parent.Err() == nil
		if errors.Is(parent.Err(), context.Canceled) {
			return 0, nil, nil, "", false, fmt.Errorf("Request canceled: %w", err)
		}
		if errors.Is(err, context.DeadlineExceeded) || parent.Err() != nil {
			return 0, nil, nil, "", retry, fmt.Errorf("Request timed out: %w", err)
		}
		return 0, nil, nil, "", retry, fmt.Errorf("Connection error: %w", err)
	}
	return response.StatusCode, response.Header, raw, moved(response), false, nil
}

// APIError represents a non-2xx response from an OpenAI-compatible API.
type APIError struct {
	Status int
	// Body contains the raw response body for refusal parsing.
	Body string
	text string
}

func (e *APIError) Error() string { return e.text }

// apiError constructs an APIError from status, raw body, and any cross-origin redirect message.
func apiError(status int, raw []byte, away string) error {
	failure := &APIError{Status: status, Body: strings.ToValidUTF8(string(raw), "�")}
	var parsed any
	switch {
	case away != "":
		failure.text = fmt.Sprintf("Error code %d: %s", status, away)
	case json.Unmarshal(raw, &parsed) == nil:
		if message := httpx.Message(parsed); message != "" {
			failure.text = fmt.Sprintf("Error code %d: %s", status, message)
		} else {
			compact, _ := json.Marshal(parsed)
			failure.text = fmt.Sprintf("Error code %d: %s", status, string(compact))
		}
	case strings.TrimSpace(failure.Body) != "":
		failure.text = strings.TrimSpace(failure.Body)
	default:
		failure.text = fmt.Sprintf("Error code %d", status)
	}
	return failure
}
