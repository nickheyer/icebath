// Signatures of the events services post to webhooks: the schemes services sign with, a table the verifier reads in its order, alpha's
// generic one among them (X-Webhook-Signature-V2 over a timestamp and the body, X-Webhook-Signature over the body alone); the secret of a
// webhook and the one before it while a rotation overlaps; and the lines a person writing a sender follows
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

// How far a signed timestamp may be from the listener's clock before the event counts as sent again by someone who saw it: alpha's 300
// seconds, either way
const Window = 5 * time.Minute

// Names a webhook picks its scheme by
const (
	// Whatever scheme the event comes signed in, as alpha checks: the first of the table whose headers it carries decides
	Auto      = "auto"
	Standard  = "standard"
	Icebath   = "icebath"
	Linear    = "linear"
	GitHub    = "github"
	GitLab    = "gitlab"
	Generic   = "generic"
	GenericV1 = "generic-v1"
)

// Headers of the generic scheme and of icebath's own events
const (
	SignatureV2Header = "X-Webhook-Signature-V2"
	TimestampHeader   = "X-Webhook-Timestamp"
	SignatureV1Header = "X-Webhook-Signature"
	IcebathHeader     = "X-Icebath-Signature-256"
)

// One event posted to a webhook: its headers and its body as they came, and the time it is judged at
type Request struct {
	Header http.Header
	Body   []byte
	Now    time.Time
}

// Secrets a webhook takes: its own, and the one it had before a rotation, taken too until the overlap ends
type Secrets struct {
	Current, Previous string
	PreviousUntil     time.Time
}

// What a signature that matched proved: the scheme it came in, that it was signed with the secret before a rotation, and that the scheme
// signs the body alone, so whoever saw the event could send it again
type Verdict struct {
	Scheme     string
	Previous   bool
	Replayable bool
}

// Why an event's signature was refused, a sentence a sender reads, and the scheme it was checked in, empty when none
type Refusal struct {
	Reason string
	Scheme string
}

func (r *Refusal) Error() string { return r.Reason }

func refused(scheme, reason string) error { return &Refusal{Scheme: scheme, Reason: reason} }

// One way services sign what they post
type Scheme struct {
	// Word a webhook names it by, and what a person calls it and what signs that way
	Name, Title, About string
	// It signs the body alone, with no time, so an event seen once can be sent again and still match
	Replayable bool
	// The scheme is icebath's own, for senders a person writes: a webhook of it is shown the lines such a sender follows
	Written bool
	// Whether the event carries the headers of the scheme
	carries func(header http.Header) bool
	// Nil when the signature of the event matches the secret
	check func(r Request, secret string) error
	// Sets the headers a sender of the scheme sets for the body
	sign func(header http.Header, body []byte, secret string, now time.Time)
	// Lines a sender of the scheme follows to post to the address
	lines func(address string) []string
}

// The schemes, in the order the verifier asks whether an event carries each, as alpha does: Svix and Standard Webhooks, icebath's own,
// Linear, GitHub, GitLab, then the generic one with a timestamp, then the generic one of the body alone
var Schemes = []Scheme{
	{Name: Standard, Title: "Svix and Standard Webhooks", About: "webhook-id, webhook-timestamp and webhook-signature, or svix- ones",
		carries: func(h http.Header) bool { return len(standardHeaders(h)) > 0 }, check: standardCheck, sign: standardSign,
		lines: func(string) []string {
			return []string{"The service signs each event with webhook-id, webhook-timestamp and webhook-signature, or the svix- headers. Give it " +
				"the address, and the secret as its signing secret, whsec_ and base64 or as it is."}
		}},
	{Name: Icebath, Title: "icebath's own", About: "X-Icebath-Signature-256 as icebath's shell hooks and tests sign", Written: true,
		Replayable: true, carries: func(h http.Header) bool { return h.Get(IcebathHeader) != "" },
		check: func(r Request, secret string) error {
			return matches(Icebath, r.Header.Get(IcebathHeader), "sha256=", hexHMAC(secret, r.Body))
		},
		sign: func(h http.Header, body []byte, secret string, _ time.Time) {
			h.Set(IcebathHeader, "sha256="+hexHMAC(secret, body))
		},
		lines: func(address string) []string {
			return []string{"POST the event to " + address + ".",
				IcebathHeader + ": sha256= and the lower case hex of HMAC-SHA256 keyed with the secret over the body exactly as sent.",
				"It proves who sent the event, not when, so whoever saw one can send it again. icebath's shell hooks sign each post with " +
					SignatureV2Header + " and " + TimestampHeader + " as well, which a webhook of the generic scheme with a timestamp checks."}
		}},
	{Name: Linear, Title: "Linear", About: "linear-signature, the hex HMAC of the body",
		carries: func(h http.Header) bool { return h.Get("linear-signature") != "" },
		check: func(r Request, secret string) error {
			return matches(Linear, r.Header.Get("linear-signature"), "", hexHMAC(secret, r.Body))
		},
		sign: func(h http.Header, body []byte, secret string, _ time.Time) {
			h.Set("linear-signature", hexHMAC(secret, body))
		},
		lines: func(string) []string {
			return []string{"Linear signs each event with linear-signature. Give it the address, and the secret as the webhook's signing secret."}
		}},
	{Name: GitHub, Title: "GitHub", About: "X-Hub-Signature-256, sha256= and the hex HMAC of the body",
		carries: func(h http.Header) bool { return h.Get("X-Hub-Signature-256") != "" },
		check: func(r Request, secret string) error {
			return matches(GitHub, r.Header.Get("X-Hub-Signature-256"), "sha256=", hexHMAC(secret, r.Body))
		},
		sign: func(h http.Header, body []byte, secret string, _ time.Time) {
			h.Set("X-Hub-Signature-256", "sha256="+hexHMAC(secret, body))
		},
		lines: func(string) []string {
			return []string{"GitHub signs each event with X-Hub-Signature-256. Give it the address as the payload address, the content type " +
				"application/json, and the secret as the webhook's secret."}
		}},
	{Name: GitLab, Title: "GitLab", About: "X-Gitlab-Token, the secret itself", Replayable: true,
		carries: func(h http.Header) bool { return h.Get("X-Gitlab-Token") != "" },
		check: func(r Request, secret string) error {
			if !hmac.Equal([]byte(r.Header.Get("X-Gitlab-Token")), []byte(secret)) {
				return refused(GitLab, "The X-Gitlab-Token of the event is not the webhook's secret.")
			}
			return nil
		},
		sign: func(h http.Header, _ []byte, secret string, _ time.Time) { h.Set("X-Gitlab-Token", secret) },
		lines: func(string) []string {
			return []string{"GitLab sends the secret itself as X-Gitlab-Token. Give it the address, and the secret as the webhook's secret token."}
		}},
	{Name: Generic, Title: "Generic, with a timestamp", About: "X-Webhook-Signature-V2 over X-Webhook-Timestamp and the body", Written: true,
		carries: func(h http.Header) bool { return h.Get(SignatureV2Header) != "" }, check: genericCheck, sign: genericSign,
		lines: genericLines},
	{Name: GenericV1, Title: "Generic, the body alone", About: "X-Webhook-Signature over the body, open to being sent again",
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

// The scheme of the name, Auto among them; false for a name no scheme has
func Named(name string) (Scheme, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == Auto {
		return Scheme{Name: Auto, Title: "Any of them", About: "Whatever scheme the event comes signed in"}, true
	}
	for _, scheme := range Schemes {
		if scheme.Name == name {
			return scheme, true
		}
	}
	return Scheme{}, false
}

// Every name a webhook may pick, Auto first
func Names() []string {
	out := []string{Auto}
	for _, scheme := range Schemes {
		out = append(out, scheme.Name)
	}
	return out
}

// Whether the event's signature matches one of the secrets in the scheme the webhook takes, Auto taking the first of the table whose
// headers the event carries and no other, as alpha does: a timestamped generic signature with no timestamp is refused, never checked
// as one of the body alone. A scheme the webhook names takes events signed that way alone. The secret before a rotation is taken until the
// overlap ends. Refused with a Refusal saying why
func Verify(r Request, scheme string, secrets Secrets) (Verdict, error) {
	if strings.TrimSpace(secrets.Current) == "" {
		return Verdict{}, refused("", "The webhook has no secret, so no signature can be checked.")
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
		return Verdict{}, refused("", "The webhook names a signature scheme there is none of, "+scheme+".")
	case carried == "" && wanted.Name == Auto:
		return Verdict{}, refused("", "The event carries no signature the webhook knows.")
	case carried == "":
		return Verdict{}, refused(wanted.Name, "The event carries no signature, and the webhook takes "+wanted.Title+" signatures.")
	case wanted.Name != Auto && !wanted.carries(r.Header):
		got, _ := Named(carried)
		return Verdict{}, refused(wanted.Name, "The event is signed as "+got.Title+", and the webhook takes "+wanted.Title+" signatures alone.")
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

// Sets the headers a sender of the scheme sets for the body at the time, as icebath signs its tests and what it carries; false for a name no
// scheme has, Auto signing as the generic scheme with a timestamp, which no one who saw the event can send again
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

// Lines a person follows to post to the address signed in the scheme: the exact headers and what each holds for a scheme a person writes a
// sender of, where to give the secret for a service's own; none for Auto
func (s Scheme) Sender(address string) []string {
	if s.lines == nil {
		return nil
	}
	return s.lines(address)
}

// Lower case hex of HMAC-SHA256 of the data keyed with the secret
func hexHMAC(secret string, data []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

// Whether the header, after its prefix, holds the expected hex digest, compared in constant time as bytes so hex in either case is taken;
// several digests split by commas or spaces may be given, as a sender signing with a new secret and the old one does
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
		return refused(scheme, "The event's signature is empty.")
	}
	return refused(scheme, "The signature does not match the webhook's secret.")
}

// Whether a timestamp in whole seconds since 1970 lies within the window of now; the refusal when it does not
func fresh(scheme, stamp string, now time.Time) error {
	seconds, err := strconv.ParseInt(strings.TrimSpace(stamp), 10, 64)
	if err != nil {
		return refused(scheme, "The event's timestamp, "+strconv.Quote(stamp)+", is not whole seconds since 1970.")
	}
	if d := now.Sub(time.Unix(seconds, 0)); d > Window || d < -Window {
		return refused(scheme, "The event's timestamp is more than 5 minutes from now, so it counts as sent again by someone who saw it.")
	}
	return nil
}

// The three headers of Svix, else of Standard Webhooks where the event carries a webhook-signature, as alpha reads them; nil when it
// carries neither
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

// The key of a Svix or Standard Webhooks secret: whsec_ and base64 decoded, else the secret as it is; false for a whsec_ that decodes to
// nothing but blanks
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

// Base64 HMAC-SHA256 of the id, the timestamp and the body joined by full stops, matched against any v1 entry of the signature header
func standardCheck(r Request, secret string) error {
	headers := standardHeaders(r.Header)
	if len(headers) < 3 || headers[0] == "" || headers[1] == "" || headers[2] == "" {
		return refused(Standard, "The event carries some of the id, timestamp and signature of Svix or Standard Webhooks, not all three.")
	}
	if err := fresh(Standard, headers[1], r.Now); err != nil {
		return err
	}
	key, ok := standardKey(secret)
	if !ok {
		return refused(Standard, "The webhook's secret starts with whsec_ but is no base64 key.")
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
	return refused(Standard, "The signature does not match the webhook's secret.")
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

// The generic signature with a timestamp: its timestamp within the window, and the hex HMAC of the timestamp, a full stop and the body
func genericCheck(r Request, secret string) error {
	stamp := r.Header.Get(TimestampHeader)
	if strings.TrimSpace(stamp) == "" {
		return refused(Generic, "The event carries "+SignatureV2Header+" with no "+TimestampHeader+", so it is refused rather than checked "+
			"as a signature of the body alone.")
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

// What a sender of the generic scheme with a timestamp does, line by line
func genericLines(address string) []string {
	return []string{
		"POST the event to " + address + ", its body sent exactly as it was signed.",
		TimestampHeader + ": the time of sending in whole seconds since 1970-01-01 UTC, such as 1767225600.",
		SignatureV2Header + ": the lower case hex of HMAC-SHA256 keyed with the webhook's secret over the timestamp, a full stop and the " +
			"body: hex(hmac_sha256(secret, timestamp + \".\" + body)).",
		"The event is refused when the timestamp is more than 5 minutes from the listener's clock, or the signature matches neither the " +
			"secret nor, while a rotation overlaps, the one before it. Several signatures may go in the one header, split by commas.",
		"From a shell: ts=$(date +%s); sig=$(printf '%s.%s' \"$ts\" \"$body\" | openssl dgst -sha256 -hmac \"$secret\" -r | cut -d' ' -f1); " +
			"curl -X POST -H \"" + TimestampHeader + ": $ts\" -H \"" + SignatureV2Header + ": $sig\" -H 'Content-Type: application/json' " +
			"--data-binary \"$body\" " + address,
	}
}

// What a sender of the generic scheme of the body alone does, line by line
func genericV1Lines(address string) []string {
	return []string{
		"POST the event to " + address + ", its body sent exactly as it was signed.",
		SignatureV1Header + ": the lower case hex of HMAC-SHA256 keyed with the webhook's secret over the body alone: hex(hmac_sha256(secret, " +
			"body)).",
		"It proves who sent the event, not when, so whoever saw one can send it again. Where the sender can add a timestamp, sign with " +
			SignatureV2Header + " instead.",
		"From a shell: sig=$(printf '%s' \"$body\" | openssl dgst -sha256 -hmac \"$secret\" -r | cut -d' ' -f1); curl -X POST -H \"" +
			SignatureV1Header + ": $sig\" -H 'Content-Type: application/json' --data-binary \"$body\" " + address,
	}
}
