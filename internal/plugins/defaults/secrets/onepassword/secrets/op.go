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

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

const (
	// Time limit for one op call
	runTimeout = 30 * time.Second
	// Time limit for the identity check
	whoamiTimeout = 10 * time.Second
	cacheName     = "op_cache.json"
)

// Allowed lists the profile variables that an op process sees besides its sessions and its token: where op runs and keeps its data, the
// Connect server and account, and the proxy and certificate authorities op uses to reach 1Password
var Allowed = []string{"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TMPDIR", "TMP", "TEMP", "XDG_CONFIG_HOME",
	"XDG_RUNTIME_DIR", "OP_CONFIG_DIR", "OP_ACCOUNT", "OP_CONNECT_HOST", "OP_CONNECT_TOKEN", "OP_LOAD_DESKTOP_APP_SETTINGS", "HTTPS_PROXY",
	"https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// rules sorts an op failure into a kind by the words in its error. The first rule that matches wins.
var rules = []secrets.Rule{
	{Kind: secrets.Timeout, Words: []string{"timed out", "did not answer within"}},
	{Kind: secrets.BinaryMissing, Words: []string{"is not installed", "not a program icebath can run", "can't start"}},
	{Kind: secrets.AuthFailed, Words: []string{"unauthorized", "not signed in", "session expired", "authentication", "401", "403"}},
	{Kind: secrets.EmptyValue, Words: []string{"empty value"}},
	{Kind: secrets.Network, Words: []string{"network", "connection", "resolve host", "dns"}},
}

// Find returns the op program. A pinned path is used unchanged when it is an executable file, and a pinned path that is not executable
// gives an empty result without a search. Without a pinned path, Find searches path, the search path in the environment op runs with, at
// this moment, and gives an empty result when op is not on that path.
func Find(pinned, path string) string {
	found := strings.TrimSpace(pinned)
	if found == "" {
		found = secrets.Which("op", path)
	} else if !fsx.Executable(found) {
		return ""
	}
	if found == "" {
		return ""
	}
	return filepath.Clean(found)
}

// same reports whether two variable names refer to the same variable. Case does not matter on Windows.
func same(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// SearchPath returns the PATH value in the environment, and an empty path when the environment has no PATH
func SearchPath(env map[string]string) string {
	for name, value := range env {
		if same(name, "PATH") {
			return value
		}
	}
	return ""
}

// Scrub returns the error text from op without escape sequences, so a control sequence cannot hide text after a redaction marker.
// term.StripANSI removes each whole sequence, Scrub then drops any ESC that remains, and jsonx.PyStrip trims both ends the way Python's
// str.strip does.
func Scrub(text string) string {
	return jsonx.PyStrip(strings.ReplaceAll(term.StripANSI(text), "\x1b", ""))
}

// ErrorChars is the most characters of the error text from op that an error quotes, so a flood of output from op never fills a warning
const ErrorChars = 200

// Quoted returns the error text from op the way an error quotes it: through Scrub, cut to its first ErrorChars characters
func Quoted(text string) string {
	return strs.Head(Scrub(text), ErrorChars)
}

// Child returns the environment for one op call: the allowed variables and the sessions from the given environment, the token if it is
// set, and NO_COLOR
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

// Validate returns the variables bound to op:// references, with each reference in its read form, and a warning for every pair that is
// not valid. A warning quotes the reference in the form the user wrote, with each ${NAME} kept: written has the written form by
// variable, and a warning quotes a variable missing from written in its read form.
func Validate(references, written map[string]string) (map[string]string, []string) {
	valid := map[string]string{}
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(references)) {
		reference := strings.TrimSpace(references[name])
		switch {
		case !config.EnvName(name):
			warnings = append(warnings, fmt.Sprintf("%q can't be the name of a variable, so it was left out. A name is letters, digits and "+
				"underscores, and does not start with a digit.", name))
		case !strings.HasPrefix(reference, "op://"):
			warnings = append(warnings, fmt.Sprintf("%s was left out because %q is not a 1Password reference. A reference starts with op://, "+
				"such as op://Private/OpenAI/credential.", name, said(written, name, references[name])))
		default:
			valid[name] = reference
		}
	}
	return valid, warnings
}

// said returns the reference for a variable in the form the user wrote, and the read form when the variable is missing from written
func said(written map[string]string, name, read string) string {
	if text, ok := written[name]; ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(read)
}

// References returns the variables that the profile binds to references, with each variable name in its written form and each reference
// in its read form, where every ${NAME} is replaced by the variable value. op reads these references.
func References(cfg *config.Config) map[string]string {
	return texts(cfg.Get(onepasswordconfig.References))
}

// WrittenReferences returns the variables that the profile binds to references, with each reference in the form the user wrote and every
// ${NAME} kept. A user sees references in this form.
func WrittenReferences(cfg *config.Config) map[string]string {
	return texts(cfg.Written(onepasswordconfig.References))
}

// texts returns the values in a table of variables as text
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

// identity returns a fingerprint over every value op uses to sign in, so another identity never reads values cached for this identity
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

// read returns the value of one reference. A failure quotes the reference through shown, the form the user wrote. Every failure is an
// error, and so is an empty value that op returns with exit code 0.
func read(ctx context.Context, op, reference, shown, account, token string, env map[string]string) (string, error) {
	argv := []string{op, "read"}
	if account != "" {
		argv = append(argv, "--account", account)
	}
	argv = append(argv, "--", reference)
	out, err := secrets.Run(ctx, argv, Child(env, token), runTimeout, "op", fmt.Sprintf("op did not answer within %s while reading %s.",
		strs.Span(runTimeout), shown), nil)
	if err != nil {
		return "", err
	}
	if out.Code != 0 {
		if text := Quoted(out.Stderr); text != "" {
			return "", fmt.Errorf("1Password could not read %s: %s", shown, strs.Sentence(text))
		}
		return "", fmt.Errorf("op stopped with exit code %d while reading %s.", out.Code, shown)
	}
	value := strings.TrimRight(out.Stdout, "\r\n")
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("1Password gave an empty value for %s.", shown)
	}
	return value, nil
}

// Pull is one resolution of references
type Pull struct {
	// The references by variable in their read form, which op reads, and in the form the user wrote, which warnings quote. A warning
	// quotes a variable missing from Written in its read form
	References, Written map[string]string
	Account             string
	TokenEnv            string
	// The op program, and the pinned path that Find uses when Binary is empty
	Binary, Pinned string
	// The profile folder for the cache, how long a cached pull stays valid, and whether the cache is read and written at all
	Dir   string
	TTL   time.Duration
	Cache bool
	// The profile variables for the op process
	Env map[string]string
}

// Store is the 1Password store that the plugin source, service and commands share
type Store struct {
	registry *secrets.Registry
	cache    *secrets.Cache
	mu       sync.Mutex
	// The sign-in answers from op by signInKey, kept when the store is asked what it lacks, and the count of times Forget ran, so an
	// answer that started before a Forget is not kept
	signIns   map[string]signIn
	forgotten int
}

// signInFor is how long a sign-in answer from op is reused, in place of asking op again, when the store is asked what it lacks. The
// 1Password app signs op in and out when the app unlocks and locks.
const signInFor = 10 * time.Second

// signInsKept is the maximum number of sign-in answers kept at once, one answer for each combination of program, account and environment
const signInsKept = 8

// signIn is a sign-in answer from op and the time op gave it
type signIn struct {
	ok bool
	at time.Time
}

// signInKey returns a fingerprint over every input Whoami uses when it signs op in without a token argument: the program, the account
// and every variable op sees
func signInKey(op, account string, env map[string]string) string {
	child := Child(env, strings.TrimSpace(env["OP_SERVICE_ACCOUNT_TOKEN"]))
	parts := []string{"op=" + op, "account=" + account}
	for _, name := range slices.Sorted(maps.Keys(child)) {
		parts = append(parts, name+"="+child[name])
	}
	return secrets.Fingerprint(strings.Join(parts, "\x00"))
}

// signedIn reports whether op is signed in with the account and the sessions or token in the environment, the way Whoami asks without a
// token argument. Unless fresh is set, an answer from op within signInFor is reused in place of asking again, and a new answer is kept
// for the next question.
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
	// When the request ends early, the answer from op says nothing about the sign-in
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

// Forget drops the sign-in answers from op. It runs when op signs in, a token comes or goes, or the profile turns the store on or off.
func (s *Store) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.signIns)
	s.forgotten++
}

// Pull returns the values of the valid references by variable, with warnings for the invalid pairs and the failed reads. Only a pull
// with every read working goes into the cache.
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
		return nil, warnings, errors.New("op, the 1Password command line tool, is not installed. " + InstallHint)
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

// Clear drops every cached resolution and every sign-in answer from op, after a new token
func (s *Store) Clear(dir string) {
	s.cache.Clear(dir)
	s.Forget()
}

// Account is one 1Password account that op knows on this computer: the sign-in address and the email for the account
type Account struct{ Address, Email string }

// Accounts returns the 1Password accounts that op knows on this computer, or an error that says why op could not list them
func Accounts(ctx context.Context, op string, env map[string]string) ([]Account, error) {
	out, err := secrets.Run(ctx, []string{op, "account", "list", "--format=json"}, Child(env, ""), whoamiTimeout, "op",
		"op did not list its accounts within "+strs.Span(whoamiTimeout)+".", nil)
	if err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("op could not list its accounts: %s", strs.Sentence(Quoted(out.Stderr)))
	}
	var listed []struct {
		URL   string `json:"url"`
		Email string `json:"email"`
	}
	if strings.TrimSpace(out.Stdout) != "" {
		if err := json.Unmarshal([]byte(out.Stdout), &listed); err != nil {
			return nil, fmt.Errorf("op listed its accounts in a form icebath can't read: %v", err)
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

// Whoami returns the identity op signs in as, with the given token, otherwise with the environment token or the signed in session. It
// returns false when op is not signed in. The op process sees only the allowed variables in the environment, the same as every op call.
func Whoami(ctx context.Context, op, account, token string, env map[string]string) (string, bool) {
	argv := []string{op, "whoami"}
	if account != "" {
		argv = append(argv, "--account", account)
	}
	child := Child(env, cmp.Or(token, strings.TrimSpace(env["OP_SERVICE_ACCOUNT_TOKEN"])))
	out, err := secrets.Run(ctx, argv, child, whoamiTimeout, "op", "op did not say who it is signed in as within "+strs.Span(whoamiTimeout)+".", nil)
	if err != nil || out.Code != 0 {
		return "", false
	}
	who := strings.ReplaceAll(strings.TrimSpace(out.Stdout), "\n", " ")
	if who == "" {
		return "an unnamed account", true
	}
	return who, true
}
