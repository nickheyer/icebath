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

// Largest batch taken when the receiver names no limit, as alpha took them
const DefaultLimit = 1 << 20

// What a receiver knows of the subscriptions a batch may name
type Book interface {
	// The secret notifications of the subscription carry and the resource it tells of. false for a subscription the app does not keep
	Subscription(id string) (secret, resource string, ok bool)
	// Whether a notification of the key was taken before
	Taken(key string) bool
}

// A request Graph made of the receiver's address
type Request struct {
	Method string
	Query  url.Values
	Body   io.Reader
	// Most bytes of a batch, DefaultLimit when zero
	Limit int64
}

// What came of a request: what it is answered with, and what of it was taken
type Received struct {
	// Status, content type and body of the answer
	Status int
	Type   string
	Body   string
	// It was Graph's check of the address, answered with its token
	Validation bool
	// Notifications of changes and news of subscriptions taken, each the first of its key, its secret the subscription's
	Changes, Lifecycle []Notification
	// Tokens a batch of rich notifications carries, which say Microsoft sent it
	Tokens []string
	// Notifications taken before, refused for their secret or their subscription, and those that read as none or of another resource
	Duplicates, Refused, Other int
}

// How many notifications were taken
func (r Received) Taken() int {
	return len(r.Changes) + len(r.Lifecycle)
}

// Reads what Graph made of the address: its check of a new subscription's address answered with its token as plain text, otherwise a batch
// of notifications, each taken only when its subscription is kept, its secret is that subscription's and it was not taken before. The
// answer is alpha's: 202 when any was taken or known, 403 when every one failed its secret, 400 otherwise; 413 past the limit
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

// Status a batch is answered with for what came of it, as alpha answered: 202 when any was taken or known, 403 when every one failed its
// secret, 400 otherwise
func (r Received) Answer() int {
	switch {
	case r.Taken() > 0 || r.Duplicates > 0:
		return http.StatusAccepted
	case r.Refused > 0 && r.Other == 0:
		return http.StatusForbidden
	}
	return http.StatusBadRequest
}
