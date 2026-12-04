// Prefixes of @ references the code of the extensions of a session's profile brings, such as @jira:PROJ-12: what each attaches, the values
// that complete it in the composer and the references a word typed with no prefix matches. They are listed from the extensions the host
// made for the profile, so listing starts nothing. A reference of one whose code stopped starts it again, so a message waiting to be
// expanded loses nothing but what the extension can't give, which is said in words
package references

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/references"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the reference prefixes of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.Reference{})

const (
	// Longest an extension may take to attach what a reference names, and to complete or match a value being typed
	expandLimit   = 30 * time.Second
	completeLimit = 3 * time.Second
)

// Marks of the blocks a prefix of an extension may say it attaches, by the word it says it with
var signs = map[string]string{"file": references.SignFile, "folder": references.SignFolder, "git": references.SignGit,
	"page": references.SignPage}

type prefixes struct {
	host *extensions.Extensions
}

func Register(registry *references.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "reference prefix", Spec: &protocolv1.Reference{}}}})
	registry.Register(prefixes{host: kinds.Host()})
}

// Prefixes the extensions the host made for the profile registered, running or stopped, in the order of their extensions' names. A profile
// none of whose extensions was made yet has them started behind the caller, so the next look finds their prefixes
func (p prefixes) Prefixes(cfg *config.Config) []references.Prefix {
	guests := p.host.Known(cfg.Profile())
	if len(guests) == 0 {
		p.host.Go(func() { p.host.Guests(cfg) })
		return nil
	}
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []references.Prefix
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.Reference](guest) {
			out = append(out, p.prefix(guest.Extension(), item))
		}
	}
	return out
}

// The prefix one registration of an extension brings: what it attaches asked of the extension and held to the budget of one reference, its
// block marked as the extension says, the values that complete it and the references a word matches where the extension offers them, and
// what it lacks to attach anything
func (p prefixes) prefix(e *extensions.Extension, item extensions.Item[*protocolv1.Reference]) references.Prefix {
	spec, title := item.Spec, e.Title()
	name := strings.ToLower(strings.TrimSpace(cmp.Or(spec.GetPrefix(), item.Key)))
	sign := cmp.Or(signs[strings.ToLower(strings.TrimSpace(spec.GetSign()))], references.SignOther)
	needs := spec.GetNeeds()
	out := references.Prefix{Name: name, About: cmp.Or(spec.GetAbout(), "From the extension "+title), Example: spec.GetExample(),
		From: "the extension " + title, Bare: spec.GetBare(), Lines: spec.GetLines() && !spec.GetBare()}
	out.Lacks = func(cfg *config.Config) string {
		if variable := extensions.Unset(cfg, needs); variable != "" {
			return fmt.Sprintf("It needs %s set, which the extension %s reads. Set it in /settings.", variable, title)
		}
		for _, guest := range p.host.Known(cfg.Profile()) {
			if guest.Extension().Name == e.Name {
				if held := guest.Held(); held != nil {
					return fmt.Sprintf("The extension %s stopped too often, so it attaches nothing until you start it again in /extensions: %s",
						title, strs.Lower(strs.Full(held.Error())))
				}
			}
		}
		return ""
	}
	out.Expand = func(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
		guest, err := p.host.Up(ask.Config, e.Name)
		if err != nil {
			return "", err
		}
		var got protocolv1.Text
		request := &protocolv1.ReferenceExpand{Value: ref.Target, Session: ask.Session, Cwd: ask.Folder, Surface: ask.Surface, Raw: ref.Raw,
			Start: int32(ref.Start), End: int32(ref.End), Chat: ask.Chat, Window: int32(ask.Window), Budget: int32(ask.Budget)}
		if err := guest.Call(ctx, kind, item.Key, request, &got, expandLimit); err != nil {
			return "", fmt.Errorf("The extension %s could not attach it: %s", title, strs.Lower(strs.Full(err.Error())))
		}
		text := strings.TrimSpace(got.GetText())
		if text == "" {
			return "", fmt.Errorf("The extension %s gave nothing for it.", title)
		}
		return references.Block(ask, sign, ref.Raw, fitted(ask, text)), nil
	}
	if spec.GetComplete() && !spec.GetBare() {
		out.Complete = func(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
			request := &protocolv1.ReferenceComplete{Typed: typed, Cwd: ask.Folder, Limit: int32(limit), Session: ask.Session, Chat: ask.Chat}
			return p.offers(ctx, ask, e.Name, item.Key, name, request)
		}
	}
	if spec.GetMatches() && !spec.GetBare() {
		out.Matches = func(ctx context.Context, ask references.Ask, typed string, limit int) []references.Offer {
			request := &protocolv1.ReferenceMatch{Typed: typed, Cwd: ask.Folder, Limit: int32(limit), Session: ask.Session, Chat: ask.Chat}
			return p.offers(ctx, ask, e.Name, item.Key, name, request)
		}
	}
	return out
}

// Offers the extension answers a request of completion with, each the whole reference with its value written as the message reads it
// back. None when its code does not run or does not answer in time, as completion never waits on a start
func (p prefixes) offers(ctx context.Context, ask references.Ask, extension, key, name string, request proto.Message) []references.Offer {
	guest, ok := p.host.Runs(ask.Config.Profile(), extension)
	if !ok {
		return nil
	}
	var got protocolv1.ReferenceOffers
	if guest.Ask(ctx, kind, key, request, &got, completeLimit) != nil {
		return nil
	}
	offers := make([]references.Offer, 0, len(got.GetOffers()))
	for _, offer := range got.GetOffers() {
		offers = append(offers, references.Offer{Text: "@" + name + ":" + written(offer.GetValue()), Display: offer.GetDisplay(),
			Meta: offer.GetMeta()})
	}
	return offers
}

// The value as a message writes it after its prefix: bare when the parser reads it back whole, otherwise between the first quote mark it
// holds none of
func written(value string) string {
	if value != "" && !strings.ContainsFunc(value, unicode.IsSpace) && !strings.ContainsAny(value[:1], "`\"'") &&
		strings.TrimRight(value, ",.;!?)]}") == value {
		return value
	}
	for _, mark := range []string{`"`, "`", "'"} {
		if !strings.Contains(value, mark) {
			return mark + value + mark
		}
	}
	return value
}

// The text held to the most tokens one reference may attach, cut where it runs over with a line saying so
func fitted(ask references.Ask, text string) string {
	tokens := ask.Tokens(text)
	if ask.Budget <= 0 || tokens <= ask.Budget {
		return text
	}
	runes := len([]rune(text))
	kept := strs.Head(text, max(runes*ask.Budget/tokens, 1))
	return kept + fmt.Sprintf("\n[Cut to fit the message: about %d of %d tokens attached.]", ask.Budget, tokens)
}
