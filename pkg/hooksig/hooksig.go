// Package hooksig verifies and signs inbound webhook requests across supported signature schemes,
// supporting rotating secrets and custom-sender instructions.
package hooksig

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Window is the maximum allowed clock skew (5 minutes) for timestamped webhook signatures.
const Window = 5 * time.Minute

// Supported webhook signature scheme identifiers.
const (
	// Auto detects the scheme from the first matching entry in Schemes.
	Auto      = "auto"
	Standard  = "standard"
	Icebath   = "icebath"
	Linear    = "linear"
	GitHub    = "github"
	GitLab    = "gitlab"
	Generic   = "generic"
	GenericV1 = "generic-v1"
)

// Signature and timestamp header names for generic and icebath schemes.
const (
	SignatureV2Header = "X-Webhook-Signature-V2"
	TimestampHeader   = "X-Webhook-Timestamp"
	SignatureV1Header = "X-Webhook-Signature"
	IcebathHeader     = "X-Icebath-Signature-256"
)

// Request stores the incoming HTTP headers, raw body, and verification timestamp for signature checking.
type Request struct {
	Header http.Header
	Body   []byte
	Now    time.Time
}

// Secrets stores the active webhook secret and an optional expiring previous secret for rotation.
type Secrets struct {
	Current, Previous string
	PreviousUntil     time.Time
}

// Verdict describes a verified webhook signature, including the matched scheme and whether it used the previous secret or is replayable.
type Verdict struct {
	Scheme     string
	Previous   bool
	Replayable bool
}

// Refusal is the user-facing error returned when webhook signature verification fails.
type Refusal struct {
	Reason string
	Scheme string
}

func (r *Refusal) Error() string { return r.Reason }

func refused(scheme, reason string) error { return &Refusal{Scheme: scheme, Reason: reason} }

// Scheme defines how a webhook signature format is detected, verified, signed, and documented for senders.
type Scheme struct {
	// Name is the scheme identifier; Title and About are display strings for users.
	Name, Title, About string
	// Replayable is true when the scheme signs only the body without a timestamp.
	Replayable bool
	// Written is true for icebath-defined schemes intended for custom user senders.
	Written bool
	// carries reports whether the request includes headers for this scheme.
	carries func(header http.Header) bool
	// check verifies the request signature against secret.
	check func(r Request, secret string) error
	// sign sets signature headers on header for body using secret and now.
	sign func(header http.Header, body []byte, secret string, now time.Time)
	// lines returns sender setup instructions for address.
	lines func(address string) []string
}

// Schemes lists all supported signature schemes in auto-detection priority order.
var Schemes = []Scheme{
	{Name: Standard, Title: "Svix and Standard Webhooks", About: "webhook-id, webhook-timestamp, and webhook-signature (or svix-* headers)",
		carries: func(h http.Header) bool { return len(standardHeaders(h)) > 0 }, check: standardCheck, sign: standardSign,
		lines: func(string) []string {
			return []string{"Configure the service to send webhook-id, webhook-timestamp, and webhook-signature (or svix-* headers) to this URL, " +
				"using the secret as the signing secret (either whsec_ base64 or plain text)."}
		}},
	{Name: Icebath, Title: "icebath", About: "X-Icebath-Signature-256, used by icebath shell hooks and tests", Written: true,
		Replayable: true, carries: func(h http.Header) bool { return h.Get(IcebathHeader) != "" },
		check: func(r Request, secret string) error {
			return matches(Icebath, r.Header.Get(IcebathHeader), "sha256=", hexHMAC(secret, r.Body))
		},
		sign: func(h http.Header, body []byte, secret string, _ time.Time) {
			h.Set(IcebathHeader, "sha256="+hexHMAC(secret, body))
		},
		lines: func(address string) []string {
			return []string{"POST the event to " + address + ".",
				IcebathHeader + ": sha256= followed by lowercase hex HMAC-SHA256 of the exact request body using the secret.",
				"This signs only the body without a timestamp, so captured requests can be replayed. icebath shell hooks also include " +
					SignatureV2Header + " and " + TimestampHeader + ", which are verified by the timestamped generic scheme."}
		}},
	{Name: Linear, Title: "Linear", About: "linear-signature (hex HMAC-SHA256 of the body)",
		carries: func(h http.Header) bool { return h.Get("linear-signature") != "" },
		check: func(r Request, secret string) error {
			return matches(Linear, r.Header.Get("linear-signature"), "", hexHMAC(secret, r.Body))
		},
		sign: func(h http.Header, body []byte, secret string, _ time.Time) {
			h.Set("linear-signature", hexHMAC(secret, body))
		},
		lines: func(string) []string {
			return []string{"Configure Linear with this URL and the webhook signing secret; it signs requests with linear-signature."}
		}},
	{Name: GitHub, Title: "GitHub", About: "X-Hub-Signature-256 (sha256= plus hex HMAC-SHA256 of the body)",
		carries: func(h http.Header) bool { return h.Get("X-Hub-Signature-256") != "" },
		check: func(r Request, secret string) error {
			return matches(GitHub, r.Header.Get("X-Hub-Signature-256"), "sha256=", hexHMAC(secret, r.Body))
		},
		sign: func(h http.Header, body []byte, secret string, _ time.Time) {
			h.Set("X-Hub-Signature-256", "sha256="+hexHMAC(secret, body))
		},
		lines: func(string) []string {
			return []string{"Configure GitHub with this payload URL, content type application/json, and the webhook secret; it signs requests " +
				"with X-Hub-Signature-256."}
		}},
	{Name: GitLab, Title: "GitLab", About: "X-Gitlab-Token (shared secret header)", Replayable: true,
		carries: func(h http.Header) bool { return h.Get("X-Gitlab-Token") != "" },
		check: func(r Request, secret string) error {
			if !hmac.Equal([]byte(r.Header.Get("X-Gitlab-Token")), []byte(secret)) {
				return refused(GitLab, "The X-Gitlab-Token header does not match the webhook secret.")
			}
			return nil
		},
		sign: func(h http.Header, _ []byte, secret string, _ time.Time) { h.Set("X-Gitlab-Token", secret) },
		lines: func(string) []string {
			return []string{"Configure GitLab with this URL and the webhook secret token; it sends the secret in X-Gitlab-Token."}
		}},
	{Name: Generic, Title: "Generic, with a timestamp", About: "X-Webhook-Signature-V2 over X-Webhook-Timestamp and the body", Written: true,
		carries: func(h http.Header) bool { return h.Get(SignatureV2Header) != "" }, check: genericCheck, sign: genericSign,
		lines: genericLines},
	{Name: GenericV1, Title: "Generic, body only", About: "X-Webhook-Signature over the body (vulnerable to replay)",
		Replayable: true, Written: true,
		carries: func(h http.Header) bool { return h.Get(SignatureV1Header) != "" },
		check: func(r Request, secret string) error {
			return matches(GenericV1, r.Header.Get(SignatureV1Header), "", hexHMAC(secret, r.Body))
		},
		sign: func(h http.Header, body []byte, secret string, _ time.Time) {
			h.Set(SignatureV1Header, hexHMAC(secret, body))
		},
		lines: genericV1Lines},
}

// Named looks up a signature scheme by name (including Auto or empty string), returning false if unknown.
func Named(name string) (Scheme, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == Auto {
		return Scheme{Name: Auto, Title: "Any supported scheme", About: "Accepts whichever supported signature headers the request includes"}, true
	}
	for _, scheme := range Schemes {
		if scheme.Name == name {
			return scheme, true
		}
	}
	return Scheme{}, false
}

// Names returns all valid scheme names in configuration order, starting with Auto.
func Names() []string {
	out := []string{Auto}
	for _, scheme := range Schemes {
		out = append(out, scheme.Name)
	}
	return out
}

// Verify checks r against scheme (or auto-detects from Schemes when Auto) using Current and unexpired Previous secrets.
// Failures return a *Refusal describing why verification failed.
func Verify(r Request, scheme string, secrets Secrets) (Verdict, error) {
	if strings.TrimSpace(secrets.Current) == "" {
		return Verdict{}, refused("", "The webhook has no secret configured, so signatures cannot be verified.")
	}
	if r.Now.IsZero() {
		r.Now = time.Now()
	}
	carried := ""
	for _, s := range Schemes {
		if s.carries(r.Header) {
			carried = s.Name
			break
		}
	}
	wanted, known := Named(scheme)
	switch {
	case !known:
		return Verdict{}, refused("", "Unknown webhook signature scheme "+scheme+".")
	case carried == "" && wanted.Name == Auto:
		return Verdict{}, refused("", "The request does not include a supported signature header.")
	case carried == "":
		return Verdict{}, refused(wanted.Name, "The request has no signature, and the webhook requires "+wanted.Title+" signatures.")
	case wanted.Name != Auto && !wanted.carries(r.Header):
		got, _ := Named(carried)
		return Verdict{}, refused(wanted.Name, "The request uses "+got.Title+" signatures, but the webhook requires "+wanted.Title+".")
	}
	used := wanted
	if wanted.Name == Auto {
		used, _ = Named(carried)
	}
	keys := []string{secrets.Current}
	if secrets.Previous != "" && r.Now.Before(secrets.PreviousUntil) {
		keys = append(keys, secrets.Previous)
	}
	var first error
	for i, key := range keys {
		err := used.check(r, key)
		if err == nil {
			return Verdict{Scheme: used.Name, Previous: i > 0, Replayable: used.Replayable}, nil
		}
		if first == nil {
			first = err
		}
	}
	return Verdict{Scheme: used.Name}, first
}

// Sign writes signature headers for body onto header using scheme (Auto defaults to Generic), returning false if scheme is unknown.
func Sign(scheme string, header http.Header, body []byte, secret string, now time.Time) bool {
	s, known := Named(scheme)
	if !known {
		return false
	}
	if s.Name == Auto {
		s, _ = Named(Generic)
	}
	if now.IsZero() {
		now = time.Now()
	}
	s.sign(header, body, secret, now)
	return true
}

// Sender returns setup or signing instructions for posting to address with this scheme, or nil for Auto.
func (s Scheme) Sender(address string) []string {
	if s.lines == nil {
		return nil
	}
	return s.lines(address)
}

// hexHMAC computes the lowercase hex HMAC-SHA256 digest of data keyed by secret.
func hexHMAC(secret string, data []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

// matches compares comma- or whitespace-separated signatures in header against expected in constant time.
func matches(scheme, header, prefix, expected string) error {
	want, _ := hex.DecodeString(expected)
	for _, given := range strings.FieldsFunc(header, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		digest, ok := strings.CutPrefix(given, prefix)
		if !ok && prefix != "" && strings.HasPrefix(strings.ToLower(given), prefix) {
			digest, ok = given[len(prefix):], true
		}
		if !ok {
			continue
		}
		if got, err := hex.DecodeString(digest); err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	if strings.TrimSpace(header) == "" {
		return refused(scheme, "The signature header is empty.")
	}
	return refused(scheme, "The signature does not match the webhook secret.")
}

// fresh validates that stamp is a Unix timestamp in seconds within Window of now.
func fresh(scheme, stamp string, now time.Time) error {
	seconds, err := strconv.ParseInt(strings.TrimSpace(stamp), 10, 64)
	if err != nil {
		return refused(scheme, "The event timestamp "+strconv.Quote(stamp)+" is not a valid Unix timestamp in seconds.")
	}
	if d := now.Sub(time.Unix(seconds, 0)); d > Window || d < -Window {
		return refused(scheme, "The event timestamp is more than 5 minutes from the current time and may be a replay.")
	}
	return nil
}

// standardHeaders extracts the Svix or Standard Webhooks (id, timestamp, signature) headers, or returns nil if absent.
func standardHeaders(h http.Header) []string {
	svix := []string{h.Get("svix-id"), h.Get("svix-timestamp"), h.Get("svix-signature")}
	if svix[0] != "" || svix[1] != "" || svix[2] != "" {
		return svix
	}
	if h.Get("webhook-signature") != "" {
		return []string{h.Get("webhook-id"), h.Get("webhook-timestamp"), h.Get("webhook-signature")}
	}
	return nil
}

// standardKey decodes a whsec_ base64 key or returns secret directly, returning false for empty or invalid base64 keys.
func standardKey(secret string) ([]byte, bool) {
	encoded, ok := strings.CutPrefix(secret, "whsec_")
	if !ok {
		return []byte(secret), true
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(bytes.Trim(decoded, "\x00 \t\r\n\v\f")) == 0 {
		return nil, false
	}
	return decoded, true
}

// standardCheck verifies a Svix or Standard Webhooks signature over "<id>.<timestamp>.<body>".
func standardCheck(r Request, secret string) error {
	headers := standardHeaders(r.Header)
	if len(headers) < 3 || headers[0] == "" || headers[1] == "" || headers[2] == "" {
		return refused(Standard, "The request includes partial Svix or Standard Webhooks headers (id, timestamp, and signature are all required).")
	}
	if err := fresh(Standard, headers[1], r.Now); err != nil {
		return err
	}
	key, ok := standardKey(secret)
	if !ok {
		return refused(Standard, "The webhook secret starts with whsec_ but is not valid base64.")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(headers[0] + "." + headers[1] + "."))
	mac.Write(r.Body)
	expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for _, part := range strings.Fields(headers[2]) {
		if version, signature, ok := strings.Cut(part, ","); ok && version == "v1" && hmac.Equal([]byte(signature), []byte(expected)) {
			return nil
		}
	}
	return refused(Standard, "The signature does not match the webhook secret.")
}

func standardSign(h http.Header, body []byte, secret string, now time.Time) {
	key, _ := standardKey(secret)
	id, stamp := "msg_icebath_"+strconv.FormatInt(now.UnixNano(), 36), strconv.FormatInt(now.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + stamp + "."))
	mac.Write(body)
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", stamp)
	h.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

// genericCheck verifies X-Webhook-Signature-V2 over "<timestamp>.<body>" and ensures the timestamp is within Window.
func genericCheck(r Request, secret string) error {
	stamp := r.Header.Get(TimestampHeader)
	if strings.TrimSpace(stamp) == "" {
		return refused(Generic, "The request includes "+SignatureV2Header+" without "+TimestampHeader+" and cannot be verified.")
	}
	if err := fresh(Generic, stamp, r.Now); err != nil {
		return err
	}
	return matches(Generic, r.Header.Get(SignatureV2Header), "", hexHMAC(secret, append([]byte(stamp+"."), r.Body...)))
}

func genericSign(h http.Header, body []byte, secret string, now time.Time) {
	stamp := strconv.FormatInt(now.Unix(), 10)
	h.Set(TimestampHeader, stamp)
	h.Set(SignatureV2Header, hexHMAC(secret, append([]byte(stamp+"."), body...)))
}

// genericLines returns custom-sender signing instructions for the timestamped generic scheme.
func genericLines(address string) []string {
	return []string{
		"POST the event to " + address + " with the exact signed body.",
		TimestampHeader + ": Unix timestamp in integer seconds since 1970-01-01 UTC (for example, 1767225600).",
		SignatureV2Header + ": lowercase hex HMAC-SHA256 over the timestamp, '.', and body: " +
			"hex(hmac_sha256(secret, timestamp + \".\" + body)).",
		"Requests are rejected if the timestamp differs from the server clock by more than 5 minutes, or if the signature matches neither " +
			"the current secret nor an active previous secret during rotation. Multiple comma-separated signatures are supported.",
		"Example: ts=$(date +%s) && sig=$(printf '%s.%s' \"$ts\" \"$body\" | openssl dgst -sha256 -hmac \"$secret\" -r | cut -d' ' -f1) && " +
			"curl -X POST -H \"" + TimestampHeader + ": $ts\" -H \"" + SignatureV2Header + ": $sig\" -H 'Content-Type: application/json' " +
			"--data-binary \"$body\" " + address,
	}
}

// genericV1Lines returns custom-sender signing instructions for the body-only generic scheme.
func genericV1Lines(address string) []string {
	return []string{
		"POST the event to " + address + " with the exact signed body.",
		SignatureV1Header + ": lowercase hex HMAC-SHA256 over the body using the webhook secret: hex(hmac_sha256(secret, body)).",
		"This signs only the body without a timestamp, so captured requests can be replayed. Use " + SignatureV2Header + " when the " +
			"sender can include a timestamp.",
		"Example: sig=$(printf '%s' \"$body\" | openssl dgst -sha256 -hmac \"$secret\" -r | cut -d' ' -f1) && curl -X POST -H \"" +
			SignatureV1Header + ": $sig\" -H 'Content-Type: application/json' --data-binary \"$body\" " + address,
	}
}
