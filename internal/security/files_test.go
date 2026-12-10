package security

import (
	"strings"
	"testing"
)

// Verify that Shown preserves scheme, host, and path while stripping userinfo, queries, fragments, and long path tokens
// (except DevTools target IDs).
func TestShownMasksTheKeys(t *testing.T) {
	const token = "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8s9t0"
	const target = "0a1b2c3d-4e5f-4789-abcd-ef0123456789"
	const page = "8F1A2B3C4D5E6F708192A3B4C5D6E7F8"
	for address, want := range map[string]string{
		"http://user-a:pass-secret-a@cloud.example:9222/" + token + "/devtools/browser/" + target + "?apiKey=key-secret-a#part": "http://cloud." +
			"example:9222/***/devtools/browser/" + target,
		" ws://cloud.example/devtools/browser/" + token + " ":                   "ws://cloud.example/devtools/browser/***",
		"ws://cloud.example/devtools/page/" + page:                              "ws://cloud.example/devtools/page/" + page,
		"http://cloud.example/session/" + page + "?token=key-secret-a":          "http://cloud.example/session/***",
		"http://cloud.example/" + strings.Repeat("a", 31):                       "http://cloud.example/" + strings.Repeat("a", 31),
		"http://10.0.0.5:8080/v1/models":                                        "http://10.0.0.5:8080/v1/models",
		"http://chrome-1234567890.us-east-1.cdp.example.com/json/version":       "http://chrome-1234567890.us-east-1.cdp.example.com/json/version",
		"http://user-a:pass-secret-a@[::1/" + token + "?apiKey=key-secret-a":    "http://[::1/***",
		"user-a:pass-secret-a@cloud.example/" + token + "#key-secret-a":         "cloud.example/***",
		"${ICEBATH_TEST_URL}/v1?key=${ICEBATH_TEST_KEY}":                        "${ICEBATH_TEST_URL}/v1",
		"http://user-a:pass-secret-a@cloud.example/v1?apiKey=key-secret-a#part": "http://cloud.example/v1",
	} {
		got := Shown(address)
		if got != want {
			t.Errorf("Shown(%q) = %q, want %q", address, got, want)
		}
		for _, secret := range []string{"pass-secret-a", "key-secret-a", token} {
			if strings.Contains(got, secret) {
				t.Errorf("Shown(%q) shows %s", address, secret)
			}
		}
	}
}

// Verify that Shown preserves ${NAME} references verbatim in any URL position while redacting surrounding secrets,
// userinfo, queries, and fragments.
func TestShownKeepsReferencesAsWritten(t *testing.T) {
	const token = "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8s9t0"
	const target = "0a1b2c3d-4e5f-4789-abcd-ef0123456789"
	for address, want := range map[string]string{
		"http://h.example.test:9222/devtools/browser/${ICEBATH_BROWSERBASE_CONNECT_TOKEN}?k=v": "http://h.example.test:9222/devtools/browser/" +
			"${ICEBATH_BROWSERBASE_CONNECT_TOKEN}",
		"wss://h.example.test/${env:ICEBATH_TEST_SESSION_TOKEN_FOR_THE_BROWSER}/devtools": "wss://h.example.test/" +
			"${env:ICEBATH_TEST_SESSION_TOKEN_FOR_THE_BROWSER}/devtools",
		"http://h.example.test/v1/${ICEBATH_TEST_PROJECT}-models":         "http://h.example.test/v1/${ICEBATH_TEST_PROJECT}-models",
		"http://h.example.test/v1/${ICEBATH_TEST_PROJECT}" + token:        "http://h.example.test/v1/${ICEBATH_TEST_PROJECT}***",
		"http://${ICEBATH_TEST_HOST}:9222/devtools/browser/" + target:     "http://${ICEBATH_TEST_HOST}:9222/devtools/browser/" + target,
		"ws://h.example.test:${ICEBATH_TEST_PORT}/devtools/page/" + token: "ws://h.example.test:${ICEBATH_TEST_PORT}/devtools/page/***",
		"${ICEBATH_TEST_BROWSER_ADDRESS}/devtools/browser/${ICEBATH_BROWSERBASE_CONNECT_TOKEN}?apiKey=key-secret-a": "${ICEBATH_TEST_BROWSER_" +
			"ADDRESS}/devtools/browser/${ICEBATH_BROWSERBASE_CONNECT_TOKEN}",
		"ws://h.example.test/devtools/${ICEBATH_TEST_KIND}/" + target: "ws://h.example.test/devtools/${ICEBATH_TEST_KIND}/" + target,
		"http://${ICEBATH_TEST_USER}:${ICEBATH_TEST_PASSWORD}@h.example.test/v1?key=${ICEBATH_TEST_KEY}#${ICEBATH_TEST_PART}": "http://h." +
			"example.test/v1",
		"http://user-a:pass-secret-a@h.example.test/${ICEBATH_TEST_PROJECT}/" + token + "?apiKey=key-secret-a": "http://h.example.test/" +
			"${ICEBATH_TEST_PROJECT}/***",
		"http://h.example.test/files/${vault:secret/data/browser?field=token#v2}/" + token: "http://h.example.test/files/" +
			"${vault:secret/data/browser?field=token#v2}/***",
		"http://zq0zq.example.test/${ICEBATH_TEST_PROJECT}":   "http://zq0zq.example.test/${ICEBATH_TEST_PROJECT}",
		"ZQ0ZQ://h.example.test/${ICEBATH_TEST_PROJECT}":      "zq0zq://h.example.test/${ICEBATH_TEST_PROJECT}",
		"http://h.example.test/${}" + strings.Repeat("a", 30): "http://h.example.test/***",
	} {
		got := Shown(address)
		if got != want {
			t.Errorf("Shown(%q) = %q, want %q", address, got, want)
		}
		if strings.Contains(got, "%7B") || strings.Contains(got, "%7D") {
			t.Errorf("Shown(%q) escaped reference braces: %q", address, got)
		}
		for _, secret := range []string{"pass-secret-a", "key-secret-a", token} {
			if strings.Contains(got, secret) {
				t.Errorf("Shown(%q) shows %s", address, secret)
			}
		}
	}
}
