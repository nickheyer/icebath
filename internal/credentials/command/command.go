// Package command executes user-configured key commands through the system shell and caches tokens until near expiry.
package command

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/clock"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Refresh cached tokens this long before expiry to avoid sending expiring tokens.
	leeway = time.Minute
	// Maximum execution duration for a key command.
	mintLimit = 15 * time.Second
	// Minimum cache lifetime for short-lived tokens.
	floor = 5 * time.Second
	// Default cache lifetime when the command does not specify an expiry.
	unstated = 15 * time.Minute
	// Wait duration for stdout draining after the main command process exits.
	drain = time.Second
	// Maximum stdout size accepted from a key command.
	most = 1 << 20
)

// contract describes expected key command stdout formatting in error messages.
const contract = "It must print only the token, or JSON with an access_token field."

// mark is the UTF-8 BOM prefix stripped before parsing command output.
const mark = "\xef\xbb\xbf"

// Error reports a key command failure without exposing the command line or stdout/stderr secrets.
type Error struct{ Provider, Text string }

func (e *Error) Error() string { return e.Text }

// fail builds an Error prefixed with the provider name.
func fail(label, rest string) *Error {
	return &Error{Provider: label, Text: "Key command for " + named(label) + " " + rest}
}

// named returns label or a generic fallback when empty.
func named(label string) string {
	return cmp.Or(strings.TrimSpace(label), "this provider")
}

// sentence ensures s ends with terminal punctuation.
func sentence(s string) string {
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}

// Source caches tokens minted by a key command until shortly before expiration.
type Source struct {
	line, label string
	env         func() map[string]string
	refuse      func() string
	// Shortest time a minted token is kept, which New sets to floor
	least time.Duration
	// Serializes mint operations while allowing waiting callers to cancel via context.
	slot chan struct{}
	// Protects cached token and expiration without blocking Forget during a mint.
	mu    sync.Mutex
	token string
	// Monotonic clock.Deadline after which the cached token is considered expired.
	expires time.Duration
}

// New creates a token Source for command line and provider label.
// env provides the execution environment per mint (or process env if nil); refuse blocks execution when returning a non-empty reason.
func New(line, label string, env func() map[string]string, refuse func() string) *Source {
	return &Source{line: strings.TrimSpace(line), label: strings.TrimSpace(label), env: env, refuse: refuse, least: floor,
		slot: make(chan struct{}, 1)}
}

// Token returns a cached valid token or runs the key command under ctx.
func (s *Source) Token(ctx context.Context) (string, error) {
	select {
	case s.slot <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-s.slot }()
	if token, ok := s.kept(); ok {
		return token, nil
	}
	if s.refuse != nil {
		if reason := strings.TrimSpace(s.refuse()); reason != "" {
			return "", fail(s.label, "was not run. "+sentence(reason))
		}
	}
	var env map[string]string
	if s.env != nil {
		env = s.env()
	}
	// Measure lifetime from invocation start so system suspend counts against token validity.
	started := clock.Deadline()
	token, ttl, err := Mint(ctx, s.line, s.label, env)
	if err != nil {
		return "", err
	}
	life := unstated
	if ttl > 0 {
		life = max(ttl-leeway, s.least)
	}
	expires := started + life
	if expires < started {
		expires = math.MaxInt64
	}
	if clock.Deadline() >= expires {
		return "", fail(s.label, "returned a token that expired before finishing. The next request will run it again.")
	}
	s.mu.Lock()
	s.token, s.expires = token, expires
	s.mu.Unlock()
	event := log.Debug().Str("provider", named(s.label))
	if ttl > 0 {
		event = event.Dur("lifetime", ttl)
	}
	event.Msg("Key command generated a new token")
	return token, nil
}

// kept returns the cached token if present and unexpired.
func (s *Source) kept() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, s.token != "" && clock.Deadline() < s.expires
}

// Forget invalidates the cached token so the next Token call re-executes the command.
func (s *Source) Forget() {
	s.mu.Lock()
	s.token, s.expires = "", 0
	s.mu.Unlock()
}

// Identity returns a stable cache identifier for the command independent of token rotation.
func (s *Source) Identity() string { return "cmd:" + s.line }

// Mint runs line once via the system shell and returns the parsed token and lifetime.
func Mint(ctx context.Context, line, label string, env map[string]string) (string, time.Duration, error) {
	return mint(ctx, line, label, env, mintLimit, drain)
}

// mint runs line once, stopping it after limit and waiting up to settle for its output once the shell has exited.
func mint(ctx context.Context, line, label string, env map[string]string, limit, settle time.Duration) (string, time.Duration, error) {
	if strings.TrimSpace(line) == "" {
		return "", 0, fail(label, "is blank and cannot produce a key.")
	}
	bound, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := shell(bound, line)
	if env != nil {
		cmd.Env = proc.Environ(env)
	}
	// Keep stdin nil (null device) so interactive prompts fail immediately, and discard stderr to avoid blocking or leaking secrets.
	out := &output{}
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = out, io.Discard, settle
	if err := execute(cmd); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return "", 0, failure(ctx, bound, cmd, label, limit, err)
	}
	if out.over {
		return "", 0, fail(label, "output exceeded 1 MiB. "+contract)
	}
	return read(strings.TrimPrefix(strings.ToValidUTF8(out.kept.String(), string(unicode.ReplacementChar)), mark), label)
}

// failure maps command execution errors into redacted Error values, naming limit when bound ran out.
func failure(ctx, bound context.Context, cmd *exec.Cmd, label string, limit time.Duration, err error) error {
	exit, exited := errors.AsType[*exec.ExitError](err)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case bound.Err() != nil:
		return fail(label, "timed out after "+strs.Span(limit)+" and was stopped.")
	case exited && proc.ExitCode(exit.ProcessState) < 0:
		return fail(label, fmt.Sprintf("terminated by signal %d. Run it manually to inspect.", -proc.ExitCode(exit.ProcessState)))
	case exited:
		return fail(label, fmt.Sprintf("exited with status %d. Run it manually to inspect or re-authenticate.",
			proc.ExitCode(exit.ProcessState)))
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, exec.ErrNotFound):
		return fail(label, "could not run because shell "+cmd.Path+" was not found.")
	case errors.Is(err, fs.ErrPermission):
		return fail(label, "could not run because shell "+cmd.Path+" is not executable.")
	}
	return fail(label, "could not run because shell "+cmd.Path+" failed to start.")
}

// output buffers stdout up to most bytes and flags overflow.
type output struct {
	kept bytes.Buffer
	over bool
}

func (o *output) Write(p []byte) (int, error) {
	n := len(p)
	if room := most - o.kept.Len(); n > room {
		o.over, p = true, p[:room]
	}
	o.kept.Write(p)
	return n, nil
}

// read extracts a single-line token and optional expiry from JSON or plain-text command output.
func read(printed, label string) (string, time.Duration, error) {
	if trim(printed) == "" {
		return "", 0, fail(label, "produced empty output. "+contract)
	}
	if strings.HasPrefix(strings.TrimLeftFunc(printed, space), "{") {
		if fields, ok := object(printed); ok {
			token := trim(text(fields["access_token"]))
			switch {
			case token == "":
				return "", 0, fail(label, "returned JSON without a token in access_token. "+contract)
			case strings.ContainsAny(token, "\r\n"):
				return "", 0, fail(label, "returned JSON with a multi-line access_token field. "+contract)
			}
			return token, expiry(fields), nil
		}
	}
	token := trim(printed)
	if strings.ContainsAny(token, "\r\n") {
		return "", 0, fail(label, "returned multi-line output. "+contract)
	}
	return token, 0, nil
}

// object parses a single JSON object while preserving numeric literals and Python json constants (NaN, Infinity, -Infinity).
func object(printed string) (map[string]any, bool) {
	decoder := json.NewDecoder(strings.NewReader(lenient(printed)))
	decoder.UseNumber()
	var fields map[string]any
	if decoder.Decode(&fields) != nil {
		return nil, false
	}
	_, err := decoder.Token()
	return fields, errors.Is(err, io.EOF)
}

// constants maps non-standard Python json numeric literals to valid JSON tokens.
var constants = [...][2]string{{"-Infinity", "-1e999"}, {"Infinity", "1e999"}, {"NaN", `"nan"`}}

// lenient rewrites unquoted Python json constants (NaN, Infinity, -Infinity) to valid JSON equivalents.
func lenient(printed string) string {
	var b strings.Builder
	quoted, escaped := false, false
next:
	for i := 0; i < len(printed); i++ {
		c := printed[i]
		switch {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case !quoted:
			for _, w := range constants {
				if strings.HasPrefix(printed[i:], w[0]) {
					b.WriteString(w[1])
					i += len(w[0]) - 1
					continue next
				}
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// expiry extracts token lifetime from expires_in (seconds) or ISO-8601 expiry/expiresOn fields (defaulting naive timestamps to UTC).
func expiry(fields map[string]any) time.Duration {
	if number, ok := fields["expires_in"].(json.Number); ok {
		if seconds, err := number.Float64(); (err == nil || errors.Is(err, strconv.ErrRange)) && seconds > 0 {
			return lifetime(seconds)
		}
	}
	for _, name := range []string{"expiry", "expiresOn"} {
		written, _ := fields[name].(string)
		if at, ok := clock.ISO(written, time.UTC); ok {
			if left := time.Until(at); left > 0 {
				return left
			}
		}
	}
	return 0
}

// lifetime converts positive seconds into a non-zero time.Duration, clamping overflow to math.MaxInt64.
func lifetime(seconds float64) time.Duration {
	if span := seconds * float64(time.Second); span < float64(math.MaxInt64) {
		return max(time.Duration(span), 1)
	}
	return math.MaxInt64
}

// text formats a JSON value matching Python str() semantics, returning "" for falsy values, arrays, or objects.
func text(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case bool:
		if v {
			return "True"
		}
	case json.Number:
		return decimal(v)
	}
	return ""
}

// decimal formats a json.Number matching Python str(int)/str(float) rules, returning "" for zero.
func decimal(number json.Number) string {
	written := number.String()
	if !strings.ContainsAny(written, ".eE") {
		n, ok := new(big.Int).SetString(written, 10)
		if !ok || n.Sign() == 0 {
			return ""
		}
		return n.String()
	}
	f, err := strconv.ParseFloat(written, 64)
	switch {
	case err != nil && !errors.Is(err, strconv.ErrRange), f == 0:
		return ""
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	scientific := strconv.FormatFloat(f, 'e', -1, 64)
	_, power, _ := strings.Cut(scientific, "e")
	if exponent, _ := strconv.Atoi(power); exponent < -4 || exponent >= 16 {
		return scientific
	}
	fixed := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(fixed, ".") {
		fixed += ".0"
	}
	return fixed
}

// trim strips leading and trailing Python whitespace characters.
func trim(s string) string { return strings.TrimFunc(s, space) }

// space reports whether r is Unicode whitespace or an ASCII separator control character (0x1c-0x1f).
func space(r rune) bool { return unicode.IsSpace(r) || '\x1c' <= r && r <= '\x1f' }
