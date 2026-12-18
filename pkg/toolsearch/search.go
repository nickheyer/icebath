// Package toolsearch provides BM25 search over Porter2-stemmed tool metadata, token-budgeted catalog listings, bridge call parsing, and argument schema validation.
package toolsearch

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Bridge tool names reserved for deferred tool discovery and invocation.
const (
	SearchTool   = "tool_search"
	DescribeTool = "tool_describe"
	CallTool     = "tool_call"
)

// Bridge reports whether name is one of the deferred tool bridge tools.
func Bridge(name string) bool {
	return name == SearchTool || name == DescribeTool || name == CallTool
}

// Maximum query count per search call and maximum tool names per describe call.
const (
	MostQueries = 7
	MostNames   = 10
)

// MostCalls is the maximum number of invocations allowed in a single tool_call.
const MostCalls = 10

// Source types reported in search results.
const (
	SourceMCP    = "mcp"
	SourcePlugin = "plugin"
)

// Stripped before indexing so MCP tools do not all match the token "mcp".
const mcpPrefix = "mcp__"

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Token and tool name splitting patterns, compiled on first use.
var (
	tokenRun  = lazyRegexp(`[A-Za-z0-9]+`)
	nameSplit = lazyRegexp(`[_.:-]`)
)

// Tokens splits text into lowercase alphanumeric tokens and returns their Porter2 stems.
func Tokens(text string) []string {
	if text == "" {
		return nil
	}
	raw := tokenRun().FindAllString(text, -1)
	out := make([]string, 0, len(raw))
	for _, token := range raw {
		out = append(out, Stem(strings.ToLower(token)))
	}
	return out
}

// Text builds the searchable string for a tool from its name, label (if absent from the name), description, and parameter names.
func Text(name, label, description string, parameters []string) string {
	words := nameSplit().ReplaceAllString(strings.TrimPrefix(name, mcpPrefix), " ")
	extra := ""
	if label != "" && !slices.Contains(strings.Fields(words), label) {
		extra = label
	}
	return words + " " + extra + " " + description + " " + strings.Join(parameters, " ")
}

// Entry represents a searchable tool in a Catalog.
type Entry struct {
	Name        string
	Description string
	// Origin source type (SourceMCP or SourcePlugin) and toolset name.
	Source, SourceName string
	// Grouping label used in listings, such as the MCP server name.
	Label string
	// Top-level schema parameter names and required parameter names.
	Parameters, Required []string
	tokens               []string
}

// Catalog indexes tool entries for BM25 search.
type Catalog struct {
	entries []Entry
	// Document lengths, mean document length, and document frequencies per stem.
	lengths []int
	average float64
	holding map[string]int
}

// NewCatalog indexes entries by their stemmed searchable text.
func NewCatalog(entries []Entry) *Catalog {
	c := &Catalog{entries: make([]Entry, len(entries)), lengths: make([]int, len(entries)), holding: map[string]int{}}
	total := 0
	for i, entry := range entries {
		entry.tokens = Tokens(Text(entry.Name, entry.Label, entry.Description, entry.Parameters))
		c.entries[i] = entry
		c.lengths[i] = len(entry.tokens)
		total += c.lengths[i]
		seen := map[string]bool{}
		for _, token := range entry.tokens {
			if !seen[token] {
				seen[token] = true
				c.holding[token]++
			}
		}
	}
	c.average = float64(total) / math.Max(float64(len(entries)), 1)
	return c
}

// Entries returns the catalog's entries in input order.
func (c *Catalog) Entries() []Entry { return c.entries }

// Len returns the number of entries in the catalog.
func (c *Catalog) Len() int { return len(c.entries) }

// BM25 parameters
const (
	bm25K1 = 1.5
	bm25B  = 0.75
)

// idf computes the BM25 inverse document frequency for a term appearing in held of n entries.
func idf(held, n int) float64 {
	return math.Log(1 + (float64(n)-float64(held)+0.5)/(float64(held)+0.5))
}

// score computes the BM25 relevance score of query stems against entry i.
func (c *Catalog) score(query []string, i int) float64 {
	frequency := map[string]int{}
	for _, token := range c.entries[i].tokens {
		frequency[token]++
	}
	length := float64(c.lengths[i])
	score := 0.0
	for _, token := range query {
		held, tf := c.holding[token], frequency[token]
		if held == 0 || tf == 0 {
			continue
		}
		f := float64(tf)
		score += idf(held, len(c.entries)) * f * (bm25K1 + 1) / (f + bm25K1*(1-bm25B+bm25B*length/math.Max(c.average, 1)))
	}
	return score
}

// gate returns the rarest query stem (highest IDF), which matching entries must contain.
func (c *Catalog) gate(query []string) string {
	best, bestIDF := query[0], idf(c.holding[query[0]], len(c.entries))
	for _, token := range query[1:] {
		if v := idf(c.holding[token], len(c.entries)); v > bestIDF {
			best, bestIDF = token, v
		}
	}
	return best
}

// Minimum fraction of matched query stems required when at least MinCovered query stems exist in the catalog.
const (
	Coverage   = 0.5
	MinCovered = 4
)

// required returns the minimum number of answerable query stems an entry must contain.
func required(answerable int) int {
	if answerable < MinCovered {
		return 1
	}
	return int(math.Ceil(float64(answerable) * Coverage))
}

// Search returns up to limit matching entries, prioritizing exact name matches followed by BM25 score among entries containing the rarest stem and sufficient coverage.
func (c *Catalog) Search(query string, limit int) []Entry {
	var tokens []string
	if len(c.entries) > 0 && limit > 0 {
		tokens = Tokens(query)
	}
	if len(tokens) == 0 {
		return nil
	}
	gate := c.gate(tokens)
	answerable := map[string]bool{}
	for _, token := range tokens {
		if c.holding[token] > 0 {
			answerable[token] = true
		}
	}
	least := required(len(answerable))
	exact := strings.ToLower(strings.TrimSpace(query))
	type scored struct {
		score float64
		index int
	}
	var hits []scored
	for i, entry := range c.entries {
		if strings.ToLower(entry.Name) == exact {
			hits = append(hits, scored{math.Inf(1), i})
			continue
		}
		held := map[string]bool{}
		for _, token := range entry.tokens {
			held[token] = true
		}
		if !held[gate] {
			continue
		}
		covered := 0
		for token := range answerable {
			if held[token] {
				covered++
			}
		}
		if covered >= least {
			hits = append(hits, scored{c.score(tokens, i), i})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int {
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return 0
	})
	out := make([]Entry, 0, min(len(hits), limit))
	for _, hit := range hits[:min(len(hits), limit)] {
		out = append(out, c.entries[hit.index])
	}
	return out
}
