package hooksig

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestEverySignatureSchemeTakesWhatItsSenderSignsAndNothingElse verifies signature verification, scheme enforcement,
// secret rotation, signing helpers, and custom sender instructions across all supported schemes.
func TestEverySignatureSchemeTakesWhatItsSenderSignsAndNothingElse(t *testing.T) {
	now := time.Unix(1_767_225_600, 0)
	stamp := func(offset int64) string { return strconv.FormatInt(now.Unix()+offset, 10) }
	hexOf := func(secret string, data []byte) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(data)
		return hex.EncodeToString(mac.Sum(nil))
	}
	svix := func(body []byte, secret, id, at string) string {
		key := []byte(secret)
		if encoded, ok := strings.CutPrefix(secret, "whsec_"); ok {
			key, _ = base64.StdEncoding.DecodeString(encoded)
		}
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(id + "." + at + "."))
		mac.Write(body)
		return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	request := func(headers map[string]string, body string) Request {
		h := http.Header{}
		for name, value := range headers {
			h.Set(name, value)
		}
		return Request{Header: h, Body: []byte(body), Now: now}
	}
	check := func(name string, r Request, scheme string, secrets Secrets, want bool) Verdict {
		t.Helper()
		verdict, err := Verify(r, scheme, secrets)
		if (err == nil) != want {
			t.Fatalf("%s: verified=%v, want %v (%v)", name, err == nil, want, err)
		}
		var refusal *Refusal
		if err != nil && (!errors.As(err, &refusal) || !strings.HasSuffix(refusal.Reason, ".")) {
			t.Fatalf("%s: refusal missing trailing period: %v", name, err)
		}
		return verdict
	}
	one := func(secret string) Secrets { return Secrets{Current: secret} }

	// Missing signatures, non-ASCII signatures, Linear, and non-ASCII GitLab tokens.
	check("no signature", request(nil, "{}"), Auto, one("my-secret"), false)
	for _, header := range []string{"X-Hub-Signature-256", "X-Gitlab-Token", SignatureV1Header, "linear-signature"} {
		check("non-ASCII "+header, request(map[string]string{header: "ské-not-a-valid-signature"}, `{"action": "opened"}`), Auto,
			one("webhook-secret-42"), false)
	}
	linear := `{"type": "Issue", "data": {"id": "abc"}}`
	check("Linear", request(map[string]string{"linear-signature": hexOf("linear-webhook-key", []byte(linear))}, linear), Auto,
		one("linear-webhook-key"), true)
	check("Linear wrong key", request(map[string]string{"linear-signature": hexOf("attacker-controlled-key", []byte(`{"type": "Issue"}`))},
		`{"type": "Issue"}`), Auto, one("real-secret"), false)
	check("Svix non-ASCII", request(map[string]string{"svix-id": "msg_2xabc", "svix-timestamp": stamp(0),
		"svix-signature": "v1,ské-not-a-valid-base64-sig"}, `{"x":1}`), Auto, one("shh-secret"), false)
	check("GitLab non-ASCII token", request(map[string]string{"X-Gitlab-Token": "gl-tökén-välue"}, "{}"), Auto, one("gl-tökén-välue"), true)

	// Generic V2 (timestamped) and V1 (body-only) verification.
	push := []byte(`{"event": "push"}`)
	v2 := hexOf("generic-secret", append([]byte(stamp(0)+"."), push...))
	check("V2 mismatched timestamp", request(map[string]string{SignatureV2Header: v2, TimestampHeader: stamp(1)}, string(push)), Auto,
		one("generic-secret"), false)
	check("V2 missing timestamp with V1 present", request(map[string]string{SignatureV2Header: v2,
		SignatureV1Header: hexOf("generic-secret", push)}, string(push)), Auto, one("generic-secret"), false)
	if verdict := check("V2", request(map[string]string{SignatureV2Header: v2, TimestampHeader: stamp(0)}, string(push)), Auto,
		one("generic-secret"), true); verdict.Scheme != Generic || verdict.Replayable {
		t.Fatalf("V2 verdict = %+v", verdict)
	}
	check("V2 uppercase hex", request(map[string]string{SignatureV2Header: strings.ToUpper(v2), TimestampHeader: stamp(0)}, string(push)), Auto,
		one("generic-secret"), true)
	stale := hexOf("generic-secret", append([]byte(stamp(-301)+"."), push...))
	check("V2 six minutes old", request(map[string]string{SignatureV2Header: stale, TimestampHeader: stamp(-301)}, string(push)), Auto,
		one("generic-secret"), false)
	check("V2 five minutes old", request(map[string]string{SignatureV2Header: hexOf("generic-secret", append([]byte(stamp(-300)+"."), push...)),
		TimestampHeader: stamp(-300)}, string(push)), Auto, one("generic-secret"), true)
	check("V2 non-numeric timestamp", request(map[string]string{SignatureV2Header: v2, TimestampHeader: "soon"}, string(push)), Auto,
		one("generic-secret"), false)
	if verdict := check("V1", request(map[string]string{SignatureV1Header: hexOf("generic-secret", push)}, string(push)), Auto,
		one("generic-secret"), true); verdict.Scheme != GenericV1 || !verdict.Replayable {
		t.Fatalf("V1 verdict = %+v", verdict)
	}
	check("V1 wrong body", request(map[string]string{SignatureV1Header: hexOf("generic-secret", push)}, `{"event": "pull"}`), Auto,
		one("generic-secret"), false)

	// Svix with raw secret and Standard Webhooks test matrix.
	mail := `{"event_type":"message.received"}`
	check("Svix raw secret", request(map[string]string{"svix-id": "msg_123", "svix-timestamp": stamp(0),
		"svix-signature": svix([]byte(mail), "raw-agentmail-secret", "msg_123", stamp(0))}, mail), Auto, one("raw-agentmail-secret"), true)
	for i, c := range []struct {
		secret, signWith, body, received string
		stale, want                      bool
	}{
		{"whsec_" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")), "", `{"a":1}`, `{"a":1}`, false, true},
		{"raw-signing-secret", "", `{"a":1}`, `{"a":1}`, false, true},
		{"real-secret", "attacker-secret", `{"a":1}`, `{"a":1}`, false, false},
		{"real-secret", "", `{"a":1}`, `{"a":2}`, false, false},
		{"real-secret", "", `{"a":1}`, `{"a":1}`, true, false},
		{"whsec_", "", `{"a":1}`, `{"a":1}`, false, false},
		{"whsec_ICAg", "", `{"a":1}`, `{"a":1}`, false, false},
		{"whsec_AA==", "", `{"a":1}`, `{"a":1}`, false, false},
	} {
		at := stamp(0)
		if c.stale {
			at = stamp(-600)
		}
		signWith := c.signWith
		if signWith == "" {
			signWith = c.secret
		}
		check("Standard Webhooks "+strconv.Itoa(i), request(map[string]string{"webhook-id": "msg_std", "webhook-timestamp": at,
			"webhook-signature": svix([]byte(c.body), signWith, "msg_std", at)}, c.received), Auto, one(c.secret), c.want)
	}
	check("GitLab with unsigned Standard Webhooks metadata", request(map[string]string{"X-Gitlab-Token": "legacy-token", "webhook-id": "gl_1",
		"webhook-timestamp": stamp(0)}, "{}"), Auto, one("legacy-token"), true)
	check("Standard Webhooks incomplete headers", request(map[string]string{"webhook-id": "gl_2", "webhook-timestamp": stamp(0),
		"webhook-signature": "v1,AAAA"}, "{}"), Auto, one("legacy-token"), false)

	// Explicit scheme enforcement, missing secrets, and unknown scheme rejection.
	github := request(map[string]string{"X-Hub-Signature-256": "sha256=" + hexOf("s", push)}, string(push))
	check("GitHub explicit", github, GitHub, one("s"), true)
	check("GitHub rejected under Generic", github, Generic, one("s"), false)
	check("unsigned rejected under GitHub", request(nil, string(push)), GitHub, one("s"), false)
	check("blank secret", github, Auto, one(" "), false)
	check("unknown scheme", github, "carrier-pigeon", one("s"), false)

	// Secret rotation overlap window.
	rotated := Secrets{Current: "new-secret", Previous: "s", PreviousUntil: now.Add(time.Hour)}
	if verdict := check("previous secret within overlap", github, Auto, rotated, true); !verdict.Previous || verdict.Scheme != GitHub {
		t.Fatalf("previous secret verdict = %+v", verdict)
	}
	check("previous secret after overlap", github, Auto, Secrets{Current: "new-secret", Previous: "s", PreviousUntil: now}, false)
	both := hexOf("new-secret", append([]byte(stamp(0)+"."), push...)) + "," + hexOf("s", append([]byte(stamp(0)+"."), push...))
	if verdict := check("both signatures in header", request(map[string]string{SignatureV2Header: both, TimestampHeader: stamp(0)},
		string(push)), Generic, rotated, true); verdict.Previous {
		t.Fatalf("current signature matched as previous: %+v", verdict)
	}

	// Sign helper round-trips across all schemes.
	for _, name := range Names() {
		h := http.Header{}
		if !Sign(name, h, push, "whsec_"+base64.StdEncoding.EncodeToString([]byte("a key of sixteen")), now) {
			t.Fatalf("Sign(%q) returned false", name)
		}
		r := Request{Header: h, Body: push, Now: now}
		check("signed as "+name, r, name, one("whsec_"+base64.StdEncoding.EncodeToString([]byte("a key of sixteen"))), true)
	}
	if Sign("carrier-pigeon", http.Header{}, push, "s", now) {
		t.Fatal("Sign() succeeded for unknown scheme")
	}

	// Sender instructions include required headers, formula, window, URL, and example command.
	generic, _ := Named(Generic)
	lines := strings.Join(generic.Sender("https://hooks.example.com/p/default/webhooks/build"), "\n")
	for _, want := range []string{TimestampHeader, SignatureV2Header, "hmac_sha256(secret, timestamp + \".\" + body)", "5 minutes",
		"https://hooks.example.com/p/default/webhooks/build", "openssl dgst -sha256 -hmac"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("Sender() output missing %q:\n%s", want, lines)
		}
	}
	if auto, _ := Named(""); auto.Name != Auto || auto.Sender("x") != nil {
		t.Fatalf("Named(\"\") = %+v, want Auto with nil Sender", auto)
	}
}
