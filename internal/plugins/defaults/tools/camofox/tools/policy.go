package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	camofoxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const maxStored = 2_000_000

func policyErr(message string, extra ...any) map[string]any {
	out := map[string]any{"success": false, "error": message}
	for i := 0; i+1 < len(extra); i += 2 {
		out[extra[i].(string)] = extra[i+1]
	}
	return out
}

// redactText masks secrets in browser output regardless of global redaction settings.
func (s *scope) redactText(value string) string {
	return redact.Text(s.cfg.Profile(), value, redact.Mode{Force: true})
}

func (s *scope) redactAny(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		return s.redactText(t)
	}
	return s.redactText(text(v))
}

// redactOutput recursively masks secrets in nested browser response values up to redact.WalkDepth.
func (s *scope) redactOutput(value any, depth int) any {
	if depth >= redact.WalkDepth {
		return redact.WalkMarker
	}
	switch t := value.(type) {
	case string:
		return s.redactText(t)
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = s.redactOutput(item, depth+1)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			out[s.redactText(k)] = s.redactOutput(v, depth+1)
		}
		return out
	}
	return value
}

// redactTyped replaces occurrences of typed secrets with their masked form.
func (s *scope) redactTyped(value any, typed string) any {
	if typed == "" {
		return value
	}
	masked := s.redactText(typed)
	if masked == typed {
		return value
	}
	return replaceTyped(value, typed, masked)
}

// shownType masks sensitive text arguments in browser_type calls before display.
func shownType(cfg *config.Config, args map[string]any) map[string]any {
	typed, ok := args["text"].(string)
	if !ok {
		return args
	}
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	shown := maps.Clone(args)
	shown["text"] = redact.Text(profile, typed, redact.Mode{Force: true})
	return shown
}

func replaceTyped(value any, needle, masked string) any {
	switch t := value.(type) {
	case string:
		return strings.ReplaceAll(t, needle, masked)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			out[k] = replaceTyped(v, needle, masked)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = replaceTyped(item, needle, masked)
		}
		return out
	}
	return value
}

// secretURL blocks URLs containing API keys or tokens before or after percent-decoding.
func (s *scope) secretURL(raw string) map[string]any {
	if web.CarriesSecret(s.cfg, raw) {
		return policyErr("Blocked: URL contains what appears to be an API key or token. Secrets must not be sent in URLs.")
	}
	return nil
}

var camofoxPrivateSuffixes = []string{".localhost", ".local", ".lan", ".internal"}

// navigationPolicy normalizes raw and blocks URLs with non-HTTP(S) schemes, secrets, cloud metadata endpoints, private addresses, or policy-denied hosts.
func (s *scope) navigationPolicy(raw string) (string, map[string]any) {
	if refused := s.secretURL(raw); refused != nil {
		return raw, refused
	}
	raw = web.NormalizeURL(raw)
	if refused := s.secretURL(raw); refused != nil {
		return raw, refused
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "about:blank" || strings.HasPrefix(trimmed, "about:blank#") {
		return trimmed, nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" {
		return raw, policyErr("Blocked: URL must use http:// or https://")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return raw, policyErr(fmt.Sprintf("Blocked: unsupported URL scheme %q (only http:// and https:// are allowed)", scheme))
	}
	if parsed.Host == "" {
		return raw, policyErr("Blocked: URL is missing a host")
	}
	if web.AlwaysBlocked(raw) {
		return raw, policyErr("Blocked: URL targets a cloud metadata endpoint")
	}
	if !s.cfg.GetBool(browserconfig.PrivateURLs) {
		hostname := strings.TrimRight(strings.ToLower(parsed.Hostname()), ".")
		rewrittenLoopback := s.flag(camofoxconfig.RewriteLoopbackEnv, camofoxconfig.RewriteLoopback) && loopbackHost(hostname)
		if !rewrittenLoopback {
			if hostname == "localhost" || slices.ContainsFunc(camofoxPrivateSuffixes, func(suffix string) bool { return strings.HasSuffix(hostname, suffix) }) ||
				!web.SafeRemote(s.cfg, raw, false) {
				return raw, policyErr("Blocked: URL targets a private or internal address")
			}
		}
	}
	if blocked := web.Blocked(s.cfg, raw); blocked != nil {
		return raw, policyErr(blocked.Message, "blocked_by_policy", map[string]any{"host": blocked.Host, "rule": blocked.Rule, "source": blocked.Source})
	}
	return raw, nil
}

type risky struct {
	re     *regexp2.Regexp
	reason string
}

func compile(pattern string) *regexp2.Regexp { return regexp2.MustCompile(pattern, regexp2.RE2) }

var riskyPatterns = []risky{
	{compile(`(?i)\bdocument\s*\.\s*cookie\b`), "document.cookie"},
	{compile(`(?i)\b(?:localStorage|sessionStorage)\b`), "web storage"},
	{compile(`(?i)\bindexedDB\b`), "IndexedDB"},
	{compile(`(?i)\bcaches\s*\.\s*(?:open|match|keys)\b`), "Cache Storage"},
	{compile(`(?i)\bnavigator\s*\.\s*(?:clipboard|credentials|serviceWorker)\b`), "navigator sensitive API"},
	{compile(`(?i)\b(?:fetch|XMLHttpRequest|WebSocket|EventSource)\s*\(`), "network request"},
	{compile(`(?i)\bnavigator\s*\.\s*sendBeacon\s*\(`), "network beacon"},
	{compile(`(?is)\bdocument\s*\.\s*forms\b.*\bvalue\b`), "form value extraction"},
	{compile(`(?is)\bquerySelector(?:All)?\s*\([^)]*(?:input|textarea|password)[^)]*\).*\bvalue\b`), "form value extraction"},
}

var stringLiteral = compile("(?s)'(?:\\\\.|[^'\\\\])*'|\"(?:\\\\.|[^\"\\\\])*\"|`(?:\\\\.|[^`\\\\])*`")

type sensitive struct {
	token  string
	word   *regexp2.Regexp
	reason string
}

func token(t, reason string) sensitive { return sensitive{t, compile(`(?i)\b` + t + `\b`), reason} }

var sensitiveTokens = []sensitive{
	token("cookie", "document.cookie"), token("localStorage", "web storage"), token("sessionStorage", "web storage"), token("indexedDB", "IndexedDB"),
	token("caches", "Cache Storage"), token("clipboard", "navigator sensitive API"), token("credentials", "navigator sensitive API"),
	token("serviceWorker", "navigator sensitive API"), token("fetch", "network request"), token("XMLHttpRequest", "network request"),
	token("WebSocket", "network request"), token("EventSource", "network request"), token("sendBeacon", "network beacon"),
}

// literalBody returns the unquoted and unescaped contents of a JS string literal.
func literalBody(literal string) string {
	r := []rune(literal)
	if len(r) < 2 {
		return literal
	}
	body := string(r[1 : len(r)-1])
	if decoded, ok := unescapeJS(body); ok {
		return decoded
	}
	return body
}

// unescapeJS decodes JS string escapes, returning false on malformed hex or unicode escapes.
func unescapeJS(body string) (string, bool) {
	if !strings.Contains(body, `\`) {
		return body, true
	}
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			b.WriteByte(body[i])
			continue
		}
		if i++; i == len(body) {
			return "", false
		}
		switch c := body[i]; c {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case '\n':
		case '\r':
			if i+1 < len(body) && body[i+1] == '\n' {
				i++
			}
		case 'x':
			if i+2 >= len(body) {
				return "", false
			}
			v, err := strconv.ParseUint(body[i+1:i+3], 16, 8)
			if err != nil {
				return "", false
			}
			b.WriteRune(rune(v))
			i += 2
		case 'u':
			r, n, ok := unicodeEscape(body[i+1:])
			if !ok {
				return "", false
			}
			b.WriteRune(r)
			i += n
		default:
			if c >= '0' && c <= '7' {
				v, n := int(c-'0'), 1
				for n < 3 && i+n < len(body) && body[i+n] >= '0' && body[i+n] <= '7' && v*8+int(body[i+n]-'0') <= 0o377 {
					v, n = v*8+int(body[i+n]-'0'), n+1
				}
				b.WriteRune(rune(v))
				i += n - 1
				continue
			}
			r, size := utf8.DecodeRuneInString(body[i:])
			if r != 0x2028 && r != 0x2029 {
				b.WriteString(body[i : i+size])
			}
			i += size - 1
		}
	}
	return b.String(), true
}

// unicodeEscape decodes a \uXXXX or \u{...} escape sequence including surrogate pairs.
func unicodeEscape(s string) (rune, int, bool) {
	if strings.HasPrefix(s, "{") {
		end := strings.IndexByte(s, '}')
		if end < 2 || end > 7 {
			return 0, 0, false
		}
		v, err := strconv.ParseUint(s[1:end], 16, 32)
		if err != nil || v > utf8.MaxRune {
			return 0, 0, false
		}
		return rune(v), end + 1, true
	}
	if len(s) < 4 {
		return 0, 0, false
	}
	v, err := strconv.ParseUint(s[:4], 16, 16)
	if err != nil {
		return 0, 0, false
	}
	r := rune(v)
	if r >= 0xd800 && r < 0xdc00 && len(s) >= 10 && s[4] == '\\' && s[5] == 'u' {
		if low, err := strconv.ParseUint(s[6:10], 16, 16); err == nil && low >= 0xdc00 && low < 0xe000 {
			return utf16.DecodeRune(r, rune(low)), 10, true
		}
	}
	return r, 4, true
}

func searches(re *regexp2.Regexp, subject string) bool {
	ok, err := re.MatchString(subject)
	return err == nil && ok
}

// riskyReason returns the reason a JS expression is restricted, or "" if allowed.
func riskyReason(expression string) string {
	if expression == "" {
		return ""
	}
	for _, p := range riskyPatterns {
		if searches(p.re, expression) {
			return p.reason
		}
	}
	var literals strings.Builder
	m, _ := stringLiteral.FindStringMatch(expression)
	for m != nil {
		literals.WriteString(literalBody(m.String()))
		m, _ = stringLiteral.FindNextMatch(m)
	}
	lowered := strings.ToLower(literals.String())
	for _, t := range sensitiveTokens {
		if searches(t.word, expression) || strings.Contains(lowered, strings.ToLower(t.token)) {
			return t.reason
		}
	}
	return ""
}

// evalPolicy checks whether expression is blocked by browser.restrict_evaluate.
func (s *scope) evalPolicy(expression string) string {
	if !s.cfg.GetBool(browserconfig.RestrictEvaluate) || s.cfg.GetBool(browserconfig.AllowUnsafeEvaluate) {
		return ""
	}
	reason := riskyReason(expression)
	if reason == "" {
		return ""
	}
	return "Blocked: browser_console(expression=...) tried to use sensitive browser JavaScript primitive (" + reason + ") while " +
		"Restrict is on in /browser. Use browser_snapshot/browser_get_images/browser_console without expression for normal inspection, or " +
		"ask the user to turn off Restrict under Advanced in /browser to allow programmatic evaluation."
}

// threshold returns the configured snapshot truncation threshold.
func (s *scope) threshold() int64 {
	return int64(s.cfg.GetInt(browserconfig.SnapshotThreshold))
}

// storeSnapshot redacts and writes the full snapshot to the web cache, returning the agent-visible path or "".
func (s *scope) storeSnapshot(snapshot string) string {
	path, err := func() (string, error) {
		content := s.redactText(snapshot)
		if n := utf8.RuneCountInString(content); n > maxStored {
			content = strs.Head(content, maxStored) + fmt.Sprintf("\n\n[... stored copy truncated at %s chars, %s total ...]", strs.Thousands(maxStored), strs.Thousands(n))
		}
		dir := filepath.Join(s.cfg.ProfileDir(s.cfg.Profile()), "cache", "web")
		if st, err := os.Lstat(dir); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing to write through a symlinked %s", dir)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		digest := sha256.Sum256([]byte(content))
		path := filepath.Join(dir, "browser-snapshot-"+hex.EncodeToString(digest[:])[:10]+".txt")
		if runtime.GOOS == "windows" {
			content = strings.ReplaceAll(content, "\n", "\r\n")
		}
		// Atomic rename avoids following a pre-existing symlink at the target path.
		if err := fsx.Write(path, []byte(content), 0o644); err != nil {
			return "", err
		}
		if s.env != nil && s.env.Visible != nil {
			return s.env.Visible(path), nil
		}
		return path, nil
	}()
	if err != nil {
		log.Debug().Msgf("Failed to store full browser snapshot: %v", err)
		return ""
	}
	return path
}

// truncate trims snapshot to limit at a line boundary and appends a notice pointing to the saved full file.
func (s *scope) truncate(snapshot string, limit int64) string {
	if int64(utf8.RuneCountInString(snapshot)) <= limit {
		return snapshot
	}
	stored := s.storeSnapshot(snapshot)
	lines := strings.Split(snapshot, "\n")
	var kept []string
	var chars int64
	half := limit / 2
	reserve := min(110+int64(utf8.RuneCountInString(stored)), half)
	for _, line := range lines {
		n := int64(utf8.RuneCountInString(line))
		if chars+n+1 > limit-reserve {
			break
		}
		kept = append(kept, line)
		chars += n + 1
	}
	if remaining := len(lines) - len(kept); remaining > 0 {
		if stored != "" {
			kept = append(kept, fmt.Sprintf("\n[... %d more lines truncated. Full snapshot: read_file path=\"%s\" offset=%d limit=200]", remaining, stored,
				len(kept)+1))
		} else {
			kept = append(kept, fmt.Sprintf("\n[... %d more lines truncated, use browser_snapshot for full content]", remaining))
		}
	}
	return strings.Join(kept, "\n")
}

// cutNote matches the truncation footer appended by truncate.
var cutNote = regexp.MustCompile(`\n?\n\[\.\.\. (\d+) more lines truncated(?:\. Full snapshot: read_file path="([^"]*)" offset=\d+ ` +
	`limit=200|, use browser_snapshot for full content)\]$`)

// Cut strips a truncation footer from snapshot, returning the body, omitted line count, and saved file path.
func Cut(snapshot string) (string, int, string) {
	at := cutNote.FindStringSubmatchIndex(snapshot)
	if at == nil {
		return snapshot, 0, ""
	}
	left, _ := strconv.Atoi(snapshot[at[2]:at[3]])
	stored := ""
	if at[4] >= 0 {
		stored = snapshot[at[4]:at[5]]
	}
	return snapshot[:at[0]], left, stored
}
