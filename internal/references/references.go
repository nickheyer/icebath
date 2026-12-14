// Package references parses and expands @ references (such as @file:main.go or @diff) in user messages.
package references

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	referencesconfig "github.com/nickheyer/icebath/v2/internal/references/config"
	"github.com/nickheyer/icebath/v2/internal/references/preview"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reference represents a parsed @ reference from a message.
type Reference struct {
	// Original source text (e.g., @file:"my notes.md":3-9), excluding trailing sentence punctuation.
	Raw string
	// Lowercase prefix name (e.g., "file" or "diff").
	Kind string
	// Unquoted, unescaped target string without line ranges; empty for bare prefixes.
	Target string
	// Optional 1-based line range bounds (0 when omitted).
	Start, End int
	// Byte offsets [At, Ends) in the source message.
	At, Ends int
}

// Ask describes the execution context for expanding or completing @ references.
type Ask struct {
	// Profile configuration.
	Config *config.Config
	// Session ID, or empty if unassociated.
	Session string
	// Working directory for the session; relative paths resolve within it.
	Folder string
	// Client surface name (e.g., terminal, telegram, or cron).
	Surface string
	// True when the message originates from a chat app, enforcing chat-app access restrictions.
	Chat bool
	// Interactive approval callback for paths outside Folder; nil when unattended.
	Gate func(ctx context.Context, gate tools.Gate) error
	// Model context window size in tokens.
	Window int
	// Token counter for the active model, or nil to use the default estimator.
	Count func(text string) int
	// Maximum tokens allowed per inline attachment, populated during Expand.
	Budget int
}

// Tokens returns the token count of text using Ask.Count or the default estimator.
func (a Ask) Tokens(text string) int {
	if a.Count != nil {
		return a.Count(text)
	}
	return contexts.EstimateText(text)
}

// Prefix defines an @ reference handler and its autocomplete behavior.
type Prefix struct {
	// Identifier after '@' (lowercase letter followed by lowercase letters, digits, dashes, or underscores).
	Name string
	// Short description shown in autocomplete menus (e.g., "A file in the workspace").
	About string
	// Example syntax shown in autocomplete and help (defaults to @name: or @name).
	Example string
	// Source providing this prefix (e.g., "icebath" or an extension name).
	From string
	// True for argumentless prefixes such as @diff.
	Bare bool
	// True if the prefix accepts trailing :start or :start-end line ranges.
	Lines bool
	// Expands the reference into a formatted block (via Block) or returns a user-facing error.
	Expand func(ctx context.Context, ask Ask, ref Reference) (string, error)
	// Returns autocomplete offers for text typed after "@prefix:", or nil if unsupported.
	Complete func(ctx context.Context, ask Ask, typed string, limit int) []Offer
	// Returns unprefixed autocomplete offers for "@typed" (e.g., workspace files), or nil.
	Matches func(ctx context.Context, ask Ask, typed string, limit int) []Offer
	// Returns a user-facing reason and remediation if the prefix is unavailable in cfg, or empty/nil when available.
	Lacks func(cfg *config.Config) string
}

// Written returns the user-facing syntax example for this prefix.
func (p Prefix) Written() string {
	switch {
	case p.Example != "":
		return p.Example
	case p.Bare:
		return "@" + p.Name
	}
	return "@" + p.Name + ":"
}

// Offer represents a single @ autocomplete suggestion.
type Offer struct {
	// Replacement text inserted on selection (e.g., "@file:src/main.go").
	Text string
	// Primary display label (defaults to Text when empty).
	Display string
	// Secondary metadata shown beside the label (e.g., file size or commit subject).
	Meta string
}

type Registrant interface {
	// Prefixes returns reference prefixes configured for cfg without performing I/O.
	Prefixes(cfg *config.Config) []Prefix
}

type Registry struct {
	registrants []Registrant
	// Enclosing References host; nil on the root host.
	host *References
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the enclosing References host for plugin expansions and completions.
func (r *Registry) Host() *References {
	return r.host
}

func (r *Registry) Prefixes(cfg *config.Config) []Prefix {
	var out []Prefix
	for _, registrant := range r.registrants {
		out = append(out, registrant.Prefixes(cfg)...)
	}
	return out
}

// References manages registered @ reference prefixes and expands references in messages.
type References struct {
	Registry
	// Optional non-blocking observer notified after each message expansion.
	observe atomic.Pointer[func(Expanded)]
	// Cumulative expansion counters since startup.
	mu     sync.Mutex
	counts Tally
	// Pull request and issue link previews, shared by @pr, @linear and the preview RPCs.
	previews *preview.Previews
}

// Tally stores cumulative @ reference expansion counters since startup.
type Tally struct {
	// Messages containing at least one @ reference.
	Messages int
	// Individual references that succeeded or failed to attach.
	Attached, Failed int
	// Messages rejected because attachments exceeded the context budget.
	Refused int
}

// Tally returns a snapshot of expansion counters since startup.
func (h *References) Tally() Tally {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts
}

func New(cfg *config.Config) *References {
	referencesconfig.Register(cfg)
	h := &References{previews: preview.New()}
	h.Registry.host = h
	h.Register(links{previews: h.previews})
	return h
}

// Previews returns the pull request and issue link previews.
func (h *References) Previews() *preview.Previews {
	return h.previews
}

// Register adds a registrant and links nested registries to this host.
func (h *References) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

// Expanded reports per-message reference expansion outcomes for monitoring.
type Expanded struct {
	// Prefix names of attached and failed references.
	Attached, Failed []string
	// True if the message was rejected for exceeding the attachment budget.
	Refused bool
	// Total tokens attached.
	Tokens int
}

// Observing registers a non-blocking callback invoked after each message expansion.
func (h *References) Observing(observe func(Expanded)) {
	h.observe.Store(&observe)
}

// Valid prefix name pattern: lowercase letter followed by lowercase letters, digits, dashes, or underscores.
var named = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Known returns active prefixes for cfg in registration order, skipping invalid or duplicate names.
func (h *References) Known(cfg *config.Config) []Prefix {
	known, _ := h.sorted(cfg)
	return known
}

// sorted returns active prefixes and conflict descriptions for ignored prefixes.
func (h *References) sorted(cfg *config.Config) ([]Prefix, []string) {
	var known, left []string
	var out []Prefix
	for _, prefix := range h.Prefixes(cfg) {
		from := cmp.Or(prefix.From, "a plugin")
		switch {
		case !named.MatchString(prefix.Name):
			left = append(left, fmt.Sprintf("Prefix %q from %s was ignored: prefix names must start with a lowercase letter and contain only lowercase letters, "+
				"digits, dashes, and underscores.", prefix.Name, from))
		case prefix.Expand == nil:
			left = append(left, fmt.Sprintf("Prefix @%s from %s was ignored: it has no expansion handler.", prefix.Name, from))
		case slices.Contains(known, prefix.Name):
			taken := out[slices.Index(known, prefix.Name)]
			left = append(left, fmt.Sprintf("Prefix @%s from %s was ignored because %s registered it first.", prefix.Name, from,
				cmp.Or(taken.From, "another plugin")))
		default:
			known = append(known, prefix.Name)
			out = append(out, prefix)
		}
	}
	return out, left
}

// Conflicts returns reasons why any registered prefixes were ignored.
func (h *References) Conflicts(cfg *config.Config) []string {
	_, left := h.sorted(cfg)
	return left
}

// index maps active prefix names to their definitions.
func (h *References) index(cfg *config.Config) map[string]Prefix {
	known := map[string]Prefix{}
	for _, prefix := range h.Known(cfg) {
		known[prefix.Name] = prefix
	}
	return known
}

// Holds reports whether text contains any expandable @ reference without performing I/O.
func (h *References) Holds(cfg *config.Config, text string) bool {
	return strings.Contains(text, "@") && cfg.GetBool(referencesconfig.Enabled) && len(Parse(text, h.index(cfg))) > 0
}

// Stripped removes parameterized @ references (such as @file:main.go) from text while keeping bare references like @diff.
func (h *References) Stripped(cfg *config.Config, text string) string {
	if cfg == nil || !strings.Contains(text, "@") {
		return text
	}
	known := h.index(cfg)
	var out strings.Builder
	last := 0
	for _, ref := range Parse(text, known) {
		if known[ref.Kind].Bare {
			continue
		}
		out.WriteString(text[last:ref.At])
		last = ref.Ends
	}
	out.WriteString(text[last:])
	return strings.TrimSpace(spaces.ReplaceAllString(out.String(), " "))
}

// Collapses consecutive spaces and tabs left behind after stripping references.
var spaces = regexp.MustCompile(`[ \t]{2,}`)

// Block icon markers grouped by attachment type.
const (
	SignFile   = "📄"
	SignFolder = "📁"
	SignGit    = "🧾"
	SignPage   = "🌐"
	SignOther  = "📌"
	SignOnDisk = "📎"
)

// Block formats an expanded attachment block with its icon, heading, token count, and content.
func Block(ask Ask, sign, heading, text string) string {
	return fmt.Sprintf("%s %s (%d tokens)\n%s", sign, heading, ask.Tokens(text), text)
}

// Attachment records the expansion outcome for a single @ reference.
type Attachment struct {
	// Original reference text.
	Raw  string
	Kind string
	// Attached token count (0 on failure).
	Tokens int
	// Error description on failure, or empty if attached.
	Failure string
}

// Expansion contains the combined result of expanding all @ references in a message.
type Expansion struct {
	// Formatted warnings and attachment blocks appended to the model prompt; empty if nothing attached or failed.
	Added string
	// Per-reference outcomes in source order.
	Attached []Attachment
	// Total tokens attached.
	Tokens int
	// Warning message if attachments exceed the warn threshold; empty otherwise.
	Warning string
	// Rejection message if attachments exceed the refuse limit (nothing is attached).
	Refused string
}

// Text returns message followed by any expanded warnings and attached context.
func (e Expansion) Text(message string) string {
	if e.Added == "" {
		return message
	}
	return strings.TrimSpace(message + "\n\n" + e.Added)
}

// Failures returns formatted error strings for references that failed to expand.
func (e Expansion) Failures() []string {
	var out []string
	for _, attached := range e.Attached {
		if attached.Failure != "" {
			out = append(out, attached.Raw+": "+attached.Failure)
		}
	}
	return out
}

// Section headings inserted into expanded prompt context.
const (
	warningsHeading = "--- Context Warnings ---"
	attachedHeading = "--- Attached Context ---"
)

// Expand concurrently expands unique @ references in written within configured count and context-budget limits.
func (h *References) Expand(ctx context.Context, ask Ask, written string) Expansion {
	cfg := ask.Config
	if cfg == nil || !cfg.GetBool(referencesconfig.Enabled) || !strings.Contains(written, "@") {
		return Expansion{}
	}
	found := Parse(written, h.index(cfg))
	if len(found) == 0 {
		return Expansion{}
	}
	// Deduplicate repeated references.
	var refs []Reference
	for _, ref := range found {
		if !slices.ContainsFunc(refs, func(had Reference) bool {
			return had.Kind == ref.Kind && had.Target == ref.Target && had.Start == ref.Start && had.End == ref.End
		}) {
			refs = append(refs, ref)
		}
	}
	window := max(ask.Window, 1)
	refuse := max(int(float64(window)*share(cfg, referencesconfig.RefuseShare)), 1)
	warn := max(int(float64(window)*share(cfg, referencesconfig.WarnShare)), 1)
	ask.Budget = refuse
	most := max(cfg.GetInt(referencesconfig.Max), 1)
	known := h.index(cfg)
	out := Expansion{Attached: make([]Attachment, len(refs))}
	blocks := make([]string, len(refs))
	var wg sync.WaitGroup
	for i, ref := range refs {
		out.Attached[i] = Attachment{Raw: ref.Raw, Kind: ref.Kind}
		switch {
		case ask.Chat && !cfg.GetBool(referencesconfig.Chats):
			out.Attached[i].Failure = "Chat app users cannot attach @ references while In chat apps is disabled in /settings references."
		case i >= most:
			out.Attached[i].Failure = fmt.Sprintf("Messages can attach at most %s, and this message has %d.", strs.Count(most, "reference"), len(refs))
		default:
			wg.Go(func() {
				block, err := expand(ctx, ask, known[ref.Kind], ref)
				if err != nil {
					out.Attached[i].Failure = strs.Full(err.Error())
					return
				}
				blocks[i] = block
			})
		}
	}
	wg.Wait()
	var warnings, attached []string
	for i, block := range blocks {
		if failure := out.Attached[i].Failure; failure != "" {
			warnings = append(warnings, "- "+out.Attached[i].Raw+": "+failure)
			continue
		}
		if block == "" {
			continue
		}
		tokens := ask.Tokens(block)
		out.Attached[i].Tokens = tokens
		out.Tokens += tokens
		attached = append(attached, block)
	}
	said := Expanded{Tokens: out.Tokens}
	for _, one := range out.Attached {
		if one.Failure != "" {
			said.Failed = append(said.Failed, one.Kind)
		} else if one.Tokens > 0 {
			said.Attached = append(said.Attached, one.Kind)
		}
	}
	part := func(tokens int) string {
		return fmt.Sprintf("%d%%", tokens*100/window)
	}
	switch {
	case out.Tokens > refuse:
		out.Refused = fmt.Sprintf("Message references attach %s tokens (%s of the %s model context window), exceeding the %s "+
			"limit, so the message was not sent. Attach less (for example, line ranges via @file:path:10-80) or raise Attachment "+
			"limit in /settings references.", strs.Thousands(out.Tokens), part(out.Tokens), strs.Thousands(window), part(refuse))
		said.Refused, said.Attached, said.Failed = true, nil, append(said.Failed, said.Attached...)
		for i := range out.Attached {
			if out.Attached[i].Failure == "" {
				out.Attached[i].Tokens = 0
				out.Attached[i].Failure = "Not sent because message references exceeded the attachment limit."
			}
		}
		h.told(said)
		return out
	case out.Tokens > warn:
		out.Warning = fmt.Sprintf("Message references attach %s tokens (%s of the %s model context window), exceeding "+
			"the %s warning threshold.", strs.Thousands(out.Tokens), part(out.Tokens), strs.Thousands(window), part(warn))
		warnings = append(warnings, "- "+out.Warning)
	}
	var parts []string
	if len(warnings) > 0 {
		parts = append(parts, warningsHeading+"\n"+strings.Join(warnings, "\n"))
	}
	if len(attached) > 0 {
		parts = append(parts, attachedHeading+"\n\n"+strings.Join(attached, "\n\n"))
	}
	out.Added = strings.Join(parts, "\n\n")
	h.told(said)
	return out
}

// share reads a context-fraction setting clamped to [0, 1].
func share(cfg *config.Config, key string) float64 {
	return min(max(cast.ToFloat64(cfg.Get(key)), 0), 1)
}

// hostPrefixes lists built-in @ reference prefixes that read files or git state directly from the server host filesystem.
var hostPrefixes = map[string]bool{"file": true, "folder": true, "diff": true, "staged": true, "git": true}

// hostShellStartupFiles lists shell startup files in a user's home directory that must never be attached via @file:.
var hostShellStartupFiles = []string{".bashrc", ".zshrc", ".profile", ".bash_profile", ".zprofile", ".zshenv", ".zlogin", ".bash_login"}

// hostRefusal returns an error message when cfg runs in a hosted or non-local sandbox where host filesystem @ references must not read server files.
func hostRefusal(cfg *config.Config, kind string) string {
	if cfg == nil || !hostPrefixes[kind] {
		return ""
	}
	if tools.HostedProfile(cfg) {
		return "The @" + kind + " reference reads files on the server computer, which is not available for a hosted profile."
	}
	if backend := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend))); backend != "" && backend != "local" {
		return "The @" + kind + " reference reads files on the server computer, while this profile runs commands in the " + backend +
			" sandbox. Read files inside the sandbox with read_file or terminal instead."
	}
	return ""
}

// expand runs a prefix handler and converts panics into errors.
func expand(ctx context.Context, ask Ask, prefix Prefix, ref Reference) (block string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			block, err = "", fmt.Errorf("The @%s prefix panicked while reading the reference: %v", ref.Kind, recovered)
		}
	}()
	if prefix.Expand == nil {
		return "", fmt.Errorf("No handler is available for @%s references.", ref.Kind)
	}
	if refusal := hostRefusal(ask.Config, ref.Kind); refusal != "" {
		return "", fmt.Errorf("Unavailable: %s", strs.Lower(strs.Sentence(refusal)))
	}
	if prefix.Lacks != nil {
		if lacks := prefix.Lacks(ask.Config); lacks != "" {
			return "", fmt.Errorf("Unavailable: %s", strs.Lower(strs.Sentence(lacks)))
		}
	}
	if ref.Start > 0 && ref.End < ref.Start {
		return "", fmt.Errorf("Line range end (%d) precedes start (%d).", ref.End, ref.Start)
	}
	resolvedFile := ""
	if ref.Kind == "file" && ask.Config != nil {
		named := fsx.ExpandHome(strings.TrimSpace(ref.Target))
		if named != "" {
			if !filepath.IsAbs(named) && ask.Folder != "" {
				named = filepath.Join(ask.Folder, named)
			}
			resolvedFile = fsx.Resolved(named)
			for _, home := range referenceHomes(ask.Config) {
				for _, startup := range hostShellStartupFiles {
					if fsx.Fold(resolvedFile) == fsx.Fold(fsx.Resolved(filepath.Join(home, startup))) {
						return "", fmt.Errorf("%s is a shell startup file and cannot be attached.", startup)
					}
				}
			}
		}
	}
	block, err = prefix.Expand(ctx, ask, ref)
	if err != nil || block == "" || ask.Config == nil {
		return block, err
	}
	if ref.Kind == "file" || ref.Kind == "diff" || ref.Kind == "staged" || ref.Kind == "git" {
		secret := false
		if resolvedFile != "" {
			dirs := []string{fsx.Resolved(ask.Config.ProfileDir(ask.Config.Profile())), fsx.Resolved(ask.Config.Dir())}
			secret = redact.SecretFile(resolvedFile, dirs, fsx.Within) || ask.Config.Secrets().Marked(resolvedFile)
		}
		if secret || ask.Config.GetBool(toolsconfig.RedactSecrets) {
			block = redact.Filled(ask.Config.Profile(), redact.File(block, secret))
		}
	}
	return block, nil
}

func referenceHomes(cfg *config.Config) []string {
	var homes []string
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		homes = append(homes, filepath.Clean(h))
	}
	if h := strings.TrimSpace(cfg.Getenv("HOME")); h != "" && filepath.IsAbs(h) && !slices.Contains(homes, filepath.Clean(h)) {
		homes = append(homes, filepath.Clean(h))
	}
	return homes
}

// told updates aggregate reference counters and notifies the observer.
func (h *References) told(said Expanded) {
	h.mu.Lock()
	h.counts.Messages++
	h.counts.Attached += len(said.Attached)
	h.counts.Failed += len(said.Failed)
	if said.Refused {
		h.counts.Refused++
	}
	h.mu.Unlock()
	if observe := h.observe.Load(); observe != nil {
		(*observe)(said)
	}
}

// Complete returns up to limit autocomplete offers for the word after '@'.
func (h *References) Complete(ctx context.Context, ask Ask, word string, limit int) []Offer {
	typed, ok := strings.CutPrefix(word, "@")
	if !ok || ask.Config == nil || !ask.Config.GetBool(referencesconfig.Enabled) || limit <= 0 {
		return nil
	}
	known := slices.DeleteFunc(h.Known(ask.Config), func(p Prefix) bool { return hostRefusal(ask.Config, p.Name) != "" })
	if name, value, prefixed := strings.Cut(typed, ":"); prefixed {
		for _, prefix := range known {
			if prefix.Name == strings.ToLower(name) && !prefix.Bare && prefix.Complete != nil {
				return capped(prefix.Complete(ctx, ask, value, limit), limit)
			}
		}
		return nil
	}
	var out []Offer
	lower := strings.ToLower(typed)
	for _, prefix := range known {
		written := prefix.Written()
		if strings.HasPrefix(prefix.Name, lower) && (written != word || !prefix.Bare) {
			text := "@" + prefix.Name
			if !prefix.Bare {
				text += ":"
			}
			out = append(out, Offer{Text: text, Display: written, Meta: prefix.About})
		}
	}
	// Include unprefixed matches (e.g., workspace files) once at least two characters are typed.
	if len([]rune(typed)) >= 2 {
		for _, prefix := range known {
			if prefix.Matches != nil && len(out) < limit {
				out = append(out, prefix.Matches(ctx, ask, typed, limit-len(out))...)
			}
		}
	}
	return capped(out, limit)
}

// capped slices offers to at most limit entries.
func capped(offers []Offer, limit int) []Offer {
	return offers[:min(len(offers), limit)]
}
