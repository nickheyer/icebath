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
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

const (
	// Longest one op call may take
	runTimeout = 30 * time.Second
	// Longest the identity check may take
	whoamiTimeout = 10 * time.Second
	cacheName     = "op_cache.json"
)

// Variables of the profile an op process sees, besides its sessions and its token: where it runs and keeps its data, its Connect server and
// account, and the proxy and authorities it reaches 1Password through
var Allowed = []string{"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TMPDIR", "TMP", "TEMP", "XDG_CONFIG_HOME",
	"XDG_RUNTIME_DIR", "OP_CONFIG_DIR", "OP_ACCOUNT", "OP_CONNECT_HOST", "OP_CONNECT_TOKEN", "OP_LOAD_DESKTOP_APP_SETTINGS", "HTTPS_PROXY",
	"https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// Kinds of an op failure by the words of its error, the first rule to match winning
var rules = []secrets.Rule{
	{Kind: secrets.Timeout, Words: []string{"timed out", "did not answer within"}},
	{Kind: secrets.BinaryMissing, Words: []string{"is not installed", "not a program icebath can run", "can't start"}},
	{Kind: secrets.AuthFailed, Words: []string{"unauthorized", "not signed in", "session expired", "authentication", "401", "403"}},
	{Kind: secrets.EmptyValue, Words: []string{"empty value"}},
	{Kind: secrets.Network, Words: []string{"network", "connection", "resolve host", "dns"}},
}

// The op program: the path pinned, used as it is when it is an executable and never looked up instead, otherwise the one on path, the
// search path of the environment op runs with, as found a moment ago. Empty when there is none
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

// Whether two names name the same variable: in any case on Windows
func same(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Search path of the environment, empty when it has none
func SearchPath(env map[string]string) string {
	for name, value := range env {
		if same(name, "PATH") {
			return value
		}
	}
	return ""
}

// Text of an op failure without its escape sequences
func Scrub(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(term.StripANSI(text), "\x1b", ""))
}

// Environment of one op call: the allowed variables and the sessions of the environment given, the token when there is one, no color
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

// Variables bound to op:// references as they read, the pairs that are not with a warning each, which says the reference as written holds
// it, each ${NAME} kept: written holds the references so by variable, one it holds nothing of said as it reads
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

// Reference of the variable as a user wrote it, the one read where written holds none
func said(written map[string]string, name, read string) string {
	if text, ok := written[name]; ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(read)
}

// Variables the profile binds to references, each named as it is written and its reference as it reads, every ${NAME} standing for the
// variable it names: what op is asked for
func References(cfg *config.Config) map[string]string {
	return texts(cfg.Get(onepasswordconfig.References))
}

// Variables the profile binds to references, each reference as a user wrote it, every ${NAME} kept: what a user is shown of them
func WrittenReferences(cfg *config.Config) map[string]string {
	return texts(cfg.Written(onepasswordconfig.References))
}

// Values of a table of variables as text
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

// Fingerprint of everything op would sign in with, so another identity never reads values cached for this one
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

// Value of one reference, which a failure says as shown, the reference as a user wrote it. Any failure, an empty value op exits 0 with
// included, is an error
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
		if text := strs.Head(Scrub(out.Stderr), 200); text != "" {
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

// One resolution of references
type Pull struct {
	// References by variable as they read, which op is asked for, and as a user wrote them, which a warning says them as. A variable
	// Written holds nothing of is said as it reads
	References, Written map[string]string
	Account             string
	TokenEnv            string
	// op program, Pinned found for none
	Binary, Pinned string
	// Folder of the profile the cache is kept in, the seconds it is reused for and whether it is read and written at all
	Dir   string
	TTL   time.Duration
	Cache bool
	// Variables of the profile op runs with
	Env map[string]string
}

// The 1Password store, which the source, the service and the commands of the plugin share
type Store struct {
	registry *secrets.Registry
	cache    *secrets.Cache
	mu       sync.Mutex
	// What op said of its sign-in when the store was asked what it lacks, by signInKey, and how many times it was forgotten, so an answer
	// asked for before it was forgotten is not kept
	signIns   map[string]signIn
	forgotten int
}

// Longest what op said of its sign-in stands in for asking it again when the store is asked what it lacks: the 1Password app signs op in
// and out as it unlocks and locks
const signInFor = 10 * time.Second

// Most answers of op's sign-in kept at once, one for each program, account and environment it was asked with
const signInsKept = 8

// What op said of its sign-in, and when
type signIn struct {
	ok bool
	at time.Time
}

// Fingerprint of everything Whoami with no token of its own signs op in with: the program, the account and every variable op sees
func signInKey(op, account string, env map[string]string) string {
	child := Child(env, strings.TrimSpace(env["OP_SERVICE_ACCOUNT_TOKEN"]))
	parts := []string{"op=" + op, "account=" + account}
	for _, name := range slices.Sorted(maps.Keys(child)) {
		parts = append(parts, name+"="+child[name])
	}
	return secrets.Fingerprint(strings.Join(parts, "\x00"))
}

// Whether op is signed in with the account and the sessions or token of the environment, as Whoami with no token of its own asks it; what
// op said of the same within signInFor stands in for asking unless fresh, and what it says when asked is kept for the next ask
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
	// An answer cut short by the end of the request says nothing of the sign-in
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

// Forgets what op said of its sign-in, as op signs in, a token comes or goes, or the profile turns the store on or off
func (s *Store) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.signIns)
	s.forgotten++
}

// Values of the valid references by variable, with warnings for the pairs that are not and the reads that failed. Only a pull with every
// read working is cached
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

// Forgets every resolution kept and what op said of its sign-in, after a new token
func (s *Store) Clear(dir string) {
	s.cache.Clear(dir)
	s.Forget()
}

// One 1Password account op knows on this computer: its sign-in address and the email it signs in with
type Account struct{ Address, Email string }

// Accounts op knows on this computer, an error saying why op could not list them
func Accounts(ctx context.Context, op string, env map[string]string) ([]Account, error) {
	out, err := secrets.Run(ctx, []string{op, "account", "list", "--format=json"}, Child(env, ""), whoamiTimeout, "op",
		"op did not list its accounts within "+strs.Span(whoamiTimeout)+".", nil)
	if err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("op could not list its accounts: %s", strs.Sentence(strs.Head(Scrub(out.Stderr), 200)))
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

// Who op signs in as, with the token given, otherwise the one of the environment or its signed in session. false when it is not signed in.
// op sees the allowed variables of the environment alone, as every op call does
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
	who := strs.Head(strings.ReplaceAll(strings.TrimSpace(out.Stdout), "\n", " "), 120)
	if who == "" {
		return "an unnamed account", true
	}
	return who, true
}
