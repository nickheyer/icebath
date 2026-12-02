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

	"github.com/nickheyer/icebath/v2/internal/config"
	osvconfig "github.com/nickheyer/icebath/v2/internal/osv/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// One package of an ecosystem OSV knows, at the version installed, each as that ecosystem writes it: Go, npm, PyPI, crates.io
type Package struct {
	Ecosystem, Name, Version string
}

// One advisory OSV holds of a package
type Advisory struct {
	ID string `json:"id"`
	// Other names of it, such as its CVE
	Aliases []string `json:"aliases,omitempty"`
	// How serious its record grades it: CRITICAL, HIGH, MODERATE or LOW, empty when it grades it nowhere
	Severity string `json:"severity,omitempty"`
	Summary  string `json:"summary,omitempty"`
	// Versions that fix it, in the order the record names them
	Fixed []string `json:"fixed,omitempty"`
	// Malware rather than a flaw: a record of the MAL series
	Malware bool `json:"malware,omitempty"`
}

// Page of the advisory a person reads
func Page(id string) string {
	return "https://osv.dev/vulnerability/" + url.PathEscape(id)
}

const (
	// Most packages one batch asks about, as OSV takes them
	batchMost = 1000
	// Advisories read at the same time
	readers = 8
	// Longest one request to OSV takes
	asking = 20 * time.Second
	// Most bytes of one answer of OSV read
	answerMost = 32 << 20
)

// Start of the addresses of OSV's API, as the service address of the malware check names its query: the batch query and the records
// are beside it
func base(cfg *config.Config) string {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.GetString(osvconfig.Endpoint)), "/")
	return strings.TrimSuffix(endpoint, "/query")
}

// Advisories OSV holds of each package at its version, by the place of the package in the list, a package of none left out: asked in
// batches through the proxy and authorities of the profile's environment, each advisory read at most once and kept in the profile's cache
// for as long as the answers of the malware check are. An advisory whose record could not be read is told by its id alone; a batch that
// could not be asked fails the whole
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
		for _, id := range slices.Compact(slices.Sorted(slices.Values(list))) {
			out[i] = append(out[i], read[id])
		}
	}
	return out, nil
}

// One question of a batch as OSV takes it, the page of its answer to go on from when OSV split it
type question struct {
	Package struct {
		Name      string `json:"name"`
		Ecosystem string `json:"ecosystem"`
	} `json:"package"`
	Version   string `json:"version,omitempty"`
	PageToken string `json:"page_token,omitempty"`
}

// Ids of the advisories of each package of one batch, by its place in the batch, every page of an answer OSV split read
func batch(ctx context.Context, cfg *config.Config, packages []Package) ([][]string, error) {
	out := make([][]string, len(packages))
	queries := make([]question, len(packages))
	asked := make([]int, len(packages))
	for i, p := range packages {
		queries[i].Package.Name, queries[i].Package.Ecosystem, queries[i].Version = p.Name, p.Ecosystem, p.Version
		asked[i] = i
	}
	for len(queries) > 0 {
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

// Posts the payload to OSV as JSON and reads its answer into the value
func post(ctx context.Context, cfg *config.Config, address string, payload, into any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return ask(ctx, cfg, http.MethodPost, address, body, into)
}

// Asks OSV once and reads its JSON answer into the value: a failure says what went wrong without the address, which a setting may write
// with a reference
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
		return fmt.Errorf("OSV could not be reached: %w.", httpx.Unaddressed(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("OSV answered %d %s.", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, answerMost))
	if err != nil {
		return fmt.Errorf("The answer of OSV could not be read: %w.", err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return errors.New("OSV answered with something that is not the JSON of its API.")
	}
	return nil
}

// One advisory kept on disk, and when it expires
type shelved struct {
	Expiry   float64  `json:"expiry"`
	Advisory Advisory `json:"advisory"`
}

type shelf struct {
	Version int                `json:"version"`
	Entries map[string]shelved `json:"entries"`
}

func shelfPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "osv_advisories.json")
}

// Advisories kept on disk, none when the file is missing or unreadable
func loadRecords(path string) map[string]shelved {
	data, err := os.ReadFile(path)
	var disk shelf
	if err != nil || json.Unmarshal(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF")), &disk) != nil || disk.Version != 1 || disk.Entries == nil {
		return map[string]shelved{}
	}
	return disk.Entries
}

// The advisories of the ids, each read from the profile's cache while it is kept there and else from OSV, eight at a time, those read
// kept for the lifetime of the answers of the malware check; one whose record could not be read stands as its id alone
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
				log.Debug().Str("advisory", id).Err(err).Msg("An OSV advisory could not be read, so it is told by its id alone")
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

// Keeps the advisories read, read again from disk first so another process's stay, the expired ones and the oldest beyond the cap dropped
func keepRecords(path string, read map[string]Advisory, now, expiry float64) {
	entries := loadRecords(path)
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
	data, err := json.Marshal(shelf{Version: 1, Entries: entries})
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Failed to save the OSV advisories")
	}
}

// Most advisories the cache keeps
const keptRecords = 2048

// The record of one advisory as OSV writes it, the parts of it the audit reads
type osvRecord struct {
	ID               string           `json:"id"`
	Summary          string           `json:"summary"`
	Details          string           `json:"details"`
	Aliases          []string         `json:"aliases"`
	DatabaseSpecific map[string]any   `json:"database_specific"`
	Severity         []scored         `json:"severity"`
	Affected         []affectedRecord `json:"affected"`
}

type scored struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}

type affectedRecord struct {
	EcosystemSpecific map[string]any `json:"ecosystem_specific"`
	DatabaseSpecific  map[string]any `json:"database_specific"`
	Severity          []scored       `json:"severity"`
	Ranges            []struct {
		Events []map[string]string `json:"events"`
	} `json:"ranges"`
}

// The advisory of the id as OSV's record of it says
func record(ctx context.Context, cfg *config.Config, id string) (Advisory, error) {
	var r osvRecord
	if err := ask(ctx, cfg, http.MethodGet, base(cfg)+"/vulns/"+url.PathEscape(id), nil, &r); err != nil {
		return Advisory{}, err
	}
	summary := strings.TrimSpace(r.Summary)
	if summary == "" {
		summary, _, _ = strings.Cut(strings.TrimSpace(r.Details), "\n")
	}
	named := cmp.Or(r.ID, id)
	advisory := Advisory{ID: named, Aliases: r.Aliases, Severity: graded(r), Summary: strings.TrimSpace(summary), Fixed: fixed(r),
		Malware: strings.HasPrefix(named, "MAL-")}
	// A record that grades nothing, as those of the Go database, takes the grade of the GitHub advisory it is also known as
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

// Grades of a record OSV's databases write
var grades = []string{"CRITICAL", "HIGH", "MODERATE", "MEDIUM", "LOW"}

// How serious the record grades the advisory: the grade of its database, then the one of an ecosystem it affects, then the grade the
// base score of its CVSS 3 vector comes to; MEDIUM written as MODERATE, empty when nothing grades it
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

// Versions that fix the advisory, as the ranges of the record name them, each once in the order they come
func fixed(r osvRecord) []string {
	var out []string
	for _, a := range r.Affected {
		for _, rng := range a.Ranges {
			for _, event := range rng.Events {
				if version, ok := event["fixed"]; ok && version != "" && !slices.Contains(out, version) {
					out = append(out, version)
				}
			}
		}
	}
	return out
}

// Weights of the values of the metrics of a CVSS 3 vector that the base score takes
var weights = map[string]map[string]float64{
	"AV": {"N": 0.85, "A": 0.62, "L": 0.55, "P": 0.2},
	"AC": {"L": 0.77, "H": 0.44},
	"UI": {"N": 0.85, "R": 0.62},
	"C":  {"H": 0.56, "L": 0.22, "N": 0},
	"I":  {"H": 0.56, "L": 0.22, "N": 0},
	"A":  {"H": 0.56, "L": 0.22, "N": 0},
}

// Base score of a CVSS 3.0 or 3.1 vector, as the specification computes it; false for a vector that is not one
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
	for metric, table := range weights {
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

// The smallest number of one decimal at or above the score, as CVSS 3.1 rounds it so that floating point never rounds a score up wrongly
func roundUp(score float64) float64 {
	whole := math.Round(score * 100000)
	if math.Mod(whole, 10000) == 0 {
		return whole / 100000
	}
	return (math.Floor(whole/10000) + 1) / 10
}
