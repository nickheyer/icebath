package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/document"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webareaconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const toolset = "web"

// Tool names registered by the web package.
const (
	Search  = "web_search"
	Extract = "web_extract"
)

// maxURLs limits the number of URLs per web_extract call.
const maxURLs = 5

type registrant struct {
	backends *web.Registry
	memo     *memo
	// index serializes reads and writes to the page cache index.
	index sync.Mutex
	// debug records tool telemetry when tools.web.debug is enabled.
	debug *tools.Journal
	// documents extracts text from PDF and office document responses.
	documents *document.Reader
	// terminal translates saved cache file paths for the session's command environment.
	terminal *terminal.Terminal
}

// Register registers web_search and web_extract and returns a web.Reader.
func Register(registry *tools.Registry, backends *web.Registry, host *terminal.Terminal) web.Reader {
	r := &registrant{backends: backends, memo: newMemo(), debug: &tools.Journal{Name: "web_tools"}, documents: document.New(), terminal: host}
	registry.Register(r)
	return r
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name:     Search,
			Toolset:  toolset,
			Title:    "Web search",
			About:    "Search the web",
			Group:    "Web",
			Icon:     tools.IconSearch,
			Subject:  "query",
			ViewKind: tools.ViewSearchResults,
			Schema: tools.Schema(
				`Search the web: returns titles, URLs and snippets (5 by default). Read pages with web_extract. The query is passed through to the configured backend, so operators such as site:domain, filetype:pdf, intitle:word, -term, and "exact phrase" may work when the backend supports them.`,
				[]string{"query"},
				map[string]any{
					"query": tools.Property("string", `The search query to look up on the web. You may include backend-supported operators such as site:example.com, filetype:pdf, intitle:word, -term, or "exact phrase".`),
					"limit": map[string]any{"type": "integer", "description": "Maximum number of results to return. Defaults to 5.", "minimum": 1, "maximum": 100, "default": 5},
				},
			),
			Handler:        r.search,
			Returns:        tools.Shape(web.Results{}),
			Check:          r.available,
			Lacks:          lacksService,
			MaxResultChars: 100_000,
			// Public web content is untrusted and read-only.
			Effect:    tools.ReadOnly,
			Parallel:  true,
			Untrusted: true,
			Search:    tools.Listed,
			Basic:     true,
			// Count each call toward the per-turn search cap.
			Counted: func(map[string]any) (string, int) { return tools.CapSearches, 1 },
			// Preserve full output for UI card rendering.
			Preview: tools.Preview{Whole: true},
			Summary: searchSummary,
		},
		{
			Name:           Extract,
			Toolset:        toolset,
			Title:          "Read web page",
			About:          "Read the text of web pages and online PDFs",
			Group:          "Web",
			Icon:           tools.IconFetch,
			ViewKind:       tools.ViewFileRead,
			Schema:         extractSchema(nil),
			Dynamic:        extractSchema,
			Handler:        r.extract,
			Returns:        extractReturns(),
			Check:          r.available,
			Lacks:          lacksService,
			MaxResultChars: 100_000,
			// Per-URL failures are returned inside the JSON result.
			Effect:    tools.ReadOnly,
			Parallel:  true,
			Untrusted: true,
			Fallible:  true,
			Search:    tools.Listed,
			// Truncate long page results in transcript previews.
			Preview: tools.Preview{Long: true},
			Summary: extractSummary,
		},
	}
}

// searchSummary formats the one-line summary for a pruned web_search result.
func searchSummary(args map[string]any, content string, length, _ int) string {
	return fmt.Sprintf("[web_search] query='%s' (%s chars result)", tools.SummaryText(args, "query", "?"), strs.Thousands(length)) +
		tools.SummaryFailure(content)
}

// extractSummary formats the one-line summary for a pruned web_extract result.
func extractSummary(args map[string]any, content string, length, _ int) string {
	urls, _ := args["urls"].([]any)
	first := "?"
	if len(urls) > 0 {
		switch u := urls[0].(type) {
		case string:
			first = u
		case map[string]any:
			first = tools.SummaryText(u, "url", tools.SummaryText(u, "href", "?"))
		}
	}
	if len(urls) > 1 {
		first += fmt.Sprintf(" (+%d more)", len(urls)-1)
	}
	return "[web_extract] " + first + " (" + strs.Thousands(length) + " chars)" + tools.SummaryFailure(content)
}

// extractSchema builds the web_extract schema using the profile's configured character limit.
func extractSchema(env *tools.Env) map[string]any {
	budget := webconfig.CharLimit
	if env != nil && env.Config != nil {
		budget = env.Config.GetInt(webconfig.ExtractCharLimit)
	}
	limit := strconv.Itoa(budget)
	return tools.Schema(
		"Extract content from web page URLs. Returns clean page content in markdown/text (no LLM summarization, so it is fast). Also works with PDF URLs (arxiv papers, documents): pass the PDF link directly. Pages within the char budget (default "+limit+") return whole, and larger pages return a head+tail window with a footer telling you the full text's saved file path and the read_file call to page through the omitted middle. Inline images appear as [IMAGE: alt] markers, and real image URLs are kept as links. If a URL fails, times out, or needs JS, login or clicks, use a browser tool instead.",
		[]string{"urls"},
		map[string]any{
			"urls":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "List of URLs to extract content from (max 5 URLs per call)", "maxItems": maxURLs},
			"char_limit": map[string]any{"type": "integer", "description": "Optional per-page character budget sent back (default " + limit + "). Pages larger than this are head+tail truncated with the full text stored to disk. Raise it when you need more of a long page inline.", "minimum": webconfig.MinCharLimit},
		},
	)
}

// available reports whether at least one web backend is ready for env.Config.
func (r *registrant) available(env *tools.Env) bool {
	return r.backends.Read(env.Config).Available(env.Config)
}

func (r *registrant) search(ctx context.Context, call *tools.Call) string {
	cfg := call.Env.Config
	query := text(call.Args["query"])
	limit := 5
	if value, ok := call.Args["limit"]; ok && value != nil {
		if n, ok := whole(value); ok {
			limit = min(max(n, 1), 100)
		}
	}
	record := map[string]any{"parameters": map[string]any{"query": query, "limit": limit}, "error": nil, "results_count": 0, "original_response_size": 0, "final_response_size": 0}
	if ctx.Err() != nil {
		return failure("Interrupted", map[string]any{"success": false})
	}
	backend, err := r.backends.Serving(cfg, web.Searching)
	if err != nil {
		result := indented(web.Failed(err.Error()))
		record["final_response_size"] = utf8.RuneCountInString(result)
		r.debug.Record(cfg, webconfig.Debug, "web_search_tool", record)
		return result
	}
	results, err := r.answer(ctx, call, backend, query, limit)
	if err != nil {
		message := "Error searching web: " + err.Error()
		record["error"] = message
		r.debug.Record(cfg, webconfig.Debug, "web_search_tool", record)
		return failure(message, nil)
	}
	if results.Data != nil {
		record["results_count"] = len(results.Data.Web)
	}
	result := indented(results)
	record["final_response_size"] = utf8.RuneCountInString(result)
	r.debug.Record(cfg, webconfig.Debug, "web_search_tool", record)
	return result
}

func (r *registrant) extract(ctx context.Context, call *tools.Call) string {
	cfg := call.Env.Config
	items, _ := call.Args["urls"].([]any)
	// Reject oversized batches up front instead of silently dropping URLs.
	if len(items) > maxURLs {
		return tools.JSON(map[string]any{"success": false, "error": fmt.Sprintf("Too many URLs (%d provided; maximum is %d per call). "+
			"Split them across multiple calls.", len(items), maxURLs)})
	}
	asked, blocked := validate(cfg, items)
	if blocked {
		return tools.JSON(map[string]any{"success": false, "error": "Blocked: URL contains what appears to be an API key or token. Secrets must not be sent in URLs."})
	}
	charLimit := r.charLimit(cfg, call.Args["char_limit"])
	record := map[string]any{"parameters": map[string]any{"urls": asked.urls, "format": "markdown", "char_limit": call.Args["char_limit"]}, "error": nil,
		"pages_extracted": 0, "pages_truncated": 0, "original_response_size": 0, "final_response_size": 0, "truncation_metrics": []any{}, "processing_applied": []any{}}
	fixed, safe, positions := r.screened(cfg, asked)
	var pages []*web.Page
	if len(safe) > 0 {
		backend, err := r.backends.Serving(cfg, web.Reading)
		if err != nil {
			return tools.JSON(web.Failed(err.Error()))
		}
		if pages, err = r.pages(ctx, call, backend, safe, "markdown"); err != nil {
			message := "Error extracting content: " + err.Error()
			record["error"] = message
			r.debug.Record(cfg, webconfig.Debug, "web_extract_tool", record)
			return failure(message, nil)
		}
	}
	if len(fixed) > 0 {
		pages = merge(len(items), fixed, positions, safe, pages)
	}
	record["pages_extracted"] = len(pages)
	record["original_response_size"] = len(tools.JSON(map[string]any{"results": rows(pages)}))
	record["processing_applied"] = []any{"truncate_and_store"}
	r.truncate(cfg, pages, charLimit, record)
	result := failure("Content was inaccessible or not found", nil)
	if trimmed := rows(pages); len(trimmed) > 0 {
		result = indented(map[string]any{"results": trimmed})
	}
	result = images(result)
	record["final_response_size"] = utf8.RuneCountInString(result)
	record["processing_applied"] = []any{"truncate_and_store", "base64_image_conversion"}
	r.debug.Record(cfg, webconfig.Debug, "web_extract_tool", record)
	return result
}

// wanted holds normalized request URLs, their original indices, and per-index errors for invalid items.
type wanted struct {
	urls      []string
	positions []int
	invalid   map[int]*web.Page
}

// validate parses URL items and rejects the entire batch if any URL appears to contain a secret.
func validate(cfg *config.Config, items []any) (wanted, bool) {
	out := wanted{invalid: map[int]*web.Page{}}
	for i, item := range items {
		url := itemURL(item)
		if url == "" {
			out.invalid[i] = web.Unread("", "Invalid URL item at index "+strconv.Itoa(i)+": expected a URL string or an object with a string 'url' or 'href' field")
			continue
		}
		normalized := web.NormalizeURL(url)
		if web.CarriesSecret(cfg, url) || web.CarriesSecret(cfg, normalized) {
			return wanted{}, true
		}
		out.urls = append(out.urls, normalized)
		out.positions = append(out.positions, i)
	}
	return out, false
}

// itemURL extracts a URL string from a string item or an object's url/href field.
func itemURL(item any) string {
	if object, ok := item.(map[string]any); ok {
		item = object["url"]
		if !config.Truthy(item) {
			item = object["href"]
		}
	}
	url, _ := item.(string)
	return strings.TrimSpace(url)
}

// merge combines fixed error pages and fetched pages in original request order.
func merge(total int, fixed map[int]*web.Page, positions []int, urls []string, read []*web.Page) []*web.Page {
	out := make([]*web.Page, total)
	for position, page := range fixed {
		out[position] = page
	}
	for i, position := range positions {
		if i < len(read) {
			out[position] = read[i]
		} else {
			out[position] = web.Unread(urls[i], "Extract backend did not return a result for this URL")
		}
	}
	return out
}

// rows formats extracted pages into JSON-serializable result entries.
func rows(pages []*web.Page) []any {
	out := make([]any, 0, len(pages))
	for _, page := range pages {
		if page == nil {
			continue
		}
		row := map[string]any{"url": page.URL, "title": page.Title, "content": page.Content, "error": nil}
		if page.Error != "" {
			row["error"] = page.Error
		}
		if page.Blocked != nil {
			row["blocked_by_policy"] = map[string]any{"host": page.Blocked.Host, "rule": page.Blocked.Rule, "source": page.Blocked.Source}
		}
		if page.Stored != "" {
			row["stored_path"] = page.Stored
		}
		out = append(out, row)
	}
	return out
}

// charLimit resolves the per-page character limit from the tool argument or profile config.
func (r *registrant) charLimit(cfg *config.Config, value any) int {
	if n, ok := whole(value); ok {
		return min(max(n, webconfig.MinCharLimit), webconfig.MaxCharLimit)
	}
	return cfg.GetInt(webconfig.ExtractCharLimit)
}

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// wholeText matches a signed base-10 integer, compiled on first use.
var wholeText = lazyRegexp(`^[+-]?\d+$`)

// whole parses an integer from a float64, bool, or numeric string.
func whole(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return int(v), true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case string:
		if text := strings.TrimSpace(v); wholeText().MatchString(text) {
			n, err := strconv.Atoi(text)
			return n, err == nil
		}
	}
	return 0, false
}

// text converts a string, bool, or float64 argument to string.
func text(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

// failure formats a bounded JSON error response.
func failure(message string, extra map[string]any) string {
	fields := map[string]any{"error": tools.BoundError(message)}
	for key, value := range extra {
		fields[key] = value
	}
	return tools.JSON(fields)
}

// indented encodes value as two-space indented JSON without HTML escaping.
func indented(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return tools.ErrorResult(err)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// extractReturns is the shape of a web_extract result: one row per address, with the file holding the whole page when the row keeps
// only part of it.
func extractReturns() map[string]any {
	row := tools.Returned("", []string{"url", "title", "content", "error"}, map[string]any{
		"url":     tools.Property("string", "Address the page was read from."),
		"title":   tools.Property("string", "Title of the page."),
		"content": tools.Property("string", "Text of the page as markdown, its head and tail when it is longer than the limit."),
		"error":   map[string]any{"type": []any{"string", "null"}, "description": "Why the page could not be read."},
		"blocked_by_policy": tools.Returned("Website rule that refused the address.", []string{"host", "rule", "source"}, map[string]any{
			"host":   tools.Property("string", "Host refused."),
			"rule":   tools.Property("string", "Rule that refused it."),
			"source": tools.Property("string", "Where the rule comes from."),
		}),
		"stored_path": tools.SavedFile("File holding the whole page when content keeps only part of it."),
	})
	return tools.Returned("", []string{"results"}, map[string]any{
		"results": map[string]any{"type": "array", "description": "One row per address, in the order asked.", "items": row},
	})
}

// lacksService explains why web tools are unavailable.
func lacksService(*tools.Env) string { return "Requires a configured web search service." }

// Groups registers the Web tool group and its settings area.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{
		Title: "Web",
		Order: 30,
		Link: &tools.GroupLink{
			ConfigSection: webareaconfig.Key,
			Label:         "Web search",
			Guidance:      "Choose the service that searches the web and reads pages with /web.",
			SlashCommand:  "web",
		},
	}}
}
