package generation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const (
	// OpenAIBase is the OpenAI API address that an OpenAI client uses when BaseURL is empty
	OpenAIBase = "https://api.openai.com/v1"
	// openAIRetries is the number of tries a request gets after the first try
	openAIRetries = 2
	// openAITimeout limits each wait for the service
	openAITimeout = 600 * time.Second
)

// OpenAI is a client for the OpenAI images and videos APIs and for the services that copy them, such as DeepInfra and Meta. Every request
// goes to BaseURL with the key, and the client follows redirects with httpx.Redirect, so the key and the extra headers stay on the
// BaseURL origin.
type OpenAI struct {
	BaseURL string
	Key     string
	// Headers are the extra headers on every request, such as OpenAI-Organization
	Headers map[string]string
	// Env is the profile environment for the requests. It sets their proxy and the authorities they trust. When Env is nil, the requests
	// go direct and trust only the system authorities
	Env httpx.Env
}

// Upload is one file for an images edit
type Upload struct {
	Name string
	Data []byte
}

// Images draws pictures with a POST to images/generations and the JSON body
func (c OpenAI) Images(ctx context.Context, body map[string]any) (map[string]any, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	raw, err := c.send(ctx, http.MethodPost, "images/generations", nil, func() (io.Reader, string) {
		return bytes.NewReader(encoded), "application/json"
	})
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// Edit edits pictures with a POST to images/edits as a form. A single image goes in the image field, and several images go in image[]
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
	raw, err := c.send(ctx, http.MethodPost, "images/edits", nil, func() (io.Reader, string) { return bytes.NewReader(payload), kind })
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// field writes the form fields for one value. A list item goes under name[], and an object entry goes under name[key]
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

// CreateVideo starts a video job with a POST to videos and the JSON body
func (c OpenAI) CreateVideo(ctx context.Context, body map[string]any) (map[string]any, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	raw, err := c.send(ctx, http.MethodPost, "videos", nil, func() (io.Reader, string) { return bytes.NewReader(encoded), "application/json" })
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// Video returns the state for a video job
func (c OpenAI) Video(ctx context.Context, id string) (map[string]any, error) {
	if id == "" {
		return nil, fmt.Errorf("Expected a non-empty value for `video_id` but received ''")
	}
	raw, err := c.send(ctx, http.MethodGet, "videos/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return nil, err
	}
	return reply(raw), nil
}

// Content returns the video bytes from a finished job. The address sits under BaseURL with the escaped job id, so the key goes only to
// the API origin, and a redirect to a download host on another origin reaches that host without the key
func (c OpenAI) Content(ctx context.Context, id string) ([]byte, error) {
	if id == "" {
		return nil, fmt.Errorf("Expected a non-empty value for `video_id` but received ''")
	}
	return c.send(ctx, http.MethodGet, "videos/"+url.PathEscape(id)+"/content", http.Header{"Accept": {"application/binary"}}, nil)
}

// reply returns the reply body as an object, or an empty object when the body is not a JSON object
func reply(raw []byte) map[string]any {
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// send sends a request and tries again after a broken connection, a conflict, a rate limit or a service failure, following the
// x-should-retry and Retry-After headers from the service
func (c OpenAI) send(ctx context.Context, method, path string, header http.Header, body func() (io.Reader, string)) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		status, h, raw, away, err := c.attempt(ctx, method, path, header, attempt, body)
		left := openAIRetries - attempt
		if err == nil && status >= 200 && status < 300 {
			return raw, nil
		}
		if err == nil && (left <= 0 || !httpx.Retried(status, h)) {
			return nil, apiError(status, raw, away)
		}
		if err != nil && (left <= 0 || ctx.Err() != nil) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(httpx.Backoff(attempt, h)):
		}
	}
}

// attempt makes one try for a request and returns the status, the headers, the body and the sentence from moved for a redirect to another
// origin. The client follows redirects with httpx.Redirect, so the key and the extra headers never reach another origin
func (c OpenAI) attempt(ctx context.Context, method, path string, header http.Header, attempt int, body func() (io.Reader, string)) (int, http.Header, []byte,
	string, error) {
	var reader io.Reader
	var kind string
	if body != nil {
		reader, kind = body()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	base := cmp.Or(strings.TrimSpace(c.BaseURL), OpenAIBase)
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+"/"+path, reader)
	if err != nil {
		return 0, nil, nil, "", fmt.Errorf("Connection error: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", Agent)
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
		if ctx.Err() != nil {
			return 0, nil, nil, "", fmt.Errorf("Request timed out: %w", err)
		}
		return 0, nil, nil, "", fmt.Errorf("Connection error: %w", err)
	}
	defer response.Body.Close()
	raw, err := Idle(response.Body, openAITimeout, cancel)
	if err != nil {
		return 0, nil, nil, "", fmt.Errorf("Connection error: %w", err)
	}
	return response.StatusCode, response.Header, raw, moved(response), nil
}

// APIError is a failed status from an OpenAI style API: the status, the full service answer, and the error text that the model reads.
type APIError struct {
	Status int
	// Body is the full service answer. A refusal reader finds the refused field and the accepted values in it.
	Body string
	text string
}

func (e *APIError) Error() string { return e.text }

// apiError returns the error for a failed status with the status and the full service answer. The error text gives the redirect sentence
// in away when away is set, otherwise the message in a JSON body, otherwise the body.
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
