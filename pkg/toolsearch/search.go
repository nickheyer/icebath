// Package toolsearch finds tools by what they say of themselves, for an agent offered more tools than its requests should carry: a catalog
// of the tools kept out of the requests, searched with BM25 over Porter2 stems, a listing of it that fits a budget of tokens, the entries
// of a call made through the bridge and the arguments of such a call checked against the tool's schema
package toolsearch

import (
	"math"
	"regexp"
	"slices"
	"strings"
)

// Names of the three tools that reach the tools found by search, which no other tool may take
const (
	SearchTool   = "tool_search"
	DescribeTool = "tool_describe"
	CallTool     = "tool_call"
)

// Whether the name is one of the three tools that reach those found by search
func Bridge(name string) bool {
	return name == SearchTool || name == DescribeTool || name == CallTool
}

// Most queries one search takes and most names one describe takes
const (
	MostQueries = 7
	MostNames   = 10
)

// Most entries one tool_call runs
const MostCalls = 10

// Where a tool found by search comes from, as the results say it
const (
	SourceMCP    = "mcp"
	SourcePlugin = "plugin"
)

// Prefix of the names of the tools of MCP servers, left out of what is searched so every such tool does not match the word mcp
const mcpPrefix = "mcp__"

var (
	tokenRun  = regexp.MustCompile(`[A-Za-z0-9]+`)
	nameSplit = regexp.MustCompile(`[_.:-]`)
)

// Lower case alphanumeric runs of the text, each stemmed, so what is indexed and what is asked meet
func Tokens(text string) []string {
	if text == "" {
		return nil
	}
	raw := tokenRun.FindAllString(text, -1)
	out := make([]string, 0, len(raw))
	for _, token := range raw {
		out = append(out, Stem(strings.ToLower(token)))
	}
	return out
}

// What of a tool is searched: the words of its name, its label when the name does not hold it, its description and the names of its
// parameters
func Text(name, label, description string, parameters []string) string {
	words := nameSplit.ReplaceAllString(strings.TrimPrefix(name, mcpPrefix), " ")
	extra := ""
	if label != "" && !slices.Contains(strings.Fields(words), label) {
		extra = label
	}
	return words + " " + extra + " " + description + " " + strings.Join(parameters, " ")
}

// One tool a search may find
type Entry struct {
	Name        string
	Description string
	// Where it comes from as the results say it, SourceMCP or SourcePlugin, and the toolset it is of
	Source, SourceName string
	// Word the listing groups it under, such as the name of its MCP server
	Label string
	// Names of its parameters at the top of its schema, in their order, and those every call must give
	Parameters, Required []string
	tokens               []string
}

// Tools a search looks through, with what BM25 counts over all of them
type Catalog struct {
	entries []Entry
	// Length of every entry and their mean, and how many entries hold each token
	lengths []int
	average float64
	holding map[string]int
}

// A catalog of the entries, each indexed by the stems of its searched text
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

// What the catalog holds, in the order the entries were given
func (c *Catalog) Entries() []Entry { return c.entries }

// How many entries the catalog holds
func (c *Catalog) Len() int { return len(c.entries) }

// BM25 parameters
const (
	bm25K1 = 1.5
	bm25B  = 0.75
)

// Inverse document frequency of a token held by that many of the n entries
func idf(held, n int) float64 {
	return math.Log(1 + (float64(n)-float64(held)+0.5)/(float64(held)+0.5))
}

// BM25 of the query's tokens against one entry's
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

// Token of the query fewest entries hold, the word that names what is wanted: an entry must hold it to be found
func (c *Catalog) gate(query []string) string {
	best, bestIDF := query[0], idf(c.holding[query[0]], len(c.entries))
	for _, token := range query[1:] {
		if v := idf(c.holding[token], len(c.entries)); v > bestIDF {
			best, bestIDF = token, v
		}
	}
	return best
}

// Share of the answerable terms of a query an entry must hold once the query has at least MinCovered of them, so a long query whose words
// are only scattered across tools finds nothing
const (
	Coverage   = 0.5
	MinCovered = 4
)

// Terms of the query any entry holds an entry must hold to be found
func required(answerable int) int {
	if answerable < MinCovered {
		return 1
	}
	return int(math.Ceil(float64(answerable) * Coverage))
}

// The entries that best answer the query, at most limit: one named exactly by the query first, then by BM25 among those that hold the
// query's rarest token and enough of its terms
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
