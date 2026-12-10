// Package msgraph handles Microsoft Graph webhook validation, change notifications, rich-notification decryption, token verification, and
// subscription lifetimes.
package msgraph

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// Graph subscription lifecycle event types.
const (
	// Reauthorize indicates the subscription needs renewal.
	Reauthorize = "reauthorizationRequired"
	// Removed indicates Graph deleted the subscription.
	Removed = "subscriptionRemoved"
	// Missed indicates some notifications could not be delivered.
	Missed = "missed"
)

// Change types reported by Graph notifications.
const (
	Created = "created"
	Updated = "updated"
	Deleted = "deleted"
)

// Changes lists Graph change types in canonical order.
var Changes = []string{Created, Updated, Deleted}

// Notification represents a Microsoft Graph change or lifecycle notification.
type Notification struct {
	ID           string `json:"id,omitempty"`
	Subscription string `json:"subscriptionId"`
	// Subscription expiration timestamp.
	Ends        string         `json:"subscriptionExpirationDateTime,omitempty"`
	ClientState string         `json:"clientState,omitempty"`
	Change      string         `json:"changeType,omitempty"`
	Resource    string         `json:"resource,omitempty"`
	Tenant      string         `json:"tenantId,omitempty"`
	Lifecycle   string         `json:"lifecycleEvent,omitempty"`
	Data        map[string]any `json:"resourceData,omitempty"`
	// Encrypted resource payload in a rich notification.
	Encrypted *Content `json:"encryptedContent,omitempty"`
	// Decrypted JSON resource payload.
	Decrypted json.RawMessage `json:"-"`
	// Raw JSON notification object.
	Raw json.RawMessage `json:"-"`
}

// Content contains encrypted resource data from a rich notification.
type Content struct {
	Data        string `json:"data"`
	Signature   string `json:"dataSignature"`
	Key         string `json:"dataKey"`
	Certificate string `json:"encryptionCertificateId"`
	Thumbprint  string `json:"encryptionCertificateThumbprint,omitempty"`
}

// ReceiptKey returns a deduplication key for n using its ID or a canonical SHA-256 digest.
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

// StateMatches compares n.ClientState against secret in constant time.
func StateMatches(n Notification, secret string) bool {
	given, want := strings.TrimSpace(n.ClientState), strings.TrimSpace(secret)
	return given != "" && want != "" && subtle.ConstantTimeCompare([]byte(given), []byte(want)) == 1
}

// plainResource normalizes a resource path for prefix and lifetime matching.
func plainResource(resource string) string {
	resource, _, _ = strings.Cut(strings.TrimSpace(resource), "?")
	return strings.ToLower(strings.Trim(resource, "/"))
}

// Under reports whether resource falls under the subscribed resource path.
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

// ChangeFor returns the default change type for resource ("created" for transcript/recording/call-record feeds, "updated" otherwise).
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

// ChangesOf normalizes words into canonical change types (defaulting via ChangeFor when empty) and returns any unrecognized values.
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
