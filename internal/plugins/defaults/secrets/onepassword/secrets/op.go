package secrets

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// runTimeout caps a single op invocation.
	runTimeout = 30 * time.Second
	// whoamiTimeout caps the op whoami identity check.
	whoamiTimeout = 10 * time.Second
	cacheName     = "op_cache.json"
)

// Allowed lists the environment variables passed through to op processes.
var Allowed = []string{"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TMPDIR", "TMP", "TEMP", "XDG_CONFIG_HOME",
	"XDG_RUNTIME_DIR", "OP_CONFIG_DIR", "OP_ACCOUNT", "OP_CONNECT_HOST", "OP_CONNECT_TOKEN", "OP_LOAD_DESKTOP_APP_SETTINGS", "HTTPS_PROXY",
	"https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// rules maps op error text substrings to failure categories in priority order.
var rules = []secrets.Rule{
	{Kind: secrets.Timeout, Words: []string{"timed out", "did not answer within"}},
	{Kind: secrets.BinaryMissing, Words: []string{"is not installed", "not executable", "not a program icebath can run", "cannot start", "can't start"}},
	{Kind: secrets.AuthFailed, Words: []string{"unauthorized", "not signed in", "session expired", "authentication", "401", "403"}},
	{Kind: secrets.EmptyValue, Words: []string{"empty value"}},
	{Kind: secrets.Network, Words: []string{"network", "connection", "resolve host", "dns"}},
}

// Find returns the cleaned path to the op executable, returning "" if a pinned path is not executable or op is missing from PATH.
func Find(pinned, path string) string {
	found := fsx.ExpandHome(strings.TrimSpace(pinned))
	if found == "" {
		found = secrets.Which("op", path)
	} else if !strings.ContainsAny(found, `/\`) {
		found = secrets.Which(found, path)
	} else if !filepath.IsAbs(found) || !fsx.Executable(found) {
		return ""
	}
	if found == "" {
		return ""
	}
	return filepath.Clean(found)
}

// same reports whether two environment variable names match, case-insensitively on Windows.
func same(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// SearchPath returns the PATH value from env, or "" if missing.
func SearchPath(env map[string]string) string {
	for name, value := range env {
		if same(name, "PATH") {
			return value
		}
	}
	return ""
}

// Scrub strips ANSI escape sequences and remaining ESC bytes from op error output, then trims whitespace like Python str.strip.
func Scrub(text string) string {
	return jsonx.PyStrip(strings.ReplaceAll(safetext.StripANSI(text), "\x1b", ""))
}

// ErrorChars caps the length of op error text included in warnings.
const ErrorChars = 200

// Quoted returns Scrub(text) truncated to ErrorChars.
func Quoted(text string) string {
	return strs.Head(Scrub(text), ErrorChars)
}

// Child builds the environment for an op invocation from allowed variables, active OP_SESSION_* entries, an optional token, and NO_COLOR=1.
func Child(env map[string]string, token string) map[string]string {
	out := map[string]string{"NO_COLOR": "1"}
	for name, value := range env {
		if strings.HasPrefix(name, "OP_SESSION_") || slices.ContainsFunc(Allowed, func(allowed string) bool { return same(allowed, name) }) {
			out[name] = value
		}
	}
	if token != "" {
		out["OP_SERVICE_ACCOUNT_TOKEN"] = token
	}
	return out
}

// Validate filters references to valid ENV_NAME=op://... bindings and returns warnings quoting raw written forms.
func Validate(references, written map[string]string) (map[string]string, []string) {
	valid := map[string]string{}
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(references)) {
		reference := strings.TrimSpace(references[name])
		switch {
		case !config.EnvName(name):
			warnings = append(warnings, fmt.Sprintf("%q is not a valid environment variable name and was skipped. Names must start with a "+
				"letter or underscore and contain only letters, digits, and underscores.", name))
		case !strings.HasPrefix(reference, "op://"):
			warnings = append(warnings, fmt.Sprintf("Skipped %s because %q is not a valid 1Password reference (must start with op://, "+
				"such as op://Private/OpenAI/credential).", name, said(written, name, references[name])))
		default:
			valid[name] = reference
		}
	}
	return valid, warnings
}

// said returns the user-written reference string for name, falling back to read if not explicitly written.
func said(written map[string]string, name, read string) string {
	if text, ok := written[name]; ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(read)
}

// References returns resolved variable-to-reference mappings for op to read.
func References(cfg *config.Config) map[string]string {
	return texts(cfg.Get(onepasswordconfig.References))
}

// WrittenReferences returns raw user-written variable-to-reference mappings for display.
func WrittenReferences(cfg *config.Config) map[string]string {
	return texts(cfg.Written(onepasswordconfig.References))
}

// texts converts a map of arbitrary values to string values.
func texts(value any) map[string]string {
	out := map[string]string{}
	table, _ := value.(map[string]any)
	for name, value := range table {
		text, ok := value.(string)
		if !ok {
			text = fmt.Sprint(value)
		}
		out[name] = text
	}
	return out
}

// identity returns a fingerprint of the active op authentication inputs to isolate cached entries.
func identity(env map[string]string, tokenEnv string) string {
	parts := []string{"token=" + env[tokenEnv], "account=" + env["OP_ACCOUNT"], "connect_host=" + env["OP_CONNECT_HOST"], "connect_token=" + env["OP_CONNECT_TOKEN"]}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if strings.HasPrefix(name, "OP_SESSION_") {
			parts = append(parts, name+"="+env[name])
		}
	}
	return secrets.Fingerprint(strings.Join(parts, "\n"))
}

func bindings(references map[string]string) string {
	var parts []string
	for _, name := range slices.Sorted(maps.Keys(references)) {
		parts = append(parts, name+"="+references[name])
	}
	return secrets.Fingerprint(strings.Join(parts, "\n"))
}

// read resolves one op:// reference via op read, quoting shown in errors. Empty output is treated as an error.
func read(ctx context.Context, op, reference, shown, account, token string, env map[string]string) (string, error) {
	argv := []string{op, "read"}
	if account != "" {
		argv = append(argv, "--account", account)
	}
	argv = append(argv, "--", reference)
	out, err := secrets.Run(ctx, argv, Child(env, token), runTimeout, "op", fmt.Sprintf("op timed out after %s while reading %s.",
		strs.Span(runTimeout), shown), nil)
	if err != nil {
		return "", err
	}
	if out.Code != 0 {
		if text := Quoted(out.Stderr); text != "" {
			return "", fmt.Errorf("1Password could not read %s: %s", shown, strs.Sentence(text))
		}
		return "", fmt.Errorf("op exited with code %d while reading %s.", out.Code, shown)
	}
	value := strings.TrimRight(out.Stdout, "\r\n")
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("1Password returned an empty value for %s.", shown)
	}
	return value, nil
}

// Pull configures a single 1Password reference resolution batch.
type Pull struct {
	// References maps variable names to resolved op:// references; Written preserves raw user strings for warnings.
	References, Written map[string]string
	Account             string
	TokenEnv            string
	// Binary is the resolved op executable path, and Pinned the configured path used when Binary is empty.
	Binary, Pinned string
	// Dir is the profile directory for the cache, and TTL and Cache control secret caching.
	Dir   string
	TTL   time.Duration
	Cache bool
	// Env provides the profile environment variables for op.
	Env map[string]string
}

// Store coordinates 1Password secret resolution, caching, and sign-in state.
type Store struct {
	registry *secrets.Registry
	cache    *secrets.Cache
	mu       sync.Mutex
	// signIns caches recent op whoami results, and forgotten increments on Forget to discard stale results.
	signIns   map[string]signIn
	forgotten int
}

// signInFor is how long cached op sign-in checks remain valid.
const signInFor = 10 * time.Second

// signInsKept bounds the in-memory sign-in cache size.
const signInsKept = 8

// signIn records a cached op whoami result and its timestamp.
type signIn struct {
	ok bool
	at time.Time
}

// signInKey fingerprints the inputs for an op whoami call without an explicit token argument.
func signInKey(op, account string, env map[string]string) string {
	child := Child(env, strings.TrimSpace(env["OP_SERVICE_ACCOUNT_TOKEN"]))
	parts := []string{"op=" + op, "account=" + account}
	for _, name := range slices.Sorted(maps.Keys(child)) {
		parts = append(parts, name+"="+child[name])
	}
	return secrets.Fingerprint(strings.Join(parts, "\x00"))
}

// signedIn reports whether op is authenticated with the given account or environment, caching results for signInFor unless fresh is true.
func (s *Store) signedIn(ctx context.Context, op, account string, env map[string]string, fresh bool) bool {
	key := signInKey(op, account, env)
	s.mu.Lock()
	held, ok := s.signIns[key]
	generation := s.forgotten
	s.mu.Unlock()
	if !fresh && ok && time.Since(held.at) < signInFor {
		return held.ok
	}
	_, ok = Whoami(ctx, op, account, "", env)
	// Do not cache results from canceled contexts.
	if ctx.Err() != nil {
		return ok
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation != s.forgotten {
		return ok
	}
	if s.signIns == nil {
		s.signIns = map[string]signIn{}
	}
	maps.DeleteFunc(s.signIns, func(_ string, old signIn) bool { return now.Sub(old.at) >= signInFor })
	if len(s.signIns) >= signInsKept {
		clear(s.signIns)
	}
	s.signIns[key] = signIn{ok: ok, at: now}
	return ok
}

// Forget clears cached sign-in checks.
func (s *Store) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.signIns)
	s.forgotten++
}

// Pull resolves valid references, caching results only when all reads succeed.
func (s *Store) Pull(ctx context.Context, p Pull) (map[string]string, []string, error) {
	valid, warnings := Validate(p.References, p.Written)
	if len(valid) == 0 {
		return map[string]string{}, warnings, nil
	}
	tokenEnv := p.TokenEnv
	if tokenEnv == "" {
		tokenEnv = onepasswordconfig.DefaultTokenEnv
	}
	token := strings.TrimSpace(p.Env[tokenEnv])
	key := fmt.Sprintf("%s|%s|%s", identity(p.Env, tokenEnv), p.Account, bindings(valid))
	if p.Cache {
		cached, ok, err := s.cache.Lookup(p.Dir, key, p.TTL, nil)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			return maps.Clone(cached.Secrets), warnings, nil
		}
	}
	op := p.Binary
	if op == "" {
		op = Find(p.Pinned, SearchPath(p.Env))
	}
	if op == "" {
		return nil, warnings, errors.New("The 1Password CLI (op) is not installed. " + InstallHint)
	}
	got := map[string]string{}
	failed := 0
	for _, name := range slices.Sorted(maps.Keys(valid)) {
		value, err := read(ctx, op, valid[name], said(p.Written, name, valid[name]), p.Account, token, p.Env)
		if err != nil {
			warnings = append(warnings, err.Error())
			failed++
			continue
		}
		got[name] = value
	}
	if p.Cache && failed == 0 && len(got) > 0 {
		s.cache.Store(p.Dir, key, secrets.Entry{Secrets: maps.Clone(got), Fetched: time.Now()}, p.TTL)
	}
	return got, warnings, nil
}

// Clear invalidates the secret cache and cached sign-in state.
func (s *Store) Clear(dir string) {
	s.cache.Clear(dir)
	s.Forget()
}

// Account represents a 1Password account known to op.
type Account struct{ Address, Email string }

// Accounts lists the 1Password accounts configured in op.
func Accounts(ctx context.Context, op string, env map[string]string) ([]Account, error) {
	out, err := secrets.Run(ctx, []string{op, "account", "list", "--format=json"}, Child(env, ""), whoamiTimeout, "op",
		"op timed out after "+strs.Span(whoamiTimeout)+" while listing accounts.", nil)
	if err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("op failed to list accounts: %s", strs.Sentence(Quoted(out.Stderr)))
	}
	var listed []struct {
		URL   string `json:"url"`
		Email string `json:"email"`
	}
	if strings.TrimSpace(out.Stdout) != "" {
		if err := json.Unmarshal([]byte(out.Stdout), &listed); err != nil {
			return nil, fmt.Errorf("op returned unreadable account JSON: %v", err)
		}
	}
	accounts := make([]Account, 0, len(listed))
	for _, account := range listed {
		if address := strings.TrimSpace(account.URL); address != "" {
			accounts = append(accounts, Account{Address: address, Email: strings.TrimSpace(account.Email)})
		}
	}
	return accounts, nil
}

// Whoami returns the signed-in identity for the given token or environment, or false if op is not signed in.
func Whoami(ctx context.Context, op, account, token string, env map[string]string) (string, bool) {
	argv := []string{op, "whoami"}
	if account != "" {
		argv = append(argv, "--account", account)
	}
	child := Child(env, cmp.Or(token, strings.TrimSpace(env["OP_SERVICE_ACCOUNT_TOKEN"])))
	out, err := secrets.Run(ctx, argv, child, whoamiTimeout, "op", "op timed out after "+strs.Span(whoamiTimeout)+" while checking sign-in status.", nil)
	if err != nil || out.Code != 0 {
		return "", false
	}
	who := strings.ReplaceAll(strings.TrimSpace(out.Stdout), "\n", " ")
	if who == "" {
		return "an unnamed account", true
	}
	return who, true
}
