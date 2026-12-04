// Package msgraph reads what Microsoft Graph posts about the subscriptions an app keeps: the check of an address Graph asks for before it
// makes a subscription, the change notifications of a batch with the secret each carries, the news of the subscriptions themselves, the
// resource data a rich notification carries encrypted for the app, the tokens that prove Microsoft sent it, and how long Graph lets a
// subscription of each resource last. It knows nothing of where subscriptions are kept: what a receiver needs of them is a Book
package msgraph

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// News Graph posts of a subscription rather than of a change, as its lifecycle event names it
const (
	// Graph asks the app to sign the subscription in again, which a renewal does
	Reauthorize = "reauthorizationRequired"
	// Graph removed the subscription, which the app makes again
	Removed = "subscriptionRemoved"
	// Graph could not deliver some notifications, so what changed meanwhile reached the app by no notification
	Missed = "missed"
)

// Kinds of change a subscription tells of
const (
	Created = "created"
	Updated = "updated"
	Deleted = "deleted"
)

// The kinds of change Graph tells of, in the order they are said
var Changes = []string{Created, Updated, Deleted}

// A notification of a change, or news of a subscription, as Graph posts it
type Notification struct {
	ID           string `json:"id,omitempty"`
	Subscription string `json:"subscriptionId"`
	// When the subscription ends as Graph has it
	Ends        string         `json:"subscriptionExpirationDateTime,omitempty"`
	ClientState string         `json:"clientState,omitempty"`
	Change      string         `json:"changeType,omitempty"`
	Resource    string         `json:"resource,omitempty"`
	Tenant      string         `json:"tenantId,omitempty"`
	Lifecycle   string         `json:"lifecycleEvent,omitempty"`
	Data        map[string]any `json:"resourceData,omitempty"`
	// The changed resource itself, encrypted for the app, in a rich notification
	Encrypted *Content `json:"encryptedContent,omitempty"`
	// The changed resource as JSON once decrypted, empty for a notification that carried none
	Decrypted json.RawMessage `json:"-"`
	// The notification whole, as it came
	Raw json.RawMessage `json:"-"`
}

// Resource data Graph encrypted for the app: the data, its signature and the key it was encrypted with, each base64, and the certificate
// whose public key encrypted that key
type Content struct {
	Data        string `json:"data"`
	Signature   string `json:"dataSignature"`
	Key         string `json:"dataKey"`
	Certificate string `json:"encryptionCertificateId"`
	Thumbprint  string `json:"encryptionCertificateThumbprint,omitempty"`
}

// Key a notification is known by when it comes again: Graph's id of it, otherwise a digest of the notification as it came, its keys in
// order
func ReceiptKey(n Notification) string {
	if id := strings.TrimSpace(n.ID); id != "" {
		return "id:" + id
	}
	canonical := []byte(n.Raw)
	var whole any
	if json.Unmarshal(n.Raw, &whole) == nil {
		if again, err := json.Marshal(whole); err == nil {
			canonical = again
		}
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Whether the secret the notification carries is the subscription's, compared in constant time. Never for an empty one
func StateMatches(n Notification, secret string) bool {
	given, want := strings.TrimSpace(n.ClientState), strings.TrimSpace(secret)
	return given != "" && want != "" && subtle.ConstantTimeCompare([]byte(given), []byte(want)) == 1
}

// A resource as it is compared: lower case, no slash at either end, no query, quotes around ids kept
func plainResource(resource string) string {
	resource, _, _ = strings.Cut(strings.TrimSpace(resource), "?")
	return strings.ToLower(strings.Trim(resource, "/"))
}

// Whether the resource a notification names lies under the one subscribed to: the same, below it, one of its items by id, or, for the
// collections Graph tells of across an organisation (every transcript, every recording, every call record), an item of that kind under
// any meeting
func Under(resource, subscribed string) bool {
	resource, subscribed = plainResource(resource), strings.TrimRight(plainResource(subscribed), "*/")
	if subscribed == "" {
		return false
	}
	if resource == subscribed || strings.HasPrefix(resource, subscribed+"/") || strings.HasPrefix(resource, subscribed+"(") {
		return true
	}
	for collection, item := range map[string]string{"getalltranscripts": "/transcripts", "getallrecordings": "/recordings",
		"getallmessages": "/messages", "getallmembers": "/members", "getallchannels": "/channels"} {
		if strings.HasSuffix(subscribed, "/"+collection) && strings.Contains(resource, item) {
			return true
		}
	}
	return strings.HasPrefix(subscribed, "communications/callrecords") && strings.Contains(resource, "callrecords")
}

// The change Graph tells of for a resource when none is named: created for the collections of transcripts, recordings and call records,
// updated for the rest, as alpha chose
func ChangeFor(resource string) string {
	lowered := plainResource(resource)
	for _, prefix := range []string{"communications/onlinemeetings/getalltranscripts", "communications/onlinemeetings/getallrecordings",
		"communications/callrecords"} {
		if strings.HasPrefix(lowered, prefix) {
			return Created
		}
	}
	return Updated
}

// The kinds of change of a list, each known one once, in Graph's order, Graph's own for the resource when the list names none. And the
// words that name no kind
func ChangesOf(resource string, words []string) ([]string, []string) {
	var out, unknown []string
	for _, word := range words {
		word = strings.ToLower(strings.TrimSpace(word))
		switch {
		case word == "":
		case slices.Contains(Changes, word):
			if !slices.Contains(out, word) {
				out = append(out, word)
			}
		default:
			unknown = append(unknown, word)
		}
	}
	if len(out) == 0 {
		return []string{ChangeFor(resource)}, unknown
	}
	slices.SortFunc(out, func(a, b string) int { return slices.Index(Changes, a) - slices.Index(Changes, b) })
	return out, unknown
}
