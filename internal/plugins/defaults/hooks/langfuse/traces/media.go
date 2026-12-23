package traces

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// uploadTries is the retry limit for each media upload step.
const uploadTries = 3

// answerRead limits HTTP error response body reads.
const answerRead = 64 << 10

// upload stores a pending media attachment referenced by an exported span.
type upload struct {
	// Media ID, MIME type, base64 SHA-256 hash, and raw bytes.
	ID   string `json:"id"`
	Mime string `json:"mime"`
	Hash string `json:"hash"`
	Data []byte `json:"data"`
	// Hex trace/span IDs and observation field name.
	Trace string `json:"trace"`
	Span  string `json:"span"`
	Field string `json:"field"`
}

// refusal represents a failed Langfuse API or storage request.
type refusal struct {
	status int
	said   string
	after  time.Duration
}

func (r *refusal) Error() string {
	return r.said
}

// Answer returns the HTTP status code from a refusal error, or 0 if unavailable.
func Answer(err error) int {
	if failure, ok := errors.AsType[*refusal](err); ok {
		return failure.status
	}
	return 0
}

// retried reports whether an export or upload error is transient and eligible for retry.
func retried(err error) bool {
	failure, ok := errors.AsType[*refusal](err)
	return !ok || failure.status == 0 || failure.status == http.StatusRequestTimeout || failure.status == http.StatusTooManyRequests ||
		failure.status >= 500
}

// client builds an HTTP client without redirect following so credentials never leak to other hosts.
func client(cfg *config.Config, limit time.Duration) *http.Client {
	return &http.Client{Transport: httpx.Transport(cfg.Getenv), Timeout: limit,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// headers sets Langfuse authentication and SDK identification headers.
func headers(request *http.Request, target Target) {
	request.SetBasicAuth(target.Public, target.Secret)
	request.Header.Set("x-langfuse-sdk-name", sdkName)
	request.Header.Set("x-langfuse-sdk-version", sdkVersion)
	request.Header.Set("x-langfuse-public-key", target.Public)
	request.Header.Set("User-Agent", "icebath/"+build())
}

// answered formats an HTTP status line and optional JSON error message.
func answered(response *http.Response, data []byte) string {
	said := response.Status
	var body any
	if json.Unmarshal(data, &body) == nil {
		if message := httpx.Message(body); message != "" {
			said += ": " + strs.Line(message)
		}
	}
	return said
}

// call executes one JSON API request against Langfuse and decodes any response into out.
func call(ctx context.Context, web *http.Client, target Target, method, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, target.Base+path, bytes.NewReader(payload))
	if err != nil {
		return &refusal{said: "Invalid Langfuse address: " + target.Shown + "."}
	}
	headers(request, target)
	request.Header.Set("Content-Type", "application/json")
	response, err := web.Do(request)
	if err != nil {
		return &refusal{said: "Langfuse at " + target.Shown + " is unreachable: " + httpx.Unaddressed(err).Error() + "."}
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, answerRead))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		after, _ := httpx.RetryAfter(response.Header.Get("Retry-After"))
		return &refusal{status: response.StatusCode, said: "Langfuse returned " + answered(response, data) + ".", after: after}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// tried retries step up to uploadTries times with jittered exponential backoff.
func tried(ctx context.Context, step func() error) error {
	wait := time.Second
	var err error
	for attempt := 1; attempt <= uploadTries; attempt++ {
		if err = step(); err == nil || !retried(err) || attempt == uploadTries {
			return err
		}
		pause := time.Duration(rand.Float64() * float64(wait))
		wait *= 2
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
	return err
}

// upload creates a Langfuse media upload slot, uploads the payload, and reports upload status.
func (t *Traces) upload(ctx context.Context, cfg *config.Config, target Target, u upload) error {
	web := client(cfg, max(cfg.GetDuration(langfuseconfig.Timeout), time.Second)*4)
	var place struct {
		UploadURL *string `json:"uploadUrl"`
		MediaID   string  `json:"mediaId"`
	}
	err := tried(ctx, func() error {
		return call(ctx, web, target, http.MethodPost, "/api/public/media", map[string]any{"traceId": u.Trace, "observationId": u.Span,
			"contentType": u.Mime, "contentLength": len(u.Data), "sha256Hash": u.Hash, "field": u.Field}, &place)
	})
	if err != nil {
		return err
	}
	if place.UploadURL == nil || *place.UploadURL == "" {
		return nil
	}
	if place.MediaID != "" && place.MediaID != u.ID {
		return fmt.Errorf("Langfuse returned media ID %s instead of the expected %s, so the upload was skipped.", place.MediaID, u.ID)
	}
	address := *place.UploadURL
	status, said := 0, ""
	began := time.Now()
	err = tried(ctx, func() error {
		put, err := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(u.Data))
		if err != nil {
			return &refusal{said: "Langfuse returned an invalid media upload URL."}
		}
		put.Header.Set("Content-Type", u.Mime)
		if !strings.Contains(address, "storage.googleapis.com") {
			put.Header.Set("x-ms-blob-type", "BlockBlob")
			put.Header.Set("x-amz-checksum-sha256", u.Hash)
		}
		response, err := web.Do(put)
		if err != nil {
			return &refusal{said: "Langfuse media storage is unreachable: " + httpx.Unaddressed(err).Error() + "."}
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(response.Body, answerRead))
		status, said = response.StatusCode, ""
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			// Clip storage error response before reporting it back to Langfuse.
			said = strs.Clip(string(data), 2000)
			return &refusal{status: response.StatusCode, said: "Langfuse media storage returned " + response.Status + "."}
		}
		return nil
	})
	took := time.Since(began).Milliseconds()
	// Skip status patch if the upload request never reached storage.
	if failure, ok := errors.AsType[*refusal](err); err != nil && (!ok || failure.status == 0) {
		return err
	}
	patched := tried(ctx, func() error {
		return call(ctx, web, target, http.MethodPatch, "/api/public/media/"+u.ID, map[string]any{"uploadedAt": now(),
			"uploadHttpStatus": status, "uploadHttpError": said, "uploadTimeMs": took}, nil)
	})
	return errors.Join(err, patched)
}

// now returns the current UTC timestamp formatted for the Langfuse media API.
func now() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}
