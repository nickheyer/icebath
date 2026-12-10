package msgraph

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// DefaultLimit is the default maximum webhook request body size (1 MiB).
const DefaultLimit = 1 << 20

// Book provides subscription metadata and deduplication lookups for Receive.
type Book interface {
	// Subscription returns the clientState secret and resource for a tracked subscription ID.
	Subscription(id string) (secret, resource string, ok bool)
	// Taken reports whether a notification with key has already been processed.
	Taken(key string) bool
}

// Request describes an incoming Graph webhook HTTP request.
type Request struct {
	Method string
	Query  url.Values
	Body   io.Reader
	// Maximum request body bytes (defaults to DefaultLimit when zero).
	Limit int64
}

// Received contains the HTTP response and parsed notifications from Receive.
type Received struct {
	// HTTP response status, Content-Type, and body.
	Status int
	Type   string
	Body   string
	// Validation is true when the request was a Graph subscription validation check.
	Validation bool
	// Accepted change and lifecycle notifications.
	Changes, Lifecycle []Notification
	// Validation tokens from a rich notification batch.
	Tokens []string
	// Counts of duplicate, rejected, and malformed/out-of-scope notifications.
	Duplicates, Refused, Other int
}

// Taken returns the total number of accepted change and lifecycle notifications.
func (r Received) Taken() int {
	return len(r.Changes) + len(r.Lifecycle)
}

// Receive handles a Graph subscription validation check or notification batch, verifying subscription secrets, resource scope, and
// deduplication.
func Receive(r Request, book Book) Received {
	if token := r.Query.Get("validationToken"); token != "" {
		return Received{Status: http.StatusOK, Type: "text/plain; charset=utf-8", Body: token, Validation: true}
	}
	if r.Method != http.MethodPost {
		return Received{Status: http.StatusBadRequest}
	}
	limit := r.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	switch {
	case err != nil:
		return Received{Status: http.StatusBadRequest}
	case int64(len(data)) > limit:
		return Received{Status: http.StatusRequestEntityTooLarge}
	case !utf8.Valid(data):
		return Received{Status: http.StatusBadRequest}
	}
	var batch struct {
		Value  []json.RawMessage `json:"value"`
		Tokens []string          `json:"validationTokens"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if decoder.Decode(&batch) != nil || batch.Value == nil {
		return Received{Status: http.StatusBadRequest}
	}
	out := Received{Tokens: batch.Tokens}
	seen := map[string]bool{}
	for _, raw := range batch.Value {
		var n Notification
		if json.Unmarshal(raw, &n) != nil || strings.TrimSpace(n.Subscription) == "" {
			out.Other++
			continue
		}
		n.Raw = raw
		secret, resource, kept := book.Subscription(n.Subscription)
		if !kept || !StateMatches(n, secret) {
			out.Refused++
			continue
		}
		if n.Lifecycle == "" && !Under(n.Resource, resource) {
			out.Other++
			continue
		}
		key := ReceiptKey(n)
		if seen[key] || book.Taken(key) {
			out.Duplicates++
			continue
		}
		seen[key] = true
		if n.Lifecycle != "" {
			out.Lifecycle = append(out.Lifecycle, n)
		} else {
			out.Changes = append(out.Changes, n)
		}
	}
	out.Status = out.Answer()
	return out
}

// Answer returns the HTTP status code for the batch result (202 if accepted or duplicate, 403 if all failed auth, 400 otherwise).
func (r Received) Answer() int {
	switch {
	case r.Taken() > 0 || r.Duplicates > 0:
		return http.StatusAccepted
	case r.Refused > 0 && r.Other == 0:
		return http.StatusForbidden
	}
	return http.StatusBadRequest
}
