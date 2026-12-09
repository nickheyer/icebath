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

	"github.com/nickheyer/icebath/v2/internal/config"
	falconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const (
	// Wait between two looks at a request in the queue
	pollEvery = 2 * time.Second
	// submitTimeout is the submit's time limit
	submitTimeout = 120 * time.Second
	// maxRetries is the retry limit after a request's first try. baseDelay and maxDelay bound the wait before a retry, in seconds
	maxRetries = 10
	baseDelay  = 0.1
	maxDelay   = 30.0
	userAgent  = "icebath-fal"
)

// Key FAL calls send: the FAL key, otherwise its id and secret joined. Empty when neither is set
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

// Whether a FAL key is set
func ready(cfg *config.Config) bool {
	return key(cfg) != ""
}

// queue returns the FAL queue address on the host that the settings set, or on fal.run when the setting is empty.
func queue(cfg *config.Config) string {
	return "https://queue." + cmp.Or(strings.TrimSpace(cfg.GetString(falconfig.RunHost)), falconfig.QueueRun) + "/"
}

// statusError is a failed status from FAL: its message, and the reply's body for reading a refusal.
type statusError struct {
	Status  int
	Message string
	Body    string
}

func (e *statusError) Error() string { return e.Message }

// errInterrupted is returned when a call stops while FAL is still working on it.
var errInterrupted = errors.New("interrupted")

// handle is a request in FAL's queue. It has the requesting profile's environment for the proxy, and the status listener for the wait.
// The listener is nil when nobody is watching. The result, status and cancel addresses are on the queue origin, because enqueue refuses
// a job with any other address.
type handle struct {
	env                              httpx.Env
	key                              string
	id, response, status, cancelling string
	report                           func(status string)
}

// submit puts the request for the application in the FAL queue on the host that the settings set.
func submit(ctx context.Context, cfg *config.Config, application string, arguments map[string]any) (*handle, error) {
	k := key(cfg)
	if k == "" {
		return nil, errors.New("Please set the FAL_KEY environment variable to your API key.")
	}
	return enqueue(ctx, cfg.Getenv, k, queue(cfg), application, arguments)
}

// enqueue puts the request for the application in the FAL queue at base, an address that ends with a slash, and returns the job handle.
// The queue reply gives the result, status and cancel addresses for the job, and every later request to them carries the key, so enqueue
// refuses the job when one of them is not on the base origin. The key goes to that origin only. The fal_client SDK takes the three
// addresses unchecked.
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
			return nil, fmt.Errorf("The fal.ai queue reply has no %s, so icebath cannot follow the job.", field.name)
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

// strayed returns the refusal for a queue reply address that is not on the queue origin. The refusal shows the two origins and never the
// key, even when a reply puts the key in the address host.
func strayed(name, address, base, key string) error {
	at := fmt.Sprintf("The %s address is on %s.", name, origin(address))
	if httpx.BaseHost(address) == "" {
		at = fmt.Sprintf("The %s address has no host.", name)
	}
	return errors.New(hidden(fmt.Sprintf("The fal.ai queue answered with a %s address outside the queue origin %s, so icebath refused the "+
		"job and did not send the FAL key there. %s", name, origin(base), at), key))
}

// origin returns the scheme, host and port in an address, the parts that httpx.SameBaseOrigin compares. It leaves out the user info, the
// path and the query, where a credential may sit.
func origin(address string) string {
	o := httpx.BaseOrigin(address)
	shown := net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
	if o.Scheme == "" {
		return shown
	}
	return o.Scheme + "://" + shown
}

// hidden returns the text with the FAL key masked, and with each part of a key ID and secret pair masked too. Each value is masked in its
// own case and in lower case, because an address host is lower case.
func hidden(text, key string) string {
	known := []string{key, strings.ToLower(key)}
	for part := range strings.SplitSeq(key, ":") {
		known = append(known, part, strings.ToLower(part))
	}
	return redact.Known(text, known...)
}

// Waits for the request to complete, looking every two seconds, then reads its result. A stopped call leaves the job cancelled
func (h *handle) wait(ctx context.Context) (map[string]any, error) {
	for {
		raw, err := send(ctx, h.env, h.key, http.MethodGet, polled(h.status), nil, 0, nil)
		if err != nil {
			return nil, h.stopped(ctx, err)
		}
		var state struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, err
		}
		switch state.Status {
		case "COMPLETED":
			raw, err := send(ctx, h.env, h.key, http.MethodGet, h.response, nil, 0, nil)
			if err != nil {
				return nil, h.stopped(ctx, err)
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
		case <-time.After(pollEvery):
		}
	}
}

// polled returns the status address with logs=0 in its query, so the status reply leaves the job logs out. Every other query parameter
// stays.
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

// stopped returns a wait's error, or errInterrupted after the call stops. The job is then cancelled at FAL to avoid charges for unused
// work. The cancel request goes to the cancel address, which enqueue checked against the queue origin like the other two addresses.
func (h *handle) stopped(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	cancel, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	send(cancel, h.env, h.key, http.MethodPut, h.cancelling, nil, 0, nil)
	return errInterrupted
}

// send sends one request with the key through the environment's proxy. It retries after a broken connection, a conflict, a rate limit,
// or a gateway failure without a JSON body. A failure text never shows the key.
func send(ctx context.Context, env httpx.Env, key, method, address string, body []byte, timeout time.Duration, headers map[string]string) ([]byte, error) {
	for retry := 0; ; retry++ {
		status, kind, location, raw, err := attempt(ctx, env, key, method, address, body, timeout, headers)
		again := err != nil && ctx.Err() == nil || err == nil && (status == 408 || status == 409 || status == 429 ||
			(status == 502 || status == 503 || status == 504) && !strings.Contains(kind, "application/json"))
		if !again || retry >= maxRetries {
			if err != nil {
				return nil, err
			}
			if status < 200 || status > 299 {
				return nil, failure(status, location, raw, key)
			}
			return raw, nil
		}
		delay := math.Min(baseDelay*math.Pow(2, float64(retry)), maxDelay) * (0.5 + rand.Float64())
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(math.Min(delay, maxDelay) * float64(time.Second))):
		}
	}
}

// attempt sends the request once and returns the status, the content type, the redirect address and the body. The FAL queue never
// redirects a request and the fal_client SDK never follows a redirect, so the client refuses every redirect and the key reaches the
// request address only. The redirect address comes from the Location header in a redirect answer, resolved against the request address.
func attempt(ctx context.Context, env httpx.Env, key, method, address string, body []byte, timeout time.Duration,
	headers map[string]string) (int, string, string, []byte, error) {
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
		return 0, "", "", nil, err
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
		return 0, "", "", nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, "", "", nil, err
	}
	location := ""
	if moved, err := response.Location(); err == nil {
		location = moved.String()
	}
	return response.StatusCode, strings.ToLower(response.Header.Get("Content-Type")), location, raw, nil
}

// failure returns a failed status's error with FAL's message: the JSON detail, otherwise the body. A redirect answer gets a sentence with
// the redirect origin in place of its body. The message never shows the key.
func failure(status int, location string, raw []byte, key string) error {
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
		message = fmt.Sprintf("the FAL queue redirected the request to %s, and icebath never follows a redirect from the queue, so the FAL "+
			"key went nowhere else.", origin(location))
	case status >= 300 && status < 400:
		message = "the FAL queue answered with a redirect that has no address, and icebath never follows a redirect from the queue."
	case message == "":
		message = fmt.Sprintf("FAL answered %d %s", status, http.StatusText(status))
	}
	return &statusError{Status: status, Message: hidden(message, key), Body: strings.ToValidUTF8(string(raw), "�")}
}
