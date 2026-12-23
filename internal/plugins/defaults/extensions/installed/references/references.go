// Package references exposes @-reference prefixes registered by profile extensions (such as @jira:PROJ-12).
// It handles expanding references into message context blocks, composer completion, and bare-word matching, starting stopped extensions on demand during expansion.
package references

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/references"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind is the extension protocol identifier for reference prefixes.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Reference{}) })

const (
	// Timeout limits for expanding a reference and fetching completions.
	expandLimit   = 30 * time.Second
	completeLimit = 3 * time.Second
)

// signs maps extension sign names to reference block markers, built on first use.
var signs = sync.OnceValue(func() map[string]string {
	return map[string]string{"file": references.SignFile, "folder": references.SignFolder, "git": references.SignGit,
		"page": references.SignPage}
})

type prefixes struct {
	host *extensions.Extensions
}

func Register(registry *references.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "reference prefix", Spec: &protocolv1.Reference{}}}})
	registry.Register(prefixes{host: kinds.Host()})
}

// Prefixes returns reference prefixes registered by initialized extensions for a profile, triggering background startup if none are initialized.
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

// prefix builds a references.Prefix handler from an extension registration.
func (p prefixes) prefix(e *extensions.Extension, item extensions.Item[*protocolv1.Reference]) references.Prefix {
	spec, title := item.Spec, e.Title()
	name := strings.ToLower(strings.TrimSpace(cmp.Or(spec.GetPrefix(), item.Key)))
	sign := cmp.Or(signs()[strings.ToLower(strings.TrimSpace(spec.GetSign()))], references.SignOther)
	needs := spec.GetNeeds()
	// Extension attachments come from external code and may contain secrets, so redact them like tool output.
	out := references.Prefix{Name: name, About: cmp.Or(spec.GetAbout(), "Provided by extension "+title), Example: spec.GetExample(),
		From: "extension " + e.Name, Bare: spec.GetBare(), Lines: spec.GetLines() && !spec.GetBare(), Redacts: true}
	out.Lacks = func(cfg *config.Config) string {
		if variable := extensions.Unset(cfg, needs); variable != "" {
			return fmt.Sprintf("%s must be set for extension %s. Set it in your keys file.", variable, title)
		}
		for _, guest := range p.host.Known(cfg.Profile()) {
			if guest.Extension().Name == e.Name {
				if held := guest.Held(); held != nil {
					return fmt.Sprintf("Extension %s stopped repeatedly and cannot attach references until restarted with /extensions restart %s: %s",
						title, e.Name, strs.Lower(strs.Full(held.Error())))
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
		if err := guest.Call(ctx, kind(), item.Key, request, &got, expandLimit); err != nil {
			return "", fmt.Errorf("Extension %s failed to attach reference: %s", title, strs.Lower(strs.Full(err.Error())))
		}
		text := strings.TrimSpace(got.GetText())
		if text == "" {
			return "", fmt.Errorf("Extension %s returned empty content for reference.", title)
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

// offers queries a running extension for completion or match suggestions without starting stopped extensions.
func (p prefixes) offers(ctx context.Context, ask references.Ask, extension, key, name string, request proto.Message) []references.Offer {
	guest, ok := p.host.Runs(ask.Config.Profile(), extension)
	if !ok {
		return nil
	}
	var got protocolv1.ReferenceOffers
	if guest.Ask(ctx, kind(), key, request, &got, completeLimit) != nil {
		return nil
	}
	offers := make([]references.Offer, 0, len(got.GetOffers()))
	for _, offer := range got.GetOffers() {
		offers = append(offers, references.Offer{Text: "@" + name + ":" + written(offer.GetValue()), Display: offer.GetDisplay(),
			Meta: offer.GetMeta()})
	}
	return offers
}

// written formats a reference target value, quoting it only if whitespace or punctuation requires it.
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

// fitted truncates reference text to fit within the token budget and appends a truncation notice.
func fitted(ask references.Ask, text string) string {
	tokens := ask.Tokens(text)
	if ask.Budget <= 0 || tokens <= ask.Budget {
		return text
	}
	runes := len([]rune(text))
	kept := strs.Head(text, max(runes*ask.Budget/tokens, 1))
	return kept + fmt.Sprintf("\n[Truncated to fit budget: %d of %d tokens.]", ask.Budget, tokens)
}
