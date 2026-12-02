// Package references reads the @ references a person writes in a message, such as @file:main.go or @diff, and attaches what each names for
// the model: the prefixes the plugins bring, the one expansion every message goes through before the model reads it, with its limits on
// how many a message holds and how much of the model's window what they attach may take, and the completion of what is typed after an @
package references

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	referencesconfig "github.com/nickheyer/icebath/v2/internal/references/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A reference of a message, as it was written
type Reference struct {
	// As it was written, such as @file:"my notes.md":3-9, the punctuation of the sentence after it left out
	Raw string
	// Prefix it was written with, lower case, such as file or diff
	Kind string
	// What follows the prefix, its quotes and escapes taken off and a line range left out; empty for a prefix that takes nothing
	Target string
	// First and last line of the range a reference names, 0 for none
	Start, End int
	// Where it starts and ends in the message, in bytes
	At, Ends int
}

// Where a message is expanded and for whom, which decides what its references may reach and how much they may attach
type Ask struct {
	// Settings of the profile the session runs on
	Config *config.Config
	// Session the message is for, empty for none
	Session string
	// Folder the session works in: what a path is read against and must lie in
	Folder string
	// Surface the person wrote on, such as tui, telegram or cron
	Surface string
	// The person wrote in a chat app, so what the message attaches is held to what that person may reach
	Chat bool
	// Asks the person to allow what a reference needs beyond the folder, such as a file outside it; nil where nobody can be asked
	Gate func(ctx context.Context, gate tools.Gate) error
	// Tokens the session's model takes in at once
	Window int
	// Tokens of a text as the session's model counts them, nil for the estimate
	Count func(text string) int
	// Most tokens one reference may attach inline, set by the expansion: a file larger is named by where it is
	Budget int
}

// Tokens of the text as the session's model counts them, estimated where it has no count
func (a Ask) Tokens(text string) int {
	if a.Count != nil {
		return a.Count(text)
	}
	return contexts.Tokens(text)
}

// A prefix a registrant brings: what a reference written with it attaches, and what completes it
type Prefix struct {
	// Word after the @, lower case letters, digits, dashes and underscores, starting with a letter, such as file
	Name string
	// What a reference with it attaches, a short phrase completion shows beside it: "A file of the folder"
	About string
	// The prefix written as a person types it, such as @git:5, which completion and help show; @name: or @name when empty
	Example string
	// What brings it, as a person reads it, such as icebath or the extension jira
	From string
	// Written alone, with no value after a colon, as @diff is
	Bare bool
	// Takes a line range after its value, as @file:main.go:10-20 does
	Lines bool
	// The block the reference attaches, made with Block, or an error saying in a sentence why it attaches nothing
	Expand func(ctx context.Context, ask Ask, ref Reference) (string, error)
	// Values that complete what is typed after the prefix, each offer's text the whole reference; nil for a prefix that completes none
	Complete func(ctx context.Context, ask Ask, typed string, limit int) []Offer
	// References a word typed after an @ with no prefix matches, such as the files of the folder whose names hold it; nil for none
	Matches func(ctx context.Context, ask Ask, typed string, limit int) []Offer
	// Why its references attach nothing for the profile of the settings and what to do about it, whole sentences in a person's words,
	// such as "git is not installed. Install git to attach diffs."; empty when they can, nil for a prefix that always can
	Lacks func(cfg *config.Config) string
}

// The prefix as a person types it
func (p Prefix) Written() string {
	switch {
	case p.Example != "":
		return p.Example
	case p.Bare:
		return "@" + p.Name
	}
	return "@" + p.Name + ":"
}

// One completion of what is typed after an @
type Offer struct {
	// Text that takes the place of the word typed, such as @file:src/main.go
	Text string
	// What the row shows, the text when empty
	Display string
	// What is shown beside it, such as a size or the subject of a commit
	Meta string
}

type Registrant interface {
	// Prefixes of the profile of the settings, read quickly, no I/O here
	Prefixes(cfg *config.Config) []Prefix
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *References
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins expand the references of a message and complete them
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

// The references of messages: the prefixes the plugins bring, and the one expansion every message goes through
type References struct {
	Registry
	// Hears what came of the references of each message expanded, nil while nothing does
	observe atomic.Pointer[func(Expanded)]
	// What came of the references of the messages expanded since icebath started
	mu     sync.Mutex
	counts Tally
}

// What came of the references of the messages expanded since icebath started
type Tally struct {
	// Messages that held references
	Messages int
	// References that attached something, and those that attached nothing
	Attached, Failed int
	// Messages not sent, as what their references attached took too much of the model's window
	Refused int
}

// What came of the references of the messages expanded since icebath started
func (h *References) Tally() Tally {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts
}

func New(cfg *config.Config) *References {
	referencesconfig.Register(cfg)
	h := &References{}
	h.Registry.host = h
	return h
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (h *References) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

// What came of the references of one message, as monitoring counts it
type Expanded struct {
	// Prefix of each reference that attached something, and of each that attached nothing
	Attached, Failed []string
	// The message was not sent, as what its references attached took more of the window than the settings let it
	Refused bool
	// Tokens what they attached took
	Tokens int
}

// Hands every message expanded from now on to observe, such as monitoring's count of them; observe never blocks
func (h *References) Observing(observe func(Expanded)) {
	h.observe.Store(&observe)
}

// Names a prefix is written with: a lower case letter, then lower case letters, digits, dashes and underscores
var named = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Prefixes a message of the profile of the settings reads, in the order they were registered: of two of one name the first, a prefix whose
// name is no such word or that expands nothing left out
func (h *References) Known(cfg *config.Config) []Prefix {
	known, _ := h.sorted(cfg)
	return known
}

// Prefixes a message reads and why each other one is not read, a sentence each
func (h *References) sorted(cfg *config.Config) ([]Prefix, []string) {
	var known, left []string
	var out []Prefix
	for _, prefix := range h.Prefixes(cfg) {
		from := cmp.Or(prefix.From, "a plugin")
		switch {
		case !named.MatchString(prefix.Name):
			left = append(left, fmt.Sprintf("The prefix %q of %s is not read, as a prefix is a lower case letter followed by lower case letters, "+
				"digits, dashes and underscores.", prefix.Name, from))
		case prefix.Expand == nil:
			left = append(left, fmt.Sprintf("The prefix @%s of %s is not read, as it attaches nothing.", prefix.Name, from))
		case slices.Contains(known, prefix.Name):
			taken := out[slices.Index(known, prefix.Name)]
			left = append(left, fmt.Sprintf("The prefix @%s of %s is not read, as %s brings it too and came first.", prefix.Name, from,
				cmp.Or(taken.From, "another plugin")))
		default:
			known = append(known, prefix.Name)
			out = append(out, prefix)
		}
	}
	return out, left
}

// Why each prefix a plugin brings is not read, a sentence each, none when every one is
func (h *References) Conflicts(cfg *config.Config) []string {
	_, left := h.sorted(cfg)
	return left
}

// The prefixes a message reads by name
func (h *References) index(cfg *config.Config) map[string]Prefix {
	known := map[string]Prefix{}
	for _, prefix := range h.Known(cfg) {
		known[prefix.Name] = prefix
	}
	return known
}

// Whether the text holds a reference a message of the profile expands, read without I/O
func (h *References) Holds(cfg *config.Config, text string) bool {
	return strings.Contains(text, "@") && cfg.GetBool(referencesconfig.Enabled) && len(Parse(text, h.index(cfg))) > 0
}

// The text without its references that name something after a colon, such as @file:main.go, for what reads what a message is about, such
// as its title; a bare one such as @diff stays a word of it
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

// Spaces and tabs in a row, which a reference taken out of a sentence leaves
var spaces = regexp.MustCompile(`[ \t]{2,}`)

// Marks the blocks of what references attach start with, by what they hold
const (
	SignFile   = "📄"
	SignFolder = "📁"
	SignGit    = "🧾"
	SignPage   = "🌐"
	SignOther  = "📌"
	SignOnDisk = "📎"
)

// Block of what a reference attaches as the model reads it: the mark, the heading with the tokens the text takes, then the text
func Block(ask Ask, sign, heading, text string) string {
	return fmt.Sprintf("%s %s (%d tokens)\n%s", sign, heading, ask.Tokens(text), text)
}

// What one reference of a message attached, or why it attached nothing
type Attachment struct {
	// The reference as it was written
	Raw  string
	Kind string
	// Tokens of what it attached, 0 for one that attached nothing
	Tokens int
	// Why it attached nothing, a sentence; empty for one that attached
	Failure string
}

// What the references of a message attach for the model
type Expansion struct {
	// What goes after the message for the model: the warnings of its references, then the blocks they attached; empty for a message
	// whose references attached nothing and raised nothing, or one with none
	Added string
	// Each reference in the order written, what it attached or why it attached nothing
	Attached []Attachment
	// Tokens of what was attached
	Tokens int
	// What was attached takes more of the model's window than the share the settings warn at, a sentence; empty when it does not
	Warning string
	// What was attached takes more of the model's window than the share the settings refuse at, so the message is not sent, a sentence
	// saying so; nothing is attached then
	Refused string
}

// The message for the model: the text it is sent with what its references attached after it
func (e Expansion) Text(message string) string {
	if e.Added == "" {
		return message
	}
	return strings.TrimSpace(message + "\n\n" + e.Added)
}

// Failures of the references that attached nothing, each the reference and why
func (e Expansion) Failures() []string {
	var out []string
	for _, attached := range e.Attached {
		if attached.Failure != "" {
			out = append(out, attached.Raw+": "+attached.Failure)
		}
	}
	return out
}

// Headings of the parts of a message's text that hold what its references raised and what they attached
const (
	warningsHeading = "--- Context Warnings ---"
	attachedHeading = "--- Attached Context ---"
)

// What the references of the message as the person wrote it attach, each expanded at the same time as the others, the first ones the
// settings allow alone: every block made with the session's budget, every failure said for the model and kept for the person, and nothing
// at all once what they attach takes more of the window than the share the settings refuse at
func (h *References) Expand(ctx context.Context, ask Ask, written string) Expansion {
	cfg := ask.Config
	if cfg == nil || !cfg.GetBool(referencesconfig.Enabled) || !strings.Contains(written, "@") {
		return Expansion{}
	}
	found := Parse(written, h.index(cfg))
	if len(found) == 0 {
		return Expansion{}
	}
	// A reference written twice attaches once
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
			out.Attached[i].Failure = "People in chat apps can't attach with @ here, as References in chat apps is off in /settings references."
		case i >= most:
			out.Attached[i].Failure = fmt.Sprintf("A message attaches %s at most, and this one holds %d.", strs.Count(most, "reference"), len(refs))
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
		out.Refused = fmt.Sprintf("What the references of the message attach takes %s tokens, %s of the model's window of %s, more than the %s "+
			"a message may attach, so the message was not sent. Attach less, such as a few lines with @file:path:10-80, or raise Refuse at "+
			"share in /settings references.", strs.Thousands(out.Tokens), part(out.Tokens), strs.Thousands(window), part(refuse))
		said.Refused, said.Attached, said.Failed = true, nil, append(said.Failed, said.Attached...)
		for i := range out.Attached {
			if out.Attached[i].Failure == "" {
				out.Attached[i].Tokens = 0
				out.Attached[i].Failure = "Not sent, as what the references of the message attach takes more of the model's window than a " +
					"message may."
			}
		}
		h.told(said)
		return out
	case out.Tokens > warn:
		out.Warning = fmt.Sprintf("What the references of the message attach takes %s tokens, %s of the model's window of %s, more than "+
			"the %s at which icebath warns.", strs.Thousands(out.Tokens), part(out.Tokens), strs.Thousands(window), part(warn))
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

// Share of the model's window a setting names, within 0 and 1
func share(cfg *config.Config, key string) float64 {
	return min(max(cast.ToFloat64(cfg.Get(key)), 0), 1)
}

// Block one reference attaches, a panic of its prefix said as a failure
func expand(ctx context.Context, ask Ask, prefix Prefix, ref Reference) (block string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			block, err = "", fmt.Errorf("What brings @%s failed while it read the reference: %v", ref.Kind, recovered)
		}
	}()
	if prefix.Expand == nil {
		return "", fmt.Errorf("Nothing attaches @%s references here.", ref.Kind)
	}
	if prefix.Lacks != nil {
		if lacks := prefix.Lacks(ask.Config); lacks != "" {
			return "", fmt.Errorf("It attaches nothing here, as %s", strs.Lower(strs.Sentence(lacks)))
		}
	}
	if ref.Start > 0 && ref.End < ref.Start {
		return "", fmt.Errorf("Its line range ends at line %d, before it starts at line %d.", ref.End, ref.Start)
	}
	return prefix.Expand(ctx, ask, ref)
}

// Counts what came of a message's references and tells monitoring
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

// What a word typed after an @ completes to, at most limit: the prefixes it starts, and with a word long enough the references it matches
// with no prefix, such as files whose names hold it; once a prefix is typed with its colon, the values it completes
func (h *References) Complete(ctx context.Context, ask Ask, word string, limit int) []Offer {
	typed, ok := strings.CutPrefix(word, "@")
	if !ok || ask.Config == nil || !ask.Config.GetBool(referencesconfig.Enabled) || limit <= 0 {
		return nil
	}
	known := h.Known(ask.Config)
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
	// A word of two letters or more is also looked for among what the prefixes match with none
	if len([]rune(typed)) >= 2 {
		for _, prefix := range known {
			if prefix.Matches != nil && len(out) < limit {
				out = append(out, prefix.Matches(ctx, ask, typed, limit-len(out))...)
			}
		}
	}
	return capped(out, limit)
}

// The first limit offers
func capped(offers []Offer, limit int) []Offer {
	return offers[:min(len(offers), limit)]
}
