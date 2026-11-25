package msgraph

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Subscriptions and receipts as a receiver keeps them
type book struct {
	subscriptions map[string][2]string
	taken         map[string]bool
}

func (b book) Subscription(id string) (string, string, bool) {
	kept, ok := b.subscriptions[id]
	return kept[0], kept[1], ok
}

func (b book) Taken(key string) bool { return b.taken[key] }

// What Graph posts to the receiver's address, and what each is answered with and taken as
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
		// Changes and news taken, and those taken before, refused and of nothing kept
		changes, lifecycle, duplicates, refused, other int
		answer                                         string
	}{
		{name: "the check of a new address is answered with its token", method: http.MethodPost,
			query: "validationToken=Validation%3A+Testing+client+application", status: http.StatusOK,
			answer: "Validation: Testing client application"},
		{name: "the check of the address answers a GET too", method: http.MethodGet, query: "validationToken=abc", status: http.StatusOK,
			answer: "abc"},
		{name: "a GET that checks nothing is refused", method: http.MethodGet, status: http.StatusBadRequest},
		{name: "a notification carrying its subscription's secret is taken", method: http.MethodPost,
			body: batch(change("n1", "sub-1", "right-secret", transcript)), status: http.StatusAccepted, changes: 1},
		{name: "a notification carrying another secret is refused", method: http.MethodPost,
			body: batch(change("n2", "sub-1", "wrong-secret", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "a notification carrying no secret is refused", method: http.MethodPost,
			body: batch(change("n3", "sub-1", "", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "a notification of a subscription not kept is refused, whatever its secret", method: http.MethodPost,
			body: batch(change("n4", "sub-9", "right-secret", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "another subscription's secret is no proof", method: http.MethodPost,
			body: batch(change("n5", "sub-1", "other-secret", transcript)), status: http.StatusForbidden, refused: 1},
		{name: "a notification taken before is known and answered as taken", method: http.MethodPost,
			body: batch(change("seen-before", "sub-1", "right-secret", transcript)), status: http.StatusAccepted, duplicates: 1},
		{name: "a notification twice in one batch is taken once", method: http.MethodPost,
			body:   batch(change("n6", "sub-1", "right-secret", transcript), change("n6", "sub-1", "right-secret", transcript)),
			status: http.StatusAccepted, changes: 1, duplicates: 1},
		{name: "a notification of a resource its subscription does not tell of is left aside", method: http.MethodPost,
			body: batch(change("n7", "sub-2", "other-secret", "users/u2/messages/m1")), status: http.StatusBadRequest, other: 1},
		{name: "news of a subscription is taken apart from changes", method: http.MethodPost,
			body: batch(`{"subscriptionId": "sub-1", "clientState": "right-secret", "lifecycleEvent": "reauthorizationRequired", ` +
				`"subscriptionExpirationDateTime": "2026-12-03T11:00:00Z", "tenantId": "t1"}`), status: http.StatusAccepted, lifecycle: 1},
		{name: "news of a subscription with the wrong secret is refused", method: http.MethodPost,
			body:   batch(`{"subscriptionId": "sub-1", "clientState": "nope", "lifecycleEvent": "subscriptionRemoved"}`),
			status: http.StatusForbidden, refused: 1},
		{name: "a batch with one taken and one refused is accepted", method: http.MethodPost,
			body:   batch(change("n8", "sub-1", "right-secret", transcript), change("n9", "sub-1", "bad", transcript)),
			status: http.StatusAccepted, changes: 1, refused: 1},
		{name: "a batch past the limit is too large", method: http.MethodPost, limit: 64,
			body: batch(change("n10", "sub-1", "right-secret", transcript)), status: http.StatusRequestEntityTooLarge},
		{name: "what is no JSON is refused", method: http.MethodPost, body: "value=1", status: http.StatusBadRequest},
		{name: "JSON with no list of notifications is refused", method: http.MethodPost, body: `{"items": []}`,
			status: http.StatusBadRequest},
		{name: "text that is no UTF-8 is refused", method: http.MethodPost, body: "{\"value\": [\"\xff\"]}",
			status: http.StatusBadRequest},
		{name: "an item that is no notification is left aside", method: http.MethodPost, body: batch(`"nothing"`),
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
				t.Fatalf("answered %d, not %d", got.Status, c.status)
			}
			if len(got.Changes) != c.changes || len(got.Lifecycle) != c.lifecycle || got.Duplicates != c.duplicates ||
				got.Refused != c.refused || got.Other != c.other {
				t.Fatalf("took %d changes and %d news, %d known, %d refused, %d left aside", len(got.Changes), len(got.Lifecycle),
					got.Duplicates, got.Refused, got.Other)
			}
			if c.answer != "" && (got.Body != c.answer || !strings.HasPrefix(got.Type, "text/plain") || !got.Validation) {
				t.Fatalf("answered %q as %q", got.Body, got.Type)
			}
			for _, n := range got.Changes {
				if len(n.Raw) == 0 || n.Subscription == "" {
					t.Fatal("a notification taken lost what it came as")
				}
			}
		})
	}
}
