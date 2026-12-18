package vault

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var otpHashes = sync.OnceValue(func() map[string]func() hash.Hash {
	return map[string]func() hash.Hash{"SHA1": sha1.New, "SHA256": sha256.New, "SHA512": sha512.New}
})

var (
	otpStrip   = lazyRegexp(`[\s-]`)
	otpBadSeed = lazyRegexp(`[^A-Z2-7]`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// NormalizeOTP parses a base32 secret or otpauth://totp URI into a canonical seed string (appending digits, period, and hash if non-default).
func NormalizeOTP(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	digits, period, algo := 6, 30, "SHA1"
	if strings.HasPrefix(strings.ToLower(value), "otpauth://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return "", &Error{"Enter a valid base32 setup key or an otpauth://totp URI."}
		}
		if strings.ToLower(parsed.Host) != "totp" {
			return "", &Error{"Only otpauth://totp URIs are supported (counter-based otpauth://hotp URIs are not)."}
		}
		query := map[string]string{}
		for _, pair := range strings.Split(parsed.RawQuery, "&") {
			name, raw, _ := strings.Cut(pair, "=")
			name, _ = url.QueryUnescape(name)
			raw, _ = url.QueryUnescape(raw)
			if raw == "" {
				continue
			}
			if _, seen := query[strings.ToLower(name)]; !seen {
				query[strings.ToLower(name)] = raw
			}
		}
		value = query["secret"]
		whole := func(key string, def int) (int, bool) {
			raw, ok := query[key]
			if !ok {
				return def, true
			}
			n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			return int(n), err == nil
		}
		var okDigits, okPeriod bool
		if digits, okDigits = whole("digits", digits); okDigits {
			period, okPeriod = whole("period", period)
		}
		if !okDigits || !okPeriod {
			return "", &Error{"The digits and period parameters in the otpauth:// URI must be integers."}
		}
		if a, ok := query["algorithm"]; ok {
			algo = a
		}
		algo = strings.ReplaceAll(strings.ToUpper(algo), "-", "")
		if _, known := otpHashes()[algo]; digits < 6 || digits > 8 || period <= 0 || !known {
			return "", &Error{"Unsupported otpauth:// parameters: digits must be 6-8, period > 0, and algorithm SHA1, SHA256, or SHA512."}
		}
	}
	seed := strings.TrimRight(strings.ToUpper(otpStrip().ReplaceAllString(value, "")), "=")
	if seed == "" || otpBadSeed().MatchString(seed) {
		return "", &Error{"Enter a valid base32 setup key or an otpauth://totp URI."}
	}
	if digits == 6 && period == 30 && algo == "SHA1" {
		return seed, nil
	}
	return fmt.Sprintf("%s|%d|%d|%s", seed, digits, period, algo), nil
}

// totp computes an RFC 6238 TOTP code for seed at timestamp at.
func totp(seed string, at time.Time) (string, error) {
	digits, period, newHash := 6, 30, sha1.New
	if strings.Contains(seed, "|") {
		parts := strings.SplitN(seed, "|", 4)
		if len(parts) != 4 {
			return "", fmt.Errorf("Corrupted authenticator key: expected 4 parts, got %d.", len(parts))
		}
		d, errD := strconv.Atoi(strings.TrimSpace(parts[1]))
		p, errP := strconv.Atoi(strings.TrimSpace(parts[2]))
		if errD != nil || errP != nil || p <= 0 {
			return "", fmt.Errorf("Corrupted authenticator key: invalid digits or period.")
		}
		seed, digits, period = parts[0], d, p
		if h, ok := otpHashes()[strings.ToUpper(parts[3])]; ok {
			newHash = h
		}
	}
	key, err := base32.StdEncoding.DecodeString(strings.ToUpper(seed) + strings.Repeat("=", (8-len(seed)%8)%8))
	if err != nil {
		return "", fmt.Errorf("Corrupted authenticator key: %v.", err)
	}
	counter := uint64(int64(math.Floor(float64(at.UnixNano()) / 1e9 / float64(period))))
	mac := hmac.New(newHash, key)
	mac.Write(binary.BigEndian.AppendUint64(nil, counter))
	digest := mac.Sum(nil)
	offset := digest[len(digest)-1] & 0x0f
	code := binary.BigEndian.Uint32(digest[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", digits, code%uint32(math.Pow10(digits))), nil
}

// NormalizeOrigin normalizes a URL to scheme://host[:port], omitting default ports.
func NormalizeOrigin(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", &Error{"Site address is required, such as https://github.com."}
	}
	if !strings.Contains(value, "://") {
		return "", &Error{fmt.Sprintf("%q needs to start with https:// or http://, such as https://github.com.", value)}
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", &Error{fmt.Sprintf("Invalid site address %q (expected e.g. https://github.com).", value)}
	}
	scheme, host := strings.ToLower(parsed.Scheme), strings.ToLower(parsed.Hostname())
	if scheme == "" || host == "" {
		return "", &Error{fmt.Sprintf("Invalid site address %q (expected e.g. https://github.com).", value)}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := parsed.Port()
	if port == "" {
		return scheme + "://" + host, nil
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return "", &Error{fmt.Sprintf("Invalid port in %q (must be 0-65535).", value)}
	}
	if (scheme == "http" && n == 80) || (scheme == "https" && n == 443) {
		return scheme + "://" + host, nil
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, n), nil
}

var passwordEcho = lazyRegexp(`(password['"]?\s*[:=]\s*)\S+`)

// Scrub redacts secret values (3+ runes) and password assignments from text.
func Scrub(text string, secret map[string]string) string {
	for _, value := range secret {
		if len([]rune(value)) >= 3 {
			text = strings.ReplaceAll(text, value, "[REDACTED]")
		}
	}
	return passwordEcho().ReplaceAllString(text, "${1}[REDACTED]")
}
