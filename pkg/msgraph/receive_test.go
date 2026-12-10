package msgraph

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// book is an in-memory Book implementation for tests.
type book struct {
	subscriptions map[string][2]string
	taken         map[string]bool
}

func (b book) Subscription(id string) (string, string, bool) {
	kept, ok := b.subscriptions[id]
	return kept[0], kept[1], ok
}

func (b book) Taken(key string) bool { return b.taken[key] }

// TestTheReceiverTakesWhatGraphPosts verifies Graph validation checks and notification batch handling.
func TestTheReceiverTakesWhatGraphPosts(t *testing.T) {
	kept := book{subscriptions: map[string][2]string{
		"sub-1": {"right-secret", "communications/onlineMeetings/getAllTranscripts"},
		"sub-2": {"other-secret", "users/u1/messages"},
	}, taken: map[string]bool{"id:seen-before": true}}
	change := func(id, subscription, state, resource string) string {
		return `{"id": "` + id + `", "subscriptionId": "` + subscription + `", "clientState": "` + state + `", "changeType": "created", ` +
			`"resource": "` + resource + `", "tenantId": "t1", "resourceData": {"id": "x"}}`
	}
	batch := func(items ...string) string { return `{"value": [` + strings.Join(items, ", ") + `]}` }
	transcript := "users('o1')/onlineMeetings('m1')/transcripts('t1')"
	cases := []struct {
		name   string
		method string
		query  string
		body   string
		limit  int64
		status int
		// Expected counts for accepted, duplicate, rejected, and other notifications.
		changes, lifecycle, duplicates, refused, other int
		answer                                         string
	}{
		{name: "validation POST returns token", method: http.MethodPost,
			query: "validationToken=Validation%3A+Testing+client+application", status: http.StatusOK,
			answer: "Validation: Testing client application"},
		{name: "validation GET returns token", method: http.MethodGet, query: "validationToken=abc", status: http.StatusOK,
			answer: "abc"},
		{name: "plain GET returns 400", method: http.MethodGet, status: http.StatusBadRequest},
		{name: "valid notification is accepted", method: http.MethodPost,
			body: batch(change("n1", "sub-1", "right-secret", transcript)), status: http.StatusAccepted, changes: 1},
		{name: "wrong secret is rejected", method: http.MethodPost,
			body: batch(change("n2", "sub-1", "wrong-secret", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "empty secret is rejected", method: http.MethodPost,
			body: batch(change("n3", "sub-1", "", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "unknown subscription is rejected", method: http.MethodPost,
			body: batch(change("n4", "sub-9", "right-secret", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "another subscription secret is rejected", method: http.MethodPost,
			body: batch(change("n5", "sub-1", "other-secret", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "previously seen notification is counted as duplicate", method: http.MethodPost,
			body: batch(change("seen-before", "sub-1", "right-secret", transcript)), status: http.StatusAccepted, duplicates: 1},
		{name: "duplicate notification in same batch is accepted once", method: http.MethodPost,
			body:   batch(change("n6", "sub-1", "right-secret", transcript), change("n6", "sub-1", "right-secret", transcript)),
			status: http.StatusAccepted, changes: 1, duplicates: 1},
		{name: "out-of-scope resource is counted as other", method: http.MethodPost,
			body: batch(change("n7", "sub-2", "other-secret", "users/u2/messages/m1")), status: http.StatusBadRequest, other: 1},
		{name: "lifecycle event is accepted", method: http.MethodPost,
			body: batch(`{"subscriptionId": "sub-1", "clientState": "right-secret", "lifecycleEvent": "reauthorizationRequired", ` +
				`"subscriptionExpirationDateTime": "2026-12-03T11:00:00Z", "tenantId": "t1"}`), status: http.StatusAccepted, lifecycle: 1},
		{name: "lifecycle event with wrong secret is rejected", method: http.MethodPost,
			body:   batch(`{"subscriptionId": "sub-1", "clientState": "nope", "lifecycleEvent": "subscriptionRemoved"}`),
			status: http.StatusForbidden, refused: 1},
		{name: "mixed valid and invalid batch is accepted", method: http.MethodPost,
			body:   batch(change("n8", "sub-1", "right-secret", transcript), change("n9", "sub-1", "bad", transcript)),
			status: http.StatusAccepted, changes: 1, refused: 1},
		{name: "oversized batch returns 413", method: http.MethodPost, limit: 64,
			body: batch(change("n10", "sub-1", "right-secret", transcript)), status: http.StatusRequestEntityTooLarge},
		{name: "non-JSON body returns 400", method: http.MethodPost, body: "value=1", status: http.StatusBadRequest},
		{name: "JSON without value array returns 400", method: http.MethodPost, body: `{"items": []}`,
			status: http.StatusBadRequest},
		{name: "invalid UTF-8 body returns 400", method: http.MethodPost, body: "{\"value\": [\"\xff\"]}",
			status: http.StatusBadRequest},
		{name: "non-object notification item is counted as other", method: http.MethodPost, body: batch(`"nothing"`),
			status: http.StatusBadRequest, other: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			query, err := url.ParseQuery(c.query)
			if err != nil {
				t.Fatal(err)
			}
			got := Receive(Request{Method: c.method, Query: query, Body: strings.NewReader(c.body), Limit: c.limit}, kept)
			if got.Status != c.status {
				t.Fatalf("status = %d, want %d", got.Status, c.status)
			}
			if len(got.Changes) != c.changes || len(got.Lifecycle) != c.lifecycle || got.Duplicates != c.duplicates ||
				got.Refused != c.refused || got.Other != c.other {
				t.Fatalf("counts = (changes=%d, lifecycle=%d, dup=%d, refused=%d, other=%d), want (%d, %d, %d, %d, %d)",
					len(got.Changes), len(got.Lifecycle), got.Duplicates, got.Refused, got.Other,
					c.changes, c.lifecycle, c.duplicates, c.refused, c.other)
			}
			if c.answer != "" && (got.Body != c.answer || !strings.HasPrefix(got.Type, "text/plain") || !got.Validation) {
				t.Fatalf("body = %q (type %q, validation=%v)", got.Body, got.Type, got.Validation)
			}
			for _, n := range got.Changes {
				if len(n.Raw) == 0 || n.Subscription == "" {
					t.Fatal("accepted notification missing raw payload or subscription ID")
				}
			}
		})
	}
}
