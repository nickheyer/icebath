// Key commands: a provider's key printed by a command line of the user's, run through the shell of the system and kept until shortly
// before it expires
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

	"github.com/nickheyer/icebath/v2/pkg/clock"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

const (
	// A kept token counts as spent this long before it expires, so no request goes out with a token that dies on the way
	leeway = time.Minute
	// Longest a command may run. A helper answers from its own cache in milliseconds, so one this slow hangs
	mintLimit = 15 * time.Second
	// Shortest time a token is kept, for one that lives less than the leeway
	floor = 5 * time.Second
	// Time a token is kept when its command states no expiry, after which the command runs again
	unstated = 15 * time.Minute
	// Time the output is still read once the command ended or was stopped, for a process it left behind that holds the output open
	drain = time.Second
	// Most a command may print, far more than any token
	most = 1 << 20
)

// What a command that prints a key must print, as its failures say
const contract = "It must print only the token, or JSON with an access_token field."

// Byte order mark in UTF-8, which a command may print before its text and no token holds
const mark = "\xef\xbb\xbf"

// Failure of a key command to give a usable token, or why it was not run. Its text names the provider and never the command or anything
// the command printed, either of which may hold a secret
type Error struct{ Provider, Text string }

func (e *Error) Error() string { return e.Text }

// Failure of the key command of the provider titled label, the sentence going on from the provider's name
func fail(label, rest string) *Error {
	return &Error{Provider: label, Text: "The key command of " + named(label) + " " + rest}
}

// Provider as a sentence names it: by its label, or as this provider when it has none
func named(label string) string {
	return cmp.Or(strings.TrimSpace(label), "this provider")
}

// Text as a sentence, a full stop added when it ends without one
func sentence(s string) string {
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}

// Token a key command prints, kept until a minute before it expires, or 15 minutes when the command states no expiry
type Source struct {
	line, label string
	env         func() map[string]string
	refuse      func() string
	// One mint at a time: a caller holds the slot while it reads the kept token and mints, and a caller waiting for it leaves when its
	// context ends
	slot chan struct{}
	// Guards the kept token, which Forget drops without waiting for a mint
	mu    sync.Mutex
	token string
	// Reading of clock.Deadline from which the kept token counts as spent
	expires time.Duration
}

// Source of the command line for the provider titled label. env gives the environment the command runs in, read at each mint, this
// process's own when env is nil. refuse says why the command may not run now, empty when it may, and nil never refuses
func New(line, label string, env func() map[string]string, refuse func() string) *Source {
	return &Source{line: strings.TrimSpace(line), label: strings.TrimSpace(label), env: env, refuse: refuse, slot: make(chan struct{}, 1)}
}

// The token: the kept one while it lasts, otherwise the one the command prints now. One mint runs at a time, and a caller waiting for
// another's mint leaves when ctx ends. refuse is asked before each mint, and a reason it gives ends the call with nothing started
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
	// The lifetime runs from when the command was asked, so a suspend while it runs spends the token rather than starting it over
	started := clock.Deadline()
	token, ttl, err := Mint(ctx, s.line, s.label, env)
	if err != nil {
		return "", err
	}
	life := unstated
	if ttl > 0 {
		life = max(ttl-leeway, floor)
	}
	expires := started + life
	if expires < started {
		expires = math.MaxInt64
	}
	if clock.Deadline() >= expires {
		return "", fail(s.label, "printed a token that had expired by the time it finished. The next request runs it again.")
	}
	s.mu.Lock()
	s.token, s.expires = token, expires
	s.mu.Unlock()
	event := log.Debug().Str("provider", named(s.label))
	if ttl > 0 {
		event = event.Dur("lifetime", ttl)
	}
	event.Msg("The key command printed a new token")
	return token, nil
}

// The kept token while it lasts
func (s *Source) kept() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, s.token != "" && clock.Deadline() < s.expires
}

// Drops the kept token, so the next Token runs the command again, as after the provider refused the token. A mint running meanwhile
// still keeps what it gets, which is newer than the token dropped
func (s *Source) Forget() {
	s.mu.Lock()
	s.token, s.expires = "", 0
	s.mu.Unlock()
}

// Identity a cache of what the token reads is kept by, the same however often the token changes
func (s *Source) Identity() string { return "cmd:" + s.line }

// Runs the command line once through the shell of the system and reads its answer: the token, and how long it lives, zero when the
// command states no expiry. env is the whole environment the command runs in, this process's own when nil. The command reads from the
// null device, and it is stopped with every process it started once it runs 15 seconds or ctx ends
func Mint(ctx context.Context, line, label string, env map[string]string) (string, time.Duration, error) {
	if strings.TrimSpace(line) == "" {
		return "", 0, fail(label, "is blank, so it gives no key.")
	}
	limit, cancel := context.WithTimeout(ctx, mintLimit)
	defer cancel()
	cmd := shell(limit, line)
	if env != nil {
		cmd.Env = proc.Environ(env)
	}
	// Stdin stays nil, the null device, so a command that asks for input ends at once rather than waiting. What it writes to stderr is
	// read and dropped, so a talkative command never blocks, and never shown, as it may hold a secret
	out := &output{}
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = out, io.Discard, drain
	if err := run(cmd); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return "", 0, failure(ctx, limit, cmd, label, err)
	}
	if out.over {
		return "", 0, fail(label, "printed more than 1 MiB, far more than any key. "+contract)
	}
	return read(strings.TrimPrefix(strings.ToValidUTF8(out.kept.String(), string(unicode.ReplacementChar)), mark), label)
}

// Error of a command that did not end well: the caller's own end, the time limit, how the command exited, or why it never ran
func failure(ctx, limit context.Context, cmd *exec.Cmd, label string, err error) error {
	exit, exited := errors.AsType[*exec.ExitError](err)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case limit.Err() != nil:
		return fail(label, fmt.Sprintf("took longer than %d seconds, so it was stopped.", int(mintLimit/time.Second)))
	case exited && proc.ExitCode(exit.ProcessState) < 0:
		return fail(label, fmt.Sprintf("was ended by signal %d. Run it yourself to see why.", -proc.ExitCode(exit.ProcessState)))
	case exited:
		return fail(label, fmt.Sprintf("exited with status %d. Run it yourself to see why, for example to sign in to its service again.",
			proc.ExitCode(exit.ProcessState)))
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, exec.ErrNotFound):
		return fail(label, "could not run, because the shell "+cmd.Path+" is missing.")
	case errors.Is(err, fs.ErrPermission):
		return fail(label, "could not run, because the shell "+cmd.Path+" may not be started.")
	}
	return fail(label, "could not run, because the shell "+cmd.Path+" did not start.")
}

// What a command prints, kept up to the most any answer needs and only marked past it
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

// Token and lifetime in what a command printed: the access_token of one JSON object, with the expiry the object states, or else the one
// line printed. A line among others is never taken, as a banner or a warning sent as the key fails later and further from its cause
func read(printed, label string) (string, time.Duration, error) {
	if trim(printed) == "" {
		return "", 0, fail(label, "printed nothing. "+contract)
	}
	if strings.HasPrefix(strings.TrimLeftFunc(printed, space), "{") {
		if fields, ok := object(printed); ok {
			token := trim(text(fields["access_token"]))
			switch {
			case token == "":
				return "", 0, fail(label, "printed JSON with no token in its access_token field. "+contract)
			case strings.ContainsAny(token, "\r\n"):
				return "", 0, fail(label, "printed JSON whose access_token field holds more than one line. "+contract)
			}
			return token, expiry(fields), nil
		}
	}
	token := trim(printed)
	if strings.ContainsAny(token, "\r\n") {
		return "", 0, fail(label, "printed more than one line. "+contract)
	}
	return token, 0, nil
}

// Fields of printed text that is one JSON object, numbers kept as written, read as Python's json reads it, which also takes the words
// NaN, Infinity and -Infinity for numbers. false for any other text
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

// The words Python's json reads as numbers that JSON has none for, each with the JSON a field read here takes the same way: Infinity and
// -Infinity as numbers past the largest float, and NaN as the text Python's str() writes for it, which is neither a number above zero
// nor a time
var constants = [...][2]string{{"-Infinity", "-1e999"}, {"Infinity", "1e999"}, {"NaN", `"nan"`}}

// Printed text with each of those words outside a JSON string put in its JSON form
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

// How long a token lives by the JSON it came in: expires_in seconds when that is a number above zero, otherwise the time until the first
// of expiry and expiresOn that is an ISO 8601 time still to come, a time with no zone read as UTC. Zero when none says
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

// Duration of a number of seconds above zero: never zero, and the longest a duration holds for a number past it
func lifetime(seconds float64) time.Duration {
	if span := seconds * float64(time.Second); span < float64(math.MaxInt64) {
		return max(time.Duration(span), 1)
	}
	return math.MaxInt64
}

// Text of a JSON value as Python's str() writes the value json.loads gives for it: a string as it is, true as True, a number as decimal
// writes it. Empty for what Python counts as false (null, false, zero and an empty string) and for an array or an object, which hold no
// token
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

// A JSON number as Python's str() writes it: an integer by its digits, any other number as the shortest decimal that reads back as the
// same float, with an exponent for one below 1e-4 or from 1e16 up, and inf past the largest float. Empty for zero, which Python counts as
// false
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

// Text without the white space Python's str.strip takes off its ends
func trim(s string) string { return strings.TrimFunc(s, space) }

// Whether Python counts the character as white space: Unicode's, and the four separator controls below the space
func space(r rune) bool { return unicode.IsSpace(r) || '\x1c' <= r && r <= '\x1f' }
