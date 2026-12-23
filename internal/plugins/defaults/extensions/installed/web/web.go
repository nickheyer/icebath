// Package web registers web search and extraction backends provided by profile extensions.
package web

import (
	"cmp"
	"context"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/web"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// kind is the extension protocol identifier for web backends.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.WebBackend{}) })

type backends struct {
	host *extensions.Extensions
}

func Register(registry *web.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "web backend", Spec: &protocolv1.WebBackend{}, Private: true}}})
	registry.Register(backends{host: kinds.Host()})
}

// Backends returns web backends registered by enabled profile extensions.
func (b backends) Backends(cfg *config.Config) []web.Backend {
	var out []web.Backend
	for _, guest := range b.host.Guests(cfg) {
		for _, item := range extensions.Specs[protocolv1.WebBackend](guest) {
			out = append(out, backend(guest, item))
		}
	}
	return out
}

func backend(guest *extensions.Guest, item extensions.Item[*protocolv1.WebBackend]) web.Backend {
	spec := item.Spec
	name := strings.ToLower(strings.TrimSpace(cmp.Or(spec.GetName(), item.Key)))
	needs := spec.GetNeeds()
	out := web.Backend{Name: name, Title: cmp.Or(spec.GetTitle(), name), About: cmp.Or(spec.GetAbout(), "Provided by extension "+guest.Extension().Title()),
		Explicit: true, Ready: func(cfg *config.Config) bool { return cfg != nil && extensions.Unset(cfg, needs) == "" }}
	if spec.GetSearch() {
		out.Search = func(ctx context.Context, _ *config.Config, query string, limit int) (*web.Results, error) {
			var answer protocolv1.Hits
			if err := guest.Call(ctx, kind(), item.Key, &protocolv1.Search{Query: query, Limit: int32(limit)}, &answer, 0); err != nil {
				return nil, err
			}
			hits := make([]web.Hit, 0, len(answer.GetHits()))
			for i, hit := range answer.GetHits() {
				hits = append(hits, web.Hit{Title: hit.GetTitle(), URL: hit.GetUrl(), Description: hit.GetDescription(), Position: i + 1})
			}
			return web.Found(hits), nil
		}
	}
	if spec.GetExtract() {
		out.Extract = func(ctx context.Context, _ *config.Config, urls []string, format string) ([]*web.Page, error) {
			var answer protocolv1.Pages
			if err := guest.Call(ctx, kind(), item.Key, &protocolv1.Extract{Urls: urls, Format: format}, &answer, 0); err != nil {
				return nil, err
			}
			pages := make([]*web.Page, 0, len(answer.GetPages()))
			for _, page := range answer.GetPages() {
				pages = append(pages, &web.Page{URL: page.GetUrl(), Title: page.GetTitle(), Content: page.GetContent(), Error: page.GetError()})
			}
			return pages, nil
		}
	}
	return out
}
