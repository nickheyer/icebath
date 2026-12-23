package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Capability represents a web backend operation.
type Capability string

const (
	Searching Capability = "search"
	Reading   Capability = "extract"
)

// Hit is a single web search result.
type Hit struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Position    int    `json:"position"`
}

// Results is the search response returned to the model.
type Results struct {
	Success bool   `json:"success"`
	Data    *Data  `json:"data,omitempty"`
	Error   string `json:"error,omitempty"`
}

type Data struct {
	Web []Hit `json:"web"`
	// Free backend that served the search via failover
	ServedBy string `json:"served_by,omitempty"`
	// Configured backend that failed before free-tier rescue succeeded
	RescuedFrom string `json:"rescued_from,omitempty"`
	// Error from the primary backend explaining why rescue ran
	BackendError string `json:"backend_error,omitempty"`
}

func Found(hits []Hit) *Results {
	return &Results{Success: true, Data: &Data{Web: append([]Hit{}, hits...)}}
}

func Failed(message string) *Results {
	return &Results{Error: message}
}

// Clone returns a deep copy of r.
func (r *Results) Clone() *Results {
	out := *r
	if r.Data != nil {
		data := *r.Data
		data.Web = slices.Clone(r.Data.Web)
		out.Data = &data
	}
	return &out
}

// data initializes r.Data if nil and returns it.
func (r *Results) data() *Data {
	if r.Data == nil {
		r.Data = &Data{Web: []Hit{}}
	}
	return r.Data
}

// Page represents an extracted web page or extraction failure.
type Page struct {
	URL     string
	Title   string
	Content string
	Error   string
	// Original requested URL when URL reflects a redirect destination
	Source string
	// Matching blocklist rule if rejected by website policy
	Blocked *Block
	// File holding the whole page, named as the session's tools read it, when Content keeps only part of it
	Stored string
}

func Document(url, title, content string) *Page {
	return &Page{URL: url, Title: title, Content: content}
}

func Unread(url, message string) *Page {
	return &Page{URL: url, Error: message}
}

// Unreadable builds failed Page entries sharing message for every URL.
func Unreadable(urls []string, message string) []*Page {
	pages := make([]*Page, len(urls))
	for i, url := range urls {
		pages[i] = Unread(url, message)
	}
	return pages
}

// Plan describes a selectable usage tier for a backend.
type Plan struct {
	Title string
	// Short summary badge (for example "free · no key")
	Badge string
	About string
	// Tier value written to web.provider_tier ("free", "paid", or empty)
	Tier string
	// Config key, prompt, and signup link for credentials
	Key    string
	Prompt string
	Link   string
	// Provider kind used for sign-in, or empty if none
	SignIn string
}

// Free configures a backend's keyless free-tier handlers routed through the profile's HTTP proxy and root CAs.
type Free struct {
	Search  func(ctx context.Context, cfg *config.Config, query string, limit int) (*Results, error)
	Extract func(ctx context.Context, cfg *config.Config, urls []string) ([]*Page, error)
	// Reports whether backend calls use the free tier under cfg
	Used func(cfg *config.Config) bool
	// When true, free-ring errors abort the backend call instead of returning a failed result
	Raises bool
}

// Parser reads document files (such as scanned PDFs) via a backend service.
type Parser struct {
	// Reports whether the parser is configured and ready
	Ready func(cfg *config.Config) bool
	// Extracts markdown text from the file bytes
	Parse func(ctx context.Context, cfg *config.Config, data []byte, filename string) (string, error)
}

// Backend defines a web search and page-extraction provider.
type Backend struct {
	// Identifier used by web.backend
	Name  string
	Title string
	// Summary of the service and its requirements
	About string
	// Config keys used by this backend (API key, base URL, etc.)
	Settings []string
	Plans    []Plan
	// Search executes a web query, or nil if search is unsupported
	Search func(ctx context.Context, cfg *config.Config, query string, limit int) (*Results, error)
	// Extract retrieves page content for urls, or nil if extraction is unsupported
	Extract func(ctx context.Context, cfg *config.Config, urls []string, format string) ([]*Page, error)
	// Ready reports without network I/O whether credentials or settings are configured
	Ready func(cfg *config.Config) bool
	// Keyless is true if the backend supports an unauthenticated free tier
	Keyless bool
	Free    *Free
	Parser  *Parser
	// Explicit prevents auto-selection when its credential is shared with other features
	Explicit bool
	// Auto-selection priority (lowest non-zero wins, 0 is unranked)
	Rank int
	// Fallback marks the last-resort backend used to surface setup instructions
	Fallback bool
}

func (b Backend) serves(capability Capability) bool {
	if capability == Searching {
		return b.Search != nil
	}
	return b.Extract != nil
}

// Set reports whether b has credentials or configuration ready.
func (b Backend) Set(cfg *config.Config) bool {
	return b.Ready != nil && b.Ready(cfg)
}

// FreeReady reports whether b can run on its free tier under cfg.
func (b Backend) FreeReady(cfg *config.Config) bool {
	return (b.Keyless || b.Free != nil) && Tier(cfg, b.Name) != webconfig.Paid
}

type Registrant interface {
	// Backends returns the web backends available for cfg.
	Backends(cfg *config.Config) []Backend
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Backends returns registered backends in registration order, keeping only the first backend per name.
func (r *Registry) Backends(cfg *config.Config) []Backend {
	var backends []Backend
	// Reserve "free" and "auto" for web.backend mode selection.
	taken := map[string]bool{webconfig.Free: true, webconfig.Auto: true}
	for _, registrant := range r.registrants {
		for _, backend := range registrant.Backends(cfg) {
			if !taken[backend.Name] {
				taken[backend.Name] = true
				backends = append(backends, backend)
			}
		}
	}
	return backends
}

// Read returns a snapshot Registry that caches backend discovery and Ready checks for cfg.
func (r *Registry) Read(cfg *config.Config) *Registry {
	backends := r.Backends(cfg)
	for i, backend := range backends {
		if backend.Ready != nil {
			backends[i].Ready = askedOnce(cfg, backend.Ready)
		}
	}
	return &Registry{registrants: []Registrant{snapshot{cfg: cfg, backends: backends, from: r}}}
}

// snapshot caches discovered backends for a single *config.Config instance.
type snapshot struct {
	cfg      *config.Config
	backends []Backend
	from     *Registry
}

func (r snapshot) Backends(cfg *config.Config) []Backend {
	if cfg != r.cfg {
		return r.from.Backends(cfg)
	}
	return r.backends
}

// askedOnce memoizes ready for cfg and delegates directly for any other config instance.
func askedOnce(cfg *config.Config, ready func(cfg *config.Config) bool) func(cfg *config.Config) bool {
	answer := sync.OnceValue(func() bool { return ready(cfg) })
	return func(asked *config.Config) bool {
		if asked != cfg {
			return ready(asked)
		}
		return answer()
	}
}

// Backend returns the registered backend matching name for cfg.
func (r *Registry) Backend(cfg *config.Config, name string) (Backend, bool) {
	name = normal(name)
	for _, backend := range r.Backends(cfg) {
		if backend.Name == name {
			return backend, true
		}
	}
	return Backend{}, false
}

// Parse returns a document parser function from the first ready backend when hosted parsing is enabled, or nil.
func (r *Registry) Parse(cfg *config.Config) func(ctx context.Context, data []byte, filename string) (string, error) {
	if !cfg.GetBool(webconfig.HostedParsing) {
		return nil
	}
	for _, backend := range r.Backends(cfg) {
		if parser := backend.Parser; parser != nil && parser.Ready(cfg) {
			return func(ctx context.Context, data []byte, filename string) (string, error) {
				return parser.Parse(ctx, cfg, data, filename)
			}
		}
	}
	return nil
}

// Choice returns the backend name selected for capability: explicit pin, shared backend, first ready, free tier, or fallback.
func (r *Registry) Choice(cfg *config.Config, capability Capability) string {
	if name := r.Settled(cfg, capability); name != "" {
		return name
	}
	if name := r.free(cfg); name != "" {
		return name
	}
	for _, backend := range r.Backends(cfg) {
		if backend.Fallback {
			return backend.Name
		}
	}
	return ""
}

// Settled returns the non-free backend name for capability, or empty if delegated to the free ring.
func (r *Registry) Settled(cfg *config.Config, capability Capability) string {
	if chosen := r.Named(cfg, capability); chosen != "" {
		return chosen
	}
	if Main(cfg) != webconfig.Auto {
		return ""
	}
	for _, backend := range r.Backends(cfg) {
		if !backend.Explicit && backend.Set(cfg) {
			return backend.Name
		}
	}
	return ""
}

// Rotation returns all free-ring backends currently eligible under cfg.
func (r *Registry) Rotation(cfg *config.Config) []Backend {
	if !FreeOn(cfg) {
		return nil
	}
	return slices.DeleteFunc(r.ring(cfg, 0), func(backend Backend) bool { return !backend.FreeReady(cfg) })
}

// free picks a random eligible backend from the free ring.
func (r *Registry) free(cfg *config.Config) string {
	if !FreeOn(cfg) {
		return ""
	}
	for _, backend := range r.ring(cfg, -1) {
		if backend.FreeReady(cfg) {
			return backend.Name
		}
	}
	return ""
}

// Active resolves the backend to run for capability based on configuration, readiness, rank, and free rotation.
func (r *Registry) Active(cfg *config.Config, capability Capability) (Backend, bool) {
	if chosen := r.Named(cfg, capability); chosen != "" {
		if backend, ok := r.Backend(cfg, chosen); ok && backend.serves(capability) {
			return backend, true
		}
	}
	if Main(cfg) == webconfig.Auto {
		var set []Backend
		for _, backend := range r.Backends(cfg) {
			if backend.serves(capability) && backend.Set(cfg) {
				set = append(set, backend)
			}
		}
		if len(set) == 1 {
			return set[0], true
		}
		ranked := slices.DeleteFunc(slices.Clone(set), func(backend Backend) bool { return backend.Rank == 0 })
		if len(ranked) > 0 {
			return slices.MinFunc(ranked, func(a, b Backend) int { return a.Rank - b.Rank }), true
		}
	}
	if FreeOn(cfg) {
		for _, backend := range r.ring(cfg, -1) {
			if backend.serves(capability) && backend.FreeReady(cfg) {
				return backend, true
			}
		}
	}
	return Backend{}, false
}

// Named returns the configured backend name for capability (override or default), or empty if unset.
func (r *Registry) Named(cfg *config.Config, capability Capability) string {
	return cmp.Or(Chosen(cfg, pin(capability)), Chosen(cfg, webconfig.Backend))
}

// Available reports whether any backend is usable for web search or page extraction.
func (r *Registry) Available(cfg *config.Config) bool {
	if chosen := Chosen(cfg, webconfig.Backend); chosen != "" {
		if backend, ok := r.Backend(cfg, chosen); ok && backend.Set(cfg) {
			return true
		}
	}
	for _, backend := range r.Backends(cfg) {
		if Main(cfg) == webconfig.Auto && !backend.Explicit && backend.Set(cfg) {
			return true
		}
	}
	for _, capability := range []Capability{Searching, Reading} {
		backend, ok := r.Active(cfg, capability)
		switch {
		case !ok:
		case backend.Explicit:
			if r.free(cfg) != "" {
				return true
			}
		case backend.Set(cfg) || backend.FreeReady(cfg):
			return true
		}
	}
	return false
}

// Serving returns the backend configured to handle capability, or a user-facing error if unavailable.
func (r *Registry) Serving(cfg *config.Config, capability Capability) (Backend, error) {
	name := r.Choice(cfg, capability)
	backend, ok := r.Backend(cfg, name)
	switch {
	case ok && backend.serves(capability):
		return backend, nil
	case ok && capability == Reading:
		return Backend{}, fmt.Errorf("%s is a search-only backend and cannot extract URL content. Ask the user to choose Use for %s "+
			"in /web, set to Pages or Both.", backend.Title, r.readers(cfg))
	case !ok && name != "" && selected(cfg):
		return Backend{}, fmt.Errorf("web is configured to use '%s', but no registered web %s provider has that name. Pick another one with /web.", name, capability)
	}
	if backend, ok := r.Active(cfg, capability); ok {
		return backend, nil
	}
	if capability == Searching {
		return Backend{}, errors.New("No web search provider configured. Pick a provider with /web.")
	}
	return Backend{}, fmt.Errorf("No web extract provider configured. Ask the user to choose Use for %s in /web, set to Pages or "+
		"Both.", r.readers(cfg))
}

// readers returns a formatted list of backend titles that support page extraction.
func (r *Registry) readers(cfg *config.Config) string {
	var names []string
	for _, backend := range r.Backends(cfg) {
		if backend.Extract != nil {
			names = append(names, backend.Title)
		}
	}
	if len(names) == 0 {
		return "a service that reads pages"
	}
	return strs.Or(names)
}

// ring returns free-tier backends rotated to start at start (or a random offset if negative).
func (r *Registry) ring(cfg *config.Config, start int) []Backend {
	var ring []Backend
	for _, backend := range r.Backends(cfg) {
		if backend.Free != nil {
			ring = append(ring, backend)
		}
	}
	if len(ring) == 0 {
		return nil
	}
	if start < 0 {
		start = rand.IntN(len(ring))
	}
	return slices.Concat(ring[start:], ring[:start])
}

// pin returns the override config key for capability.
func pin(capability Capability) string {
	if capability == Searching {
		return webconfig.SearchBackend
	}
	return webconfig.ExtractBackend
}

// Chosen returns the normalized backend name for key, or empty for Free, Automatic, or unset.
func Chosen(cfg *config.Config, key string) string {
	switch name := normal(cfg.GetString(key)); name {
	case webconfig.Free, webconfig.Auto:
		return ""
	default:
		return name
	}
}

// Main returns the normalized web.backend mode ("free", "auto", or a backend name).
func Main(cfg *config.Config) string {
	return normal(cfg.GetString(webconfig.Backend))
}

// Picked reports whether name is explicitly selected in any web backend setting.
func Picked(cfg *config.Config, name string) bool {
	for _, key := range []string{webconfig.Backend, webconfig.SearchBackend, webconfig.ExtractBackend} {
		if Chosen(cfg, key) == name {
			return true
		}
	}
	return false
}

// selected reports whether any specific backend is configured for search, extraction, or both.
func selected(cfg *config.Config) bool {
	for _, key := range []string{webconfig.Backend, webconfig.SearchBackend, webconfig.ExtractBackend} {
		if Chosen(cfg, key) != "" {
			return true
		}
	}
	return false
}

func normal(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

type Web struct {
	Registry
}

// FreeAbout describes which free-tier services handle searches and page extraction.
func (r *Registry) FreeAbout(cfg *config.Config) string {
	var searching, reading []string
	for _, backend := range r.ring(cfg, 0) {
		if Tier(cfg, backend.Name) == webconfig.Paid {
			continue
		}
		if backend.Free.Search != nil {
			searching = append(searching, backend.Title)
		}
		if backend.Free.Extract != nil {
			reading = append(reading, backend.Title)
		}
	}
	switch {
	case len(searching) == 0 && len(reading) == 0:
		return "No free service installed"
	case slices.Equal(searching, reading):
		return "Rotates " + strs.And(searching) + " for searches and pages without a key"
	case len(reading) == 0:
		return "Rotates " + strs.And(searching) + " for searches without a key, no free page reader"
	case len(searching) == 0:
		return "Rotates " + strs.And(reading) + " for pages without a key, no free search service"
	}
	return "Rotates " + strs.And(searching) + " for searches and " + strs.And(reading) + " for pages"
}

// New creates a Web registry and registers its configuration options.
func New(cfg *config.Config) *Web {
	w := &Web{}
	webconfig.Register(cfg, func(values *config.Config, capability string) []config.Option {
		// Offer Free and Automatic on the main setting. Capability overrides inherit the main setting when cleared.
		var options []config.Option
		if capability == "" {
			options = []config.Option{{Value: webconfig.Free, Title: "Free", About: w.FreeAbout(values)},
				{Value: webconfig.Auto, Title: "Automatic", About: "The first service you have a key for, otherwise Free"}}
		}
		for _, backend := range w.Backends(values) {
			if capability == "" || backend.serves(Capability(capability)) {
				options = append(options, config.Option{Value: backend.Name, Title: backend.Title, About: backend.About})
			}
		}
		return options
	})
	return w
}
