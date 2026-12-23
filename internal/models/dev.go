package models

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// devRetry is how long failed registry fetches wait before retrying; a stale cache is used meanwhile.
	devRetry = 5 * time.Minute
	// devDeadline caps a single models.dev registry fetch.
	devDeadline = 15 * time.Second
)

// devRegistry stores the parsed models.dev registry for one Details address across all profiles.
type devRegistry struct {
	mu       sync.Mutex
	data     *devCatalog
	fetched  time.Time
	retry    time.Time
	fetching bool
	fetch    sync.Mutex
	load     sync.Mutex
}

// devCatalog stores parsed models.dev providers keyed by provider ID.
type devCatalog struct {
	providers map[string]*devProvider
}

func (c *devCatalog) has(id string) bool {
	if c == nil {
		return false
	}
	_, ok := c.providers[id]
	return ok
}

func (c *devCatalog) provider(id string) *devProvider {
	if c == nil {
		return nil
	}
	return c.providers[id]
}

// devProvider stores a provider's pre-parsed models in Registered order with exact and lazy case-folded indexes.
type devProvider struct {
	rows   []provider.Facts
	byID   map[string]int
	mu     sync.Mutex
	folded map[string][]int
}

// lookup returns a clone of the model facts matching id (exact first, then alphabetically first case-folded match with ID set to id).
func (p *devProvider) lookup(id string) (provider.Facts, bool) {
	if p == nil {
		return provider.Facts{}, false
	}
	if idx, ok := p.byID[id]; ok {
		return p.rows[idx].Clone(), true
	}
	p.mu.Lock()
	if p.folded == nil {
		order := make([]int, len(p.rows))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(a, b int) int { return strings.Compare(p.rows[a].ID, p.rows[b].ID) })
		foldedMap := make(map[string][]int, len(p.rows))
		for _, idx := range order {
			key := folded(p.rows[idx].ID)
			foldedMap[key] = append(foldedMap[key], idx)
		}
		p.folded = foldedMap
	}
	matches := p.folded[folded(id)]
	p.mu.Unlock()
	if len(matches) == 0 {
		return provider.Facts{}, false
	}
	facts := p.rows[matches[0]].Clone()
	facts.ID = id
	return facts, true
}

// devTarget returns the normalized Details address configured for cfg.
func devTarget(cfg *config.Config) string {
	return cmp.Or(strings.TrimSpace(cfg.GetString(modelsconfig.DevURL)), modelsconfig.DefaultDevURL)
}

// devFor returns the shared registry for the normalized Details address.
func (m *Models) devFor(target string) *devRegistry {
	target = cmp.Or(strings.TrimSpace(target), modelsconfig.DefaultDevURL)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.devs == nil {
		m.devs = map[string]*devRegistry{}
	}
	r, ok := m.devs[target]
	if !ok {
		r = &devRegistry{}
		m.devs[target] = r
	}
	return r
}

// Shed releases memory used by cached models.dev registries: always drops lazy case-folded indexes, and drops parsed catalogs when all is true.
func (m *Models) Shed(all bool) {
	m.mu.Lock()
	regs := make([]*devRegistry, 0, len(m.devs))
	for _, r := range m.devs {
		regs = append(regs, r)
	}
	m.mu.Unlock()
	for _, r := range regs {
		r.mu.Lock()
		cat := r.data
		if all {
			r.data = nil
		}
		r.mu.Unlock()
		if !all && cat != nil {
			for _, p := range cat.providers {
				p.mu.Lock()
				p.folded = nil
				p.mu.Unlock()
			}
		}
	}
}

// devCacheFiles returns the shared cache file and ETag paths under cfg.Dir()/cache for target.
func devCacheFiles(cfg *config.Config, target string) (cachePath, tagPath string) {
	dir := filepath.Join(cfg.Dir(), "cache")
	if target == "" || target == modelsconfig.DefaultDevURL {
		return filepath.Join(dir, devCache), filepath.Join(dir, devTag)
	}
	sum := fingerprint(target)
	return filepath.Join(dir, "models_dev_"+sum+".json"), filepath.Join(dir, "models_dev_"+sum+".etag")
}

// holdDisk loads the shared disk cache into memory if not already loaded.
func (m *Models) holdDisk(cfg *config.Config, r *devRegistry, target string) {
	r.load.Lock()
	defer r.load.Unlock()
	r.mu.Lock()
	held := r.data != nil
	r.mu.Unlock()
	if held {
		return
	}
	cachePath, tagPath := devCacheFiles(cfg, target)
	disk, info, loaded := loadDev(cachePath, tagPath)
	if disk == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.data != nil {
		return
	}
	r.data = disk
	if loaded && time.Since(info.ModTime()) >= 0 {
		r.fetched = info.ModTime()
	}
}

// registry returns the models.dev catalog from memory or disk, refreshing in the background when stale or foreground when missing.
func (m *Models) registry(cfg *config.Config, network bool) *devCatalog {
	target := devTarget(cfg)
	r := m.devFor(target)
	r.mu.Lock()
	empty := r.data == nil
	r.mu.Unlock()
	if empty {
		m.holdDisk(cfg, r, target)
	}
	kept := cfg.GetDuration(modelsconfig.KeptFor)
	network = network && cfg.GetBool(modelsconfig.DevEnabled)
	r.mu.Lock()
	data, fresh := r.data, time.Since(r.fetched) < kept
	if !network || (data != nil && fresh) || time.Now().Before(r.retry) {
		r.mu.Unlock()
		return data
	}
	if data != nil {
		// Apply a five-minute retry grace period and refresh in the background.
		if grace := time.Now().Add(devRetry - kept); grace.After(r.fetched) {
			r.fetched = grace
		}
		if !r.fetching {
			r.fetching = true
			go func() {
				r.fetch.Lock()
				defer r.fetch.Unlock()
				m.refreshDev(cfg, r, target, "background")
			}()
		}
		r.mu.Unlock()
		return data
	}
	r.fetching = true
	r.mu.Unlock()
	r.fetch.Lock()
	defer r.fetch.Unlock()
	r.mu.Lock()
	if r.data != nil {
		data := r.data
		r.fetching = false
		r.mu.Unlock()
		return data
	}
	r.mu.Unlock()
	return m.refreshDev(cfg, r, target, "foreground")
}

// refreshDev fetches the models.dev registry and updates the disk and memory caches.
func (m *Models) refreshDev(cfg *config.Config, r *devRegistry, target, where string) *devCatalog {
	data, _ := m.fetchRegistry(cfg, r, target, where)
	return data
}

// RefreshDev immediately fetches the models.dev registry unless Fetch details is disabled.
func (m *Models) RefreshDev(cfg *config.Config) error {
	if !cfg.GetBool(modelsconfig.DevEnabled) {
		return nil
	}
	target := devTarget(cfg)
	r := m.devFor(target)
	r.fetch.Lock()
	defer r.fetch.Unlock()
	_, err := m.fetchRegistry(cfg, r, target, "asked")
	if errors.Is(err, errNotModified) {
		return nil
	}
	return err
}

// fetchRegistry downloads the models.dev registry conditionally and saves any updated copy to disk and memory.
func (m *Models) fetchRegistry(cfg *config.Config, r *devRegistry, target, where string) (*devCatalog, error) {
	r.mu.Lock()
	held := r.data
	r.mu.Unlock()
	cachePath, tagPath := devCacheFiles(cfg, target)
	data, raw, etag, err := fetchDev(cfg, target, tagPath, held != nil)
	// Write the disk cache before acquiring the mutex so disk I/O does not block readers.
	if err == nil {
		if err := fsx.Write(cachePath, raw, 0o600); err != nil {
			log.Debug().Err(err).Msg("Failed to save models.dev disk cache")
		}
		if etag != "" {
			if err := fsx.Write(tagPath, []byte(etag), 0o600); err != nil {
				log.Debug().Err(err).Msg("Failed to save models.dev ETag")
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetching = false
	switch {
	case err == nil:
		r.data = data
		r.fetched, r.retry = time.Now(), time.Time{}
		count := 0
		for _, p := range data.providers {
			count += len(p.rows)
		}
		log.Debug().Msgf("Refreshed models.dev registry (%s): %d providers, %d total models", where, len(data.providers), count)
	case errors.Is(err, errNotModified) && r.data != nil:
		r.fetched, r.retry = time.Now(), time.Time{}
		log.Debug().Msgf("models.dev registry unchanged (304 Not Modified, %s), cache re-confirmed fresh", where)
	case errors.Is(err, errNotModified):
		os.Remove(tagPath)
		r.retry = time.Now().Add(devRetry)
		log.Warn().Msgf("models.dev returned 304 without a cached registry (%s), cleared ETag sidecar for a full refetch",
			where)
	default:
		r.retry = time.Now().Add(devRetry)
		log.Debug().Msgf("models.dev refresh failed (%s), retry suppressed for %ds: %v", where, int(devRetry.Seconds()), err)
	}
	if errors.Is(err, errNotModified) && r.data != nil {
		err = nil
	}
	return r.data, err
}

const (
	devCache = "models_dev_cache.json"
	devTag   = "models_dev_cache.etag"
)

var errNotModified = errors.New("models.dev registry not modified")

// fetchDev downloads and parses the registry, using a stored ETag when conditional is true.
func fetchDev(cfg *config.Config, target, tagPath string, conditional bool) (*devCatalog, []byte, string, error) {
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath")}
	if conditional {
		if tag, err := os.ReadFile(tagPath); err == nil && strings.TrimSpace(string(tag)) != "" {
			headers["If-None-Match"] = strings.TrimSpace(strings.TrimPrefix(string(tag), "\xef\xbb\xbf"))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), devDeadline)
	defer cancel()
	reply, err := send(ctx, cfg.Getenv, "GET", target, headers, nil, 10*time.Second, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, "", fmt.Errorf("The models.dev request timed out after %s.", strs.Span(devDeadline))
		}
		return nil, nil, "", err
	}
	if reply.status == 304 {
		return nil, nil, "", errNotModified
	}
	if reply.status >= 400 {
		return nil, nil, "", fmt.Errorf("models.dev returned HTTP status %d.", reply.status)
	}
	raw := bytes.TrimPrefix(reply.body, []byte("\xef\xbb\xbf"))
	data, err := parseDev(raw)
	if err != nil || data == nil || len(data.providers) == 0 {
		return nil, nil, "", errors.New("models.dev returned an empty or unreadable model list.")
	}
	return data, raw, reply.header.Get("ETag"), nil
}

// loadDev reads the shared disk registry cache, quarantining corrupt or empty files so they are refetched.
func loadDev(path, tag string) (*devCatalog, os.FileInfo, bool) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, false
	}
	var data *devCatalog
	if err == nil {
		data, err = parseDev(raw)
	}
	if err == nil && data != nil && len(data.providers) > 0 {
		info, statErr := os.Stat(path)
		return data, info, statErr == nil
	}
	log.Warn().Err(err).Msg("models.dev disk cache is corrupt or empty, quarantining (will refetch from network)")
	if err := os.Rename(path, path+".corrupt"); err != nil {
		log.Debug().Err(err).Msg("Could not quarantine corrupt models.dev cache")
	}
	if tag != "" {
		os.Remove(tag)
	}
	return nil, nil, false
}

// parseDev decodes a models.dev JSON payload directly into trimmed, pre-parsed provider facts without retaining unused fields.
func parseDev(raw []byte) (*devCatalog, error) {
	raw = bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))
	if len(raw) == 0 || raw[0] != '{' {
		return nil, errors.New("models.dev payload is not a JSON object")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	if len(top) == 0 {
		return nil, errors.New("models.dev payload is empty")
	}
	internMap := map[string]string{}
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if held, ok := internMap[s]; ok {
			return held
		}
		cloned := strings.Clone(s)
		internMap[cloned] = cloned
		return cloned
	}
	internSlice := func(items []string) []string {
		for i, item := range items {
			items[i] = intern(item)
		}
		return items
	}
	providers := make(map[string]*devProvider, len(top))
	for pid, rawProv := range top {
		rawProv = bytes.TrimSpace(rawProv)
		if len(rawProv) == 0 || rawProv[0] != '{' {
			continue
		}
		var prov devProviderJSON
		if err := json.Unmarshal(rawProv, &prov); err != nil {
			return nil, err
		}
		ids := slices.Sorted(maps.Keys(prov.Models))
		rows := make([]provider.Facts, 0, len(ids))
		for _, id := range ids {
			rows = append(rows, prov.Models[id].facts(id, intern, internSlice))
		}
		slices.SortStableFunc(rows, func(a, b provider.Facts) int { return b.Released.Compare(a.Released) })
		byID := make(map[string]int, len(rows))
		for i, row := range rows {
			byID[row.ID] = i
		}
		providers[strings.Clone(pid)] = &devProvider{rows: rows, byID: byID}
	}
	return &devCatalog{providers: providers}, nil
}

type devProviderJSON struct {
	Models map[string]devModelJSON `json:"models"`
}

type devModelJSON struct {
	Name             devString `json:"name"`
	CanonicalModelID devString `json:"canonical_model_id"`
	Type             devString `json:"type"`
	Status           devString `json:"status"`
	ReleaseDate      devMoment `json:"release_date"`
	Limit            *struct {
		Context devPositive `json:"context"`
		Input   devPositive `json:"input"`
		Output  devPositive `json:"output"`
	} `json:"limit"`
	Modalities *struct {
		Input  devStrings `json:"input"`
		Output devStrings `json:"output"`
	} `json:"modalities"`
	Provider *struct {
		NPM devString `json:"npm"`
	} `json:"provider"`
	Attachment       devTruthy           `json:"attachment"`
	ToolCall         devOptBool          `json:"tool_call"`
	Temperature      devOptBool          `json:"temperature"`
	StructuredOutput devOptBool          `json:"structured_output"`
	Reasoning        devOptBool          `json:"reasoning"`
	ReasoningOptions devReasoningOptions `json:"reasoning_options"`
	Interleaved      devInterleaved      `json:"interleaved"`
	Cost             *devCostJSON        `json:"cost"`
	Experimental     *struct {
		Modes map[string]devModeJSON `json:"modes"`
	} `json:"experimental"`
}

func (m devModelJSON) facts(id string, intern func(string) string, internSlice func([]string) []string) provider.Facts {
	facts := provider.Facts{
		ID:        strings.Clone(id),
		Title:     strings.Clone(string(m.Name)),
		Canonical: strings.Clone(string(m.CanonicalModelID)),
	}
	if m.Limit != nil {
		facts.Window = int(m.Limit.Context)
		facts.MaxInput = int(m.Limit.Input)
		facts.MaxOutput = int(m.Limit.Output)
	}
	if m.Modalities != nil {
		facts.Inputs = internSlice(lowered([]string(m.Modalities.Input)))
		facts.Outputs = internSlice(lowered([]string(m.Modalities.Output)))
	}
	facts.Kind = intern(outputKind(string(m.Type), &facts))
	if m.Provider != nil {
		if api := provider.APIOfPackage(string(m.Provider.NPM)); api != "" {
			facts.APIs = []provider.APIMode{api}
		}
	}
	if bool(m.Attachment) && !slices.Contains(facts.Inputs, "image") {
		facts.Inputs = append(facts.Inputs, intern("image"))
	}
	facts.Tools, facts.Temperature, facts.Structured = m.ToolCall.tri(), m.Temperature.tri(), m.StructuredOutput.tri()
	if m.Reasoning.set {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, m.Reasoning.val
	}
	if m.ReasoningOptions.set {
		facts.Reasoning.Known = true
		for _, option := range m.ReasoningOptions.items {
			switch strings.ToLower(string(option.Type)) {
			case "toggle":
				facts.Reasoning.Toggle = true
			case "effort":
				facts.Reasoning.Efforts = internSlice(lowered([]string(option.Values)))
				if lead := strings.ToLower(string(option.Default)); lead != "" {
					facts.Reasoning.Default = intern(lead)
				}
			case "budget_tokens", "budget":
				facts.Reasoning.Budget = true
			}
		}
		facts.Reasoning.Takes = facts.Reasoning.Takes || len(m.ReasoningOptions.items) > 0
		facts.Reasoning.Mandatory = facts.Reasoning.Takes && !facts.Reasoning.Toggle && !slices.Contains(facts.Reasoning.Efforts, "none")
	}
	if m.Interleaved.Field != "" {
		facts.Reasoning.Carrier = intern(string(m.Interleaved.Field))
	}
	if m.Cost != nil {
		facts.Price = m.Cost.price(intern)
	}
	if m.Experimental != nil && len(m.Experimental.Modes) > 0 {
		facts.Modes = make(map[string]provider.Mode, len(m.Experimental.Modes))
		for name, stated := range m.Experimental.Modes {
			mode := provider.Mode{}
			if stated.Provider != nil {
				mode.Body = stated.Provider.Body
				if stated.Provider.Headers != nil {
					mode.Headers = make(map[string]string, len(stated.Provider.Headers))
					for header, value := range stated.Provider.Headers {
						mode.Headers[intern(header)] = intern(text(value))
					}
				}
			}
			if stated.Cost != nil {
				mode.Price = stated.Cost.price(intern)
			}
			facts.Modes[intern(strings.ToLower(name))] = mode
		}
	}
	facts.Deprecated = strings.EqualFold(string(m.Status), "deprecated")
	facts.Released = time.Time(m.ReleaseDate)
	return facts
}

type devCostRatesJSON struct {
	Input      devOptFloat `json:"input"`
	Output     devOptFloat `json:"output"`
	CacheRead  devOptFloat `json:"cache_read"`
	CacheWrite devOptFloat `json:"cache_write"`
}

func (r devCostRatesJSON) price(intern func(string) string) provider.Price {
	amount := func(v devOptFloat) string {
		if v.set && v.val >= 0 {
			return intern(strconv.FormatFloat(v.val, 'f', -1, 64))
		}
		return ""
	}
	return provider.Price{
		Input:      amount(r.Input),
		Output:     amount(r.Output),
		CacheRead:  amount(r.CacheRead),
		CacheWrite: amount(r.CacheWrite),
		URL:        "https://models.dev",
		Version:    FromDev,
	}
}

type devCostTierJSON struct {
	Input      devOptFloat `json:"input"`
	Output     devOptFloat `json:"output"`
	CacheRead  devOptFloat `json:"cache_read"`
	CacheWrite devOptFloat `json:"cache_write"`
	Tier       *struct {
		Type devString   `json:"type"`
		Size devPositive `json:"size"`
	} `json:"tier"`
}

type devCostJSON struct {
	Input           devOptFloat       `json:"input"`
	Output          devOptFloat       `json:"output"`
	CacheRead       devOptFloat       `json:"cache_read"`
	CacheWrite      devOptFloat       `json:"cache_write"`
	ContextOver200k *devCostRatesJSON `json:"context_over_200k"`
	Tiers           []devCostTierJSON `json:"tiers"`
}

func (c *devCostJSON) price(intern func(string) string) *provider.Price {
	if c == nil {
		return nil
	}
	price := (devCostRatesJSON{Input: c.Input, Output: c.Output, CacheRead: c.CacheRead, CacheWrite: c.CacheWrite}).price(intern)
	if price.Input == "" && price.Output == "" {
		return nil
	}
	if c.ContextOver200k != nil {
		above := c.ContextOver200k.price(intern)
		price.Threshold, price.Above = 200_000, &above
	}
	for _, stated := range c.Tiers {
		if stated.Tier != nil && stated.Tier.Size > 0 && strings.EqualFold(string(stated.Tier.Type), "context") {
			above := (devCostRatesJSON{Input: stated.Input, Output: stated.Output, CacheRead: stated.CacheRead, CacheWrite: stated.CacheWrite}).price(intern)
			price.Threshold, price.Above = int(stated.Tier.Size), &above
			break
		}
	}
	return &price
}

type devModeJSON struct {
	Cost     *devCostJSON `json:"cost"`
	Provider *struct {
		Body    map[string]any `json:"body"`
		Headers map[string]any `json:"headers"`
	} `json:"provider"`
}

type devString string

func (s *devString) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '"' {
		return nil
	}
	var v string
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = devString(v)
	return nil
}

type devStrings []string

func (s *devStrings) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '[' {
		return nil
	}
	var items []any
	if err := json.Unmarshal(data, &items); err != nil {
		return err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, fmt.Sprint(item))
	}
	*s = out
	return nil
}

type devPositive int

func (p *devPositive) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*p = devPositive(positive(v))
	return nil
}

type devOptBool struct {
	set bool
	val bool
}

func (b *devOptBool) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("true")) {
		b.set, b.val = true, true
	} else if bytes.Equal(data, []byte("false")) {
		b.set, b.val = true, false
	}
	return nil
}

func (b devOptBool) tri() provider.Tri {
	if !b.set {
		return provider.Unknown
	}
	return provider.TriOf(b.val)
}

type devOptFloat struct {
	set bool
	val float64
}

func (f *devOptFloat) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || (data[0] != '-' && (data[0] < '0' || data[0] > '9')) {
		return nil
	}
	var n float64
	if err := json.Unmarshal(data, &n); err == nil {
		f.set, f.val = true, n
	}
	return nil
}

type devTruthy bool

func (t *devTruthy) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*t = devTruthy(config.Truthy(v))
	return nil
}

type devMoment time.Time

func (m *devMoment) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*m = devMoment(moment(v))
	return nil
}

type devInterleaved struct {
	Field devString `json:"field"`
}

func (i *devInterleaved) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	type plain devInterleaved
	return json.Unmarshal(data, (*plain)(i))
}

type devReasoningOption struct {
	Type    devString  `json:"type"`
	Values  devStrings `json:"values"`
	Default devString  `json:"default"`
}

type devReasoningOptions struct {
	set   bool
	items []devReasoningOption
}

func (r *devReasoningOptions) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '[' {
		return nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.set = true
	r.items = make([]devReasoningOption, len(raw))
	for i, item := range raw {
		item = bytes.TrimSpace(item)
		if len(item) > 0 && item[0] == '{' {
			_ = json.Unmarshal(item, &r.items[i])
		}
	}
	return nil
}

// devID returns the models.dev provider ID for route, checking the provider spec and catalog_provider setting.
func (m *Models) devID(cfg *config.Config, route provider.Route) string {
	if spec, ok := m.providers.RouteSpec(route); ok && spec.ModelsDevID != "" {
		return spec.ModelsDevID
	}
	instance, ok := m.providers.Instance(cfg, route.Provider)
	if !ok {
		return ""
	}
	named := strings.TrimSpace(instance.Settings.GetString(providerconfig.CatalogProvider))
	if named == "" {
		return ""
	}
	if spec, ok := m.providers.Spec(named); ok && spec.ModelsDevID != "" {
		return spec.ModelsDevID
	}
	for _, spec := range m.providers.Specs() {
		if spec.ModelsDevID == named {
			return named
		}
	}
	if m.registry(cfg, false).has(named) {
		return named
	}
	s := m.of(cfg)
	s.mu.Lock()
	first := !s.warned["catalog:"+route.Provider+"\x00"+named]
	s.warned["catalog:"+route.Provider+"\x00"+named] = true
	s.mu.Unlock()
	if first {
		written := strings.TrimSpace(instance.Settings.WrittenString(providerconfig.CatalogProvider))
		log.Warn().Msgf("providers.%s: catalog_provider %q is not a valid icebath provider ID or models.dev ID, ignoring",
			route.Provider, written)
	}
	return ""
}

// devOf returns the models.dev provider ID and pre-parsed catalog entry for route.
func (m *Models) devOf(cfg *config.Config, route provider.Route, network bool) (string, *devProvider) {
	id := m.devID(cfg, route)
	if id == "" {
		return "", nil
	}
	return id, m.registry(cfg, network).provider(id)
}

// devFacts looks up cached models.dev facts for id on route without fetching from the network.
func (m *Models) devFacts(cfg *config.Config, route provider.Route, id string) (provider.Facts, bool) {
	_, p := m.devOf(cfg, route, false)
	facts, ok := p.lookup(id)
	if ok && m.providers != nil && !m.providers.FirstParty(route) {
		facts = facts.Relayed()
	}
	return facts, ok
}

// maker returns the models.dev provider ID of the first-party maker for model id, or "" if unknown or ambiguous.
func (m *Models) maker(cfg *config.Config, id string) string {
	if m.providers == nil || strings.TrimSpace(id) == "" {
		return ""
	}
	catalog := m.registry(cfg, false)
	specs := m.providers.Specs()
	slices.SortStableFunc(specs, func(a, b provider.Spec) int { return strings.Compare(a.Name, b.Name) })
	domain, maker := "", ""
	for _, spec := range specs {
		if strings.TrimSpace(spec.ListPrices) == "" || spec.ModelsDevID == "" {
			continue
		}
		if _, ok := catalog.provider(spec.ModelsDevID).lookup(id); !ok {
			continue
		}
		listed := strings.ToLower(strings.TrimSpace(spec.ListPrices))
		switch {
		case maker == "":
			domain, maker = listed, spec.ModelsDevID
		case listed != domain:
			return ""
		}
	}
	return maker
}

// Registered returns all models in models.dev for route, newest first, fetching if network is true and nothing is cached.
func (m *Models) Registered(cfg *config.Config, route provider.Route, network bool) []provider.Facts {
	_, p := m.devOf(cfg, route, network)
	if p == nil || len(p.rows) == 0 {
		return nil
	}
	rows := make([]provider.Facts, len(p.rows))
	first := m.providers == nil || m.providers.FirstParty(route)
	for i, row := range p.rows {
		rows[i] = row.Clone()
		if !first {
			rows[i] = rows[i].Relayed()
		}
	}
	return rows
}

// folded normalizes an ID to its canonical minimum-rune form for case-insensitive matching.
func folded(id string) string {
	var out strings.Builder
	out.Grow(len(id))
	for _, letter := range id {
		least := letter
		for other := unicode.SimpleFold(letter); other != letter; other = unicode.SimpleFold(other) {
			least = min(least, other)
		}
		out.WriteRune(least)
	}
	return out.String()
}

// limit extracts a positive integer limit field from a models.dev entry.
func limit(entry map[string]any, key string) int {
	limits, _ := entry["limit"].(map[string]any)
	if n, ok := limits[key].(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}
