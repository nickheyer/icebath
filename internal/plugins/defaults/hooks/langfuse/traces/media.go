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

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Tries of each step of an upload, as alpha made them
const uploadTries = 3

// Most of an answer of Langfuse that is read
const answerRead = 64 << 10

// One image or video a batch names by its reference, to go up to Langfuse's media once the batch went
type upload struct {
	// Id the reference names, the media's kind and the base64 of its SHA-256, and its bytes
	ID   string `json:"id"`
	Mime string `json:"mime"`
	Hash string `json:"hash"`
	Data []byte `json:"data"`
	// Trace and observation it is of, as hex, and the field of the observation that names it
	Trace string `json:"trace"`
	Span  string `json:"span"`
	Field string `json:"field"`
}

// Failure of a request to Langfuse with its status, zero when nothing answered
type refusal struct {
	status int
	said   string
	after  time.Duration
}

func (r *refusal) Error() string {
	return r.said
}

// Status Langfuse answered a request that failed with, zero when nothing answered
func Answer(err error) int {
	if failure, ok := errors.AsType[*refusal](err); ok {
		return failure.status
	}
	return 0
}

// Whether a later try of what failed may go: nothing answered, Langfuse asked for fewer requests, or it failed itself
func retried(err error) bool {
	failure, ok := errors.AsType[*refusal](err)
	return !ok || failure.status == 0 || failure.status == http.StatusRequestTimeout || failure.status == http.StatusTooManyRequests ||
		failure.status >= 500
}

// Client of the profile's requests to Langfuse: the proxy and authorities of its environment, the time a request has, no redirect
// followed, so a key never goes to an address the settings do not name
func client(cfg *config.Config, limit time.Duration) *http.Client {
	return &http.Client{Transport: httpx.Transport(cfg.Getenv), Timeout: limit,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// The headers every request to Langfuse carries: the project's keys, and what alpha said of the SDK
func headers(request *http.Request, target Target) {
	request.SetBasicAuth(target.Public, target.Secret)
	request.Header.Set("x-langfuse-sdk-name", sdkName)
	request.Header.Set("x-langfuse-sdk-version", sdkVersion)
	request.Header.Set("x-langfuse-public-key", target.Public)
	request.Header.Set("User-Agent", "icebath/"+build())
}

// What Langfuse answered as a user reads it: the status and the message it gave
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

// One JSON call to Langfuse's public API, its answer read into out when it is given
func call(ctx context.Context, web *http.Client, target Target, method, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, target.Base+path, bytes.NewReader(payload))
	if err != nil {
		return &refusal{said: "The Langfuse address " + target.Shown + " is not a valid request address."}
	}
	headers(request, target)
	request.Header.Set("Content-Type", "application/json")
	response, err := web.Do(request)
	if err != nil {
		return &refusal{said: "Langfuse at " + target.Shown + " can't be reached: " + httpx.Unaddressed(err).Error() + "."}
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, answerRead))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		after, _ := httpx.RetryAfter(response.Header.Get("Retry-After"))
		return &refusal{status: response.StatusCode, said: "Langfuse answered " + answered(response, data) + ".", after: after}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Runs a step up to three times, waiting a random part of a second, then twice that, between tries. A refusal no later try changes ends it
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

// Puts one image or video up to Langfuse's media as alpha did: asks for the place to put it, puts it there unless Langfuse has it already,
// then tells Langfuse how that went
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
		return fmt.Errorf("Langfuse named the media %s where icebath named it %s, so it was not put up.", place.MediaID, u.ID)
	}
	address := *place.UploadURL
	status, said := 0, ""
	began := time.Now()
	err = tried(ctx, func() error {
		put, err := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(u.Data))
		if err != nil {
			return &refusal{said: "Langfuse gave a place for the media that a request can't go to."}
		}
		put.Header.Set("Content-Type", u.Mime)
		if !strings.Contains(address, "storage.googleapis.com") {
			put.Header.Set("x-ms-blob-type", "BlockBlob")
			put.Header.Set("x-amz-checksum-sha256", u.Hash)
		}
		response, err := web.Do(put)
		if err != nil {
			return &refusal{said: "Langfuse's media storage can't be reached: " + httpx.Unaddressed(err).Error() + "."}
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(response.Body, answerRead))
		status, said = response.StatusCode, ""
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			// The storage's answer goes to Langfuse as a trace field, the upload's error log, cut like other logged text
			said = strs.Clip(string(data), 2000)
			return &refusal{status: response.StatusCode, said: "Langfuse's media storage answered " + response.Status + "."}
		}
		return nil
	})
	took := time.Since(began).Milliseconds()
	// A put that never reached the storage is not told to Langfuse, as alpha told it only what the storage answered
	if failure, ok := errors.AsType[*refusal](err); err != nil && (!ok || failure.status == 0) {
		return err
	}
	patched := tried(ctx, func() error {
		return call(ctx, web, target, http.MethodPatch, "/api/public/media/"+u.ID, map[string]any{"uploadedAt": now(),
			"uploadHttpStatus": status, "uploadHttpError": said, "uploadTimeMs": took}, nil)
	})
	return errors.Join(err, patched)
}

// The time now as Langfuse's API takes one
func now() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}
