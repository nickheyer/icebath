package osv

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	osvconfig "github.com/lotekrelay/icebath/v2/internal/osv/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Package identifies an installed package using its ecosystem naming (Go, npm, PyPI, crates.io).
type Package struct {
	Ecosystem, Name, Version string
}

// Advisory represents an OSV vulnerability or malware record for a package.
type Advisory struct {
	ID string `json:"id"`
	// Alternate identifiers such as CVE IDs.
	Aliases []string `json:"aliases,omitempty"`
	// Severity rating: CRITICAL, HIGH, MODERATE, LOW, or empty if unspecified.
	Severity string `json:"severity,omitempty"`
	Summary  string `json:"summary,omitempty"`
	// Fixed lists advisory fix versions newer than the queried version in advisory order, populated per package by Audit.
	Fixed []string `json:"-"`
	// Fixes maps each normalized packageKey to the advisory's fix versions across affected packages and release lines.
	Fixes map[string][]string `json:"fixes,omitempty"`
	// True if this is a MAL-series malware advisory rather than a vulnerability.
	Malware bool `json:"malware,omitempty"`
	// Withdrawn is set for a record its database took back, which reports nothing. It is kept so the record is not fetched again
	// for every audit, and Audit leaves it out.
	Withdrawn bool `json:"withdrawn,omitempty"`
}

// Page returns the web URL for an OSV advisory.
func Page(id string) string {
	return "https://osv.dev/vulnerability/" + url.PathEscape(id)
}

const (
	// Maximum packages per OSV batch query.
	batchMost = 1000
	// Maximum concurrent advisory record fetches.
	readers = 8
	// Timeout per OSV HTTP request.
	asking = 20 * time.Second
	// Maximum response body size read from OSV.
	answerMost = 32 << 20
	// Maximum pagination rounds followed for a single OSV query or batch.
	maxPages = 100
)

// base returns the OSV API root URL derived from the configured query endpoint.
func base(cfg *config.Config) string {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.GetString(osvconfig.Endpoint)), "/")
	return strings.TrimSuffix(endpoint, "/query")
}

// Audit queries OSV in batches for advisories matching each package and returns them keyed by input slice index.
// Advisories are fetched once and cached per profile. Unreadable records fall back to ID-only entries.
func Audit(ctx context.Context, cfg *config.Config, packages []Package) (map[int][]Advisory, error) {
	ids := map[int][]string{}
	for start := 0; start < len(packages); start += batchMost {
		chunk := packages[start:min(len(packages), start+batchMost)]
		found, err := batch(ctx, cfg, chunk)
		if err != nil {
			return nil, err
		}
		for i, list := range found {
			if len(list) > 0 {
				ids[start+i] = list
			}
		}
	}
	var wanted []string
	for _, list := range ids {
		wanted = append(wanted, list...)
	}
	read := recorded(ctx, cfg, wanted)
	out := map[int][]Advisory{}
	for i, list := range ids {
		asked := packages[i]
		for _, id := range slices.Compact(slices.Sorted(slices.Values(list))) {
			advisory := read[id]
			if advisory.Withdrawn {
				continue
			}
			advisory.Fixed = newer(asked.Ecosystem, advisory.Fixes[packageKey(asked.Ecosystem, asked.Name)], asked.Version)
			out[i] = append(out[i], advisory)
		}
	}
	return out, nil
}

// packageKey normalizes an ecosystem and package name for Advisory.Fixes lookups so advisory names match installed names.
// PyPI folds case and runs of dots, dashes, and underscores (PEP 503). npm and crates.io fold case, and crates.io equates
// dashes and underscores. Go module paths stay exact. Release suffixes after a colon (such as "Debian:12") are stripped.
func packageKey(ecosystem, name string) string {
	ecosystem, _, _ = strings.Cut(strings.TrimSpace(ecosystem), ":")
	name = strings.TrimSpace(name)
	switch ecosystem {
	case "PyPI":
		name = strings.Join(strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == '-' || r == '_' || r == '.' }), "-")
	case "npm":
		name = strings.ToLower(name)
	case "crates.io":
		name = strings.ReplaceAll(strings.ToLower(name), "_", "-")
	}
	return ecosystem + "|" + name
}

// newer returns fix versions newer than the installed version using ecosystem ordering. Advisories covering multiple release
// lines list a fix per line, so fixes at or older than version are excluded. An empty version returns all fixes unchanged.
func newer(ecosystem string, fixed []string, version string) []string {
	if version == "" {
		return slices.Clone(fixed)
	}
	var out []string
	for _, candidate := range fixed {
		if later(ecosystem, candidate, version) {
			out = append(out, candidate)
		}
	}
	return out
}

// later reports whether version a is newer than version b using PEP 440 ordering for PyPI and numeric/pre-release ordering otherwise.
func later(ecosystem, a, b string) bool {
	if ecosystem == "PyPI" {
		if order, ok := packages.ComparePython(a, b); ok {
			return order > 0
		}
	}
	return strs.CompareVersions(a, b) > 0
}

// question represents a single entry in an OSV batch query request.
type question struct {
	Package struct {
		Name      string `json:"name"`
		Ecosystem string `json:"ecosystem"`
	} `json:"package"`
	Version   string `json:"version,omitempty"`
	PageToken string `json:"page_token,omitempty"`
}

// batch queries OSV for a chunk of packages, following pagination tokens, and returns advisory IDs per input index.
func batch(ctx context.Context, cfg *config.Config, packages []Package) ([][]string, error) {
	out := make([][]string, len(packages))
	queries := make([]question, len(packages))
	asked := make([]int, len(packages))
	for i, p := range packages {
		queries[i].Package.Name, queries[i].Package.Ecosystem, queries[i].Version = p.Name, p.Ecosystem, p.Version
		asked[i] = i
	}
	for round := 0; len(queries) > 0; round++ {
		if round >= maxPages {
			return nil, errors.New("OSV kept paging past 100 pages, so the audit stopped.")
		}
		var replied struct {
			Results []struct {
				Vulns []struct {
					ID string `json:"id"`
				} `json:"vulns"`
				NextPageToken string `json:"next_page_token"`
			} `json:"results"`
		}
		if err := post(ctx, cfg, base(cfg)+"/querybatch", map[string]any{"queries": queries}, &replied); err != nil {
			return nil, err
		}
		// An answer that leaves queries out says nothing about their packages, which must not pass for packages without advisories.
		if len(replied.Results) != len(queries) {
			return nil, fmt.Errorf("OSV answered %d of %d batch queries", len(replied.Results), len(queries))
		}
		var next []question
		var nextAsked []int
		for i, result := range replied.Results {
			if i >= len(queries) {
				break
			}
			for _, vuln := range result.Vulns {
				if vuln.ID != "" {
					out[asked[i]] = append(out[asked[i]], vuln.ID)
				}
			}
			if result.NextPageToken != "" {
				again := queries[i]
				again.PageToken = result.NextPageToken
				next, nextAsked = append(next, again), append(nextAsked, asked[i])
			}
		}
		queries, asked = next, nextAsked
	}
	return out, nil
}

// post marshals payload to JSON and sends an HTTP POST request to OSV.
func post(ctx context.Context, cfg *config.Config, address string, payload, into any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return ask(ctx, cfg, http.MethodPost, address, body, into)
}

// ask sends a single OSV HTTP request and decodes the JSON response, stripping the URL from transport errors.
func ask(ctx context.Context, cfg *config.Config, method, address string, body []byte, into any) error {
	ctx, cancel := context.WithTimeout(ctx, asking)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "icebath-agent-osv-check/1.0")
	resp, err := httpx.Client(cfg.Getenv, asking).Do(req)
	if err != nil {
		return fmt.Errorf("could not reach OSV: %w", httpx.Unaddressed(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("OSV returned %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, answerMost))
	if err != nil {
		return fmt.Errorf("could not read OSV response: %w", err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return errors.New("OSV returned an unexpected JSON response format")
	}
	return nil
}

// shelved stores a cached advisory with its expiration timestamp.
type shelved struct {
	Expiry   float64  `json:"expiry"`
	Advisory Advisory `json:"advisory"`
}

type shelf struct {
	Version int                `json:"version"`
	Entries map[string]shelved `json:"entries"`
}

// shelfVersion is the schema version for osv_advisories.json. Older cache files are ignored and rewritten.
const shelfVersion = 2

func shelfPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "osv_advisories.json")
}

// shelfMu serializes in-process writes to osv_advisories.json.
var shelfMu sync.Mutex

// loadRecordsLocked reads cached advisories from disk, returning an empty map if missing or invalid.
func loadRecordsLocked(path string) map[string]shelved {
	data, err := os.ReadFile(path)
	var disk shelf
	if err != nil || json.Unmarshal(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF")), &disk) != nil || disk.Version != shelfVersion ||
		disk.Entries == nil {
		return map[string]shelved{}
	}
	return disk.Entries
}

// loadRecords reads cached advisories from disk without waiting on the writer mutex.
func loadRecords(path string) map[string]shelved {
	return loadRecordsLocked(path)
}

// recorded returns advisories for ids from the profile cache or by fetching missing ones concurrently from OSV.
func recorded(ctx context.Context, cfg *config.Config, ids []string) map[string]Advisory {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	out := map[string]Advisory{}
	if len(ids) == 0 {
		return out
	}
	path := shelfPath(cfg)
	now := float64(time.Now().UnixNano()) / 1e9
	disk := loadRecords(path)
	var missing []string
	for _, id := range ids {
		if entry, ok := disk[id]; ok && now < entry.Expiry {
			out[id] = entry.Advisory
			continue
		}
		missing = append(missing, id)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	read := map[string]Advisory{}
	slots := make(chan struct{}, readers)
	for _, id := range missing {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			advisory, err := record(ctx, cfg, id)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				log.Debug().Str("advisory", id).Err(err).Msg("Could not fetch OSV advisory, falling back to ID only")
				out[id] = Advisory{ID: id, Malware: strings.HasPrefix(id, "MAL-")}
				return
			}
			out[id], read[id] = advisory, advisory
		}()
	}
	wg.Wait()
	if ttl := cfg.GetDuration(osvconfig.CacheTTL); len(read) > 0 && ttl > 0 {
		keepRecords(path, read, now, now+ttl.Seconds())
	}
	return out
}

// keepRecords merges newly fetched advisories into the disk cache atomically with owner-only permissions, pruning expired entries
// and enforcing keptRecords. It skips writing if the file lock cannot be acquired.
func keepRecords(path string, read map[string]Advisory, now, expiry float64) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Skipped saving OSV advisory cache because its directory could not be created")
		return
	}
	release, err := fsx.Lock(context.Background(), path+".lock", cacheLockWait)
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Skipped saving OSV advisory cache because the file lock could not be acquired")
		return
	}
	defer release()
	shelfMu.Lock()
	defer shelfMu.Unlock()
	entries := loadRecordsLocked(path)
	for id, advisory := range read {
		entries[id] = shelved{Expiry: expiry, Advisory: advisory}
	}
	maps.DeleteFunc(entries, func(_ string, s shelved) bool { return s.Expiry <= now })
	if over := len(entries) - keptRecords; over > 0 {
		ids := slices.SortedFunc(maps.Keys(entries), func(a, b string) int {
			return cmp.Or(cmp.Compare(entries[a].Expiry, entries[b].Expiry), strings.Compare(a, b))
		})
		for _, id := range ids[:over] {
			delete(entries, id)
		}
	}
	data, err := json.Marshal(shelf{Version: shelfVersion, Entries: entries})
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Failed to save OSV advisory cache")
	}
}

// Maximum cached advisories stored on disk.
const keptRecords = 2048

// osvRecord models the subset of OSV vulnerability JSON fields used by Audit.
type osvRecord struct {
	ID      string   `json:"id"`
	Summary string   `json:"summary"`
	Details string   `json:"details"`
	Aliases []string `json:"aliases"`
	// Withdrawn is the withdrawal timestamp, or empty if the advisory is still active.
	Withdrawn        string           `json:"withdrawn"`
	DatabaseSpecific map[string]any   `json:"database_specific"`
	Severity         []scored         `json:"severity"`
	Affected         []affectedRecord `json:"affected"`
}

type scored struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}

type affectedRecord struct {
	Package struct {
		Ecosystem string `json:"ecosystem"`
		Name      string `json:"name"`
	} `json:"package"`
	EcosystemSpecific map[string]any `json:"ecosystem_specific"`
	DatabaseSpecific  map[string]any `json:"database_specific"`
	Severity          []scored       `json:"severity"`
	Ranges            []struct {
		// Range type: version ranges (SEMVER, ECOSYSTEM) or repository commits (GIT).
		Type   string              `json:"type"`
		Events []map[string]string `json:"events"`
	} `json:"ranges"`
}

// record fetches a single OSV advisory by ID.
func record(ctx context.Context, cfg *config.Config, id string) (Advisory, error) {
	var r osvRecord
	if err := ask(ctx, cfg, http.MethodGet, base(cfg)+"/vulns/"+url.PathEscape(id), nil, &r); err != nil {
		return Advisory{}, err
	}
	summary := cmp.Or(strings.TrimSpace(r.Summary), strings.TrimSpace(r.Details))
	named := cmp.Or(r.ID, id)
	advisory := Advisory{ID: named, Aliases: r.Aliases, Severity: graded(r), Summary: strings.TrimSpace(summary), Fixes: fixes(r),
		Malware: strings.HasPrefix(named, "MAL-"), Withdrawn: strings.TrimSpace(r.Withdrawn) != ""}
	// Records without a severity (such as Go advisories) inherit severity from their GHSA alias.
	for _, alias := range r.Aliases {
		if advisory.Severity != "" || !strings.HasPrefix(alias, "GHSA-") {
			continue
		}
		var other osvRecord
		if ask(ctx, cfg, http.MethodGet, base(cfg)+"/vulns/"+url.PathEscape(alias), nil, &other) == nil {
			advisory.Severity = graded(other)
		}
	}
	return advisory, nil
}

// Recognized OSV severity grade strings.
var grades = []string{"CRITICAL", "HIGH", "MODERATE", "MEDIUM", "LOW"}

// graded determines severity from database or ecosystem fields or CVSS v3 base scores, normalizing MEDIUM to MODERATE.
func graded(r osvRecord) string {
	candidates := []any{r.DatabaseSpecific["severity"]}
	for _, a := range r.Affected {
		candidates = append(candidates, a.EcosystemSpecific["severity"], a.DatabaseSpecific["severity"])
	}
	for _, candidate := range candidates {
		text, _ := candidate.(string)
		grade := strings.ToUpper(strings.TrimSpace(text))
		if slices.Contains(grades, grade) {
			if grade == "MEDIUM" {
				grade = "MODERATE"
			}
			return grade
		}
	}
	vectors := slices.Clone(r.Severity)
	for _, a := range r.Affected {
		vectors = append(vectors, a.Severity...)
	}
	for _, v := range vectors {
		if v.Type != "CVSS_V3" {
			continue
		}
		if score, ok := cvss3(v.Score); ok {
			switch {
			case score >= 9:
				return "CRITICAL"
			case score >= 7:
				return "HIGH"
			case score >= 4:
				return "MODERATE"
			case score > 0:
				return "LOW"
			}
			return ""
		}
	}
	return ""
}

// fixes extracts fixed versions per affected package in advisory order, skipping GIT commit ranges.
func fixes(r osvRecord) map[string][]string {
	out := map[string][]string{}
	for _, a := range r.Affected {
		if strings.TrimSpace(a.Package.Name) == "" {
			continue
		}
		key := packageKey(a.Package.Ecosystem, a.Package.Name)
		for _, rng := range a.Ranges {
			if rng.Type != "SEMVER" && rng.Type != "ECOSYSTEM" {
				continue
			}
			for _, event := range rng.Events {
				if version := strings.TrimSpace(event["fixed"]); version != "" && !slices.Contains(out[key], version) {
					out[key] = append(out[key], version)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// CVSS v3 base metric weights.
var weights = sync.OnceValue(func() map[string]map[string]float64 {
	return map[string]map[string]float64{
		"AV": {"N": 0.85, "A": 0.62, "L": 0.55, "P": 0.2},
		"AC": {"L": 0.77, "H": 0.44},
		"UI": {"N": 0.85, "R": 0.62},
		"C":  {"H": 0.56, "L": 0.22, "N": 0},
		"I":  {"H": 0.56, "L": 0.22, "N": 0},
		"A":  {"H": 0.56, "L": 0.22, "N": 0},
	}
})

// cvss3 computes the CVSS 3.0 or 3.1 base score for vector, returning false if invalid.
func cvss3(vector string) (float64, bool) {
	parts := strings.Split(strings.TrimSpace(vector), "/")
	if len(parts) == 0 || !strings.HasPrefix(parts[0], "CVSS:3") {
		return 0, false
	}
	metrics := map[string]string{}
	for _, part := range parts[1:] {
		if name, value, ok := strings.Cut(part, ":"); ok {
			metrics[name] = value
		}
	}
	changed := metrics["S"] == "C"
	if metrics["S"] != "C" && metrics["S"] != "U" {
		return 0, false
	}
	value := map[string]float64{}
	for metric, table := range weights() {
		weight, ok := table[metrics[metric]]
		if !ok {
			return 0, false
		}
		value[metric] = weight
	}
	privileges := map[string]float64{"N": 0.85, "L": 0.62, "H": 0.27}
	if changed {
		privileges["L"], privileges["H"] = 0.68, 0.5
	}
	pr, ok := privileges[metrics["PR"]]
	if !ok {
		return 0, false
	}
	iss := 1 - (1-value["C"])*(1-value["I"])*(1-value["A"])
	impact := 6.42 * iss
	if changed {
		impact = 7.52*(iss-0.029) - 3.25*math.Pow(iss-0.02, 15)
	}
	if impact <= 0 {
		return 0, true
	}
	exploitability := 8.22 * value["AV"] * value["AC"] * pr * value["UI"]
	if changed {
		return roundUp(math.Min(1.08*(impact+exploitability), 10)), true
	}
	return roundUp(math.Min(impact+exploitability, 10)), true
}

// roundUp implements CVSS 3.1 roundup to one decimal place without floating-point drift.
func roundUp(score float64) float64 {
	whole := math.Round(score * 100000)
	if math.Mod(whole, 10000) == 0 {
		return whole / 100000
	}
	return (math.Floor(whole/10000) + 1) / 10
}
