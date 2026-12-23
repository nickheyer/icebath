package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	xsearchconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/xsearch/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai/hosted"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Name identifies the x_search tool.
const Name = "x_search"

// maxHandles is the handle limit for one search filter.
const maxHandles = 10

const description = "Search X (Twitter) posts, profiles and threads via xAI's built-in X Search. Read-only discovery only: use this for current " +
	"discussion, reactions, or claims on public X rather than general web pages. Do not use it to post, reply, like, DM, upload media, delete, " +
	"or inspect the user's authenticated X account; those require a separate authenticated X API integration. Available " +
	"when xAI credentials are configured (SuperGrok OAuth or XAI_API_KEY)."

type registrant struct {
	providers *provider.Registry
	creds     *credentials.Registry
	chooser   hosted.Chooser
}

// Register registers the x_search tool. chooser selects the xAI model for each search.
func Register(registry *tools.Registry, providers *provider.Registry, creds *credentials.Registry, chooser hosted.Chooser) {
	registry.Register(registrant{providers, creds, chooser})
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:     Name,
		Toolset:  "x_search",
		Title:    "X search",
		About:    "Search X posts, profiles, and threads",
		Group:    "X search",
		Icon:     tools.IconSearch,
		Subject:  "query",
		ViewKind: tools.ViewSearchResults,
		Schema: tools.Schema(description, []string{"query"}, map[string]any{
			"query": tools.Property("string", "What to look up on X."),
			"allowed_x_handles": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "Optional list of X handles to include exclusively (max 10)."},
			"excluded_x_handles": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "Optional list of X handles to exclude (max 10)."},
			"from_date": tools.Property("string", "Optional start date in YYYY-MM-DD format."),
			"to_date":   tools.Property("string", "Optional end date in YYYY-MM-DD format."),
			"enable_image_understanding": map[string]any{"type": "boolean",
				"description": "Whether xAI should analyze images attached to matching X posts.", "default": false},
			"enable_video_understanding": map[string]any{"type": "boolean",
				"description": "Whether xAI should analyze videos attached to matching X posts.", "default": false},
		}),
		Handler:        tools.Bind(r.search),
		Returns:        tools.Shape(found{}),
		Check:          r.ready,
		Lacks:          func(*tools.Env) string { return "Requires a connected xAI account." },
		MaxResultChars: 100000,
	}}
}

// bearer returns the xAI credentials for a search, preferring the API key.
func (r registrant) bearer(ctx context.Context, cfg *config.Config) (web.Bearer, bool) {
	return web.Borrow(ctx, r.providers, r.creds, cfg, xsearchconfig.Lender, true)
}

// ready reports whether stored xAI credentials exist for this profile without refreshing them.
func (r registrant) ready(env *tools.Env) bool {
	_, ok := web.ViewBorrowed(r.providers, r.creds, env.Config, xsearchconfig.Lender, true)
	return ok
}

type arguments struct {
	Query    string  `json:"query"`
	Allowed  handles `json:"allowed_x_handles"`
	Excluded handles `json:"excluded_x_handles"`
	From     string  `json:"from_date"`
	To       string  `json:"to_date"`
	Images   bool    `json:"enable_image_understanding"`
	Videos   bool    `json:"enable_video_understanding"`
}

// handles unmarshals either a JSON string array or a single handle string.
type handles []web.Text

func (h *handles) UnmarshalJSON(data []byte) error {
	if json.Unmarshal(data, (*[]web.Text)(h)) == nil {
		return nil
	}
	var one web.Text
	if err := json.Unmarshal(data, &one); err != nil {
		return err
	}
	*h = handles{one}
	return nil
}

// clean trims whitespace and leading @ prefixes, drops blank entries, and enforces maxHandles.
func (h handles) clean(field string) ([]string, error) {
	var out []string
	for _, handle := range h {
		if name := strings.TrimLeft(strings.TrimSpace(handle.String()), "@"); name != "" {
			out = append(out, name)
		}
	}
	if len(out) > maxHandles {
		return nil, fmt.Errorf("%s supports at most %d handles", field, maxHandles)
	}
	return out, nil
}

type request struct {
	Model     string     `json:"model"`
	Input     []message  `json:"input"`
	Tools     []xSearch  `json:"tools"`
	Store     bool       `json:"store"`
	Reasoning *reasoning `json:"reasoning,omitempty"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type reasoning struct {
	Effort string `json:"effort"`
}

type xSearch struct {
	Type             string   `json:"type"`
	AllowedXHandles  []string `json:"allowed_x_handles,omitempty"`
	ExcludedXHandles []string `json:"excluded_x_handles,omitempty"`
	FromDate         string   `json:"from_date,omitempty"`
	ToDate           string   `json:"to_date,omitempty"`
	Images           bool     `json:"enable_image_understanding,omitempty"`
	Videos           bool     `json:"enable_video_understanding,omitempty"`
}

// reply models the subset of the xAI Responses API payload read by x_search.
type reply struct {
	OutputText web.Text `json:"output_text"`
	Output     []struct {
		Type    string `json:"type"`
		Content []struct {
			Type        string   `json:"type"`
			Text        web.Text `json:"text"`
			Annotations []struct {
				Type       string          `json:"type"`
				URL        web.Text        `json:"url"`
				Title      web.Text        `json:"title"`
				StartIndex json.RawMessage `json:"start_index"`
				EndIndex   json.RawMessage `json:"end_index"`
			} `json:"annotations"`
		} `json:"content"`
	} `json:"output"`
	Citations []json.RawMessage `json:"citations"`
}

// citation represents a url_citation annotation in the response, keeping null indices when omitted.
type citation struct {
	URL        string          `json:"url"`
	Title      string          `json:"title"`
	StartIndex json.RawMessage `json:"start_index"`
	EndIndex   json.RawMessage `json:"end_index"`
}

type found struct {
	Success          bool              `json:"success"`
	Provider         string            `json:"provider"`
	CredentialSource string            `json:"credential_source"`
	Tool             string            `json:"tool"`
	Model            string            `json:"model"`
	Query            string            `json:"query"`
	Answer           string            `json:"answer"`
	Citations        []json.RawMessage `json:"citations"`
	InlineCitations  []citation        `json:"inline_citations"`
	// Set when narrowing filters were supplied, but no citations came back.
	Degraded       bool    `json:"degraded"`
	DegradedReason *string `json:"degraded_reason"`
}

// search queries X through xAI's x_search tool and returns the JSON-encoded answer and citations.
func (r registrant) search(ctx context.Context, call *tools.Call, args arguments) (string, error) {
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("query is required for x_search")
	}
	cfg := call.Env.Config
	bearer, ok := r.bearer(ctx, cfg)
	if !ok {
		return "", errors.New("No xAI credentials available. Ask the user to connect xAI or xAI OAuth (SuperGrok / Premium+) in /providers.")
	}
	tool, filters, err := narrowed(args)
	if err != nil {
		return "", err
	}
	timeout := cfg.GetDuration(xsearchconfig.TimeoutSeconds)
	send := func(ask hosted.Ask) (*web.Response, error) {
		body := request{Model: ask.Model, Input: []message{{Role: "user", Content: query}}, Tools: []xSearch{tool}}
		if ask.Effort != "" {
			body.Reasoning = &reasoning{Effort: ask.Effort}
		}
		once := func() (*web.Response, error) {
			return post(ctx, cfg, web.Request{
				Method:  http.MethodPost,
				URL:     bearer.BaseURL + "/responses",
				Base:    bearer.BaseURL,
				Shown:   bearer.Shown,
				Header:  map[string]string{"Authorization": "Bearer " + bearer.Key, "User-Agent": provider.UserAgent("Icebath-Agent")},
				Body:    body,
				Timeout: timeout,
			}, cfg.GetInt(xsearchconfig.Retries))
		}
		response, err := once()
		// Refresh an expired OAuth token on 401 and retry once.
		if refused, ok := errors.AsType[*statusError](err); ok && refused.response.Status == http.StatusUnauthorized &&
			bearer.OAuth && web.RenewBorrowed(ctx, r.providers, r.creds, cfg, xsearchconfig.Lender) == nil {
			if renewed, ok := r.bearer(ctx, cfg); ok {
				bearer = renewed
				response, err = once()
			}
		}
		if refused, ok := errors.AsType[*statusError](err); ok {
			return refused.response, nil
		}
		return response, err
	}
	response, ask, err := r.chooser.Do(ctx, cfg, bearer.Source, cfg.GetString(xsearchconfig.Model), cfg.GetString(xsearchconfig.ReasoningEffort), send)
	if errors.Is(err, hosted.ErrNoModel) {
		return failure("X search needs a model because xAI did not list any for your account. Ask the user to set "+xsearchconfig.Model+".",
			"ConfigurationError"), nil
	}
	if err == nil && response.Status >= http.StatusBadRequest {
		err = &statusError{response}
	}
	if err != nil {
		return failed(err, timeout), nil
	}
	model := ask.Model
	text := web.Decoded(response.Header.Get("Content-Type"), response.Body)
	var answer reply
	if invalid, ok := errors.AsType[*json.SyntaxError](json.Unmarshal(text, &answer)); ok {
		return failure(invalid.Error(), "JSONDecodeError"), nil
	}
	if !bytes.HasPrefix(bytes.TrimSpace(text), []byte("{")) {
		return failure("the X search reply is not a JSON object", "AttributeError"), nil
	}
	result := found{Success: true, Provider: "xai", CredentialSource: bearer.Source, Tool: "x_search", Model: model, Query: query,
		Citations: answer.Citations, InlineCitations: []citation{}}
	if result.Citations == nil {
		result.Citations = []json.RawMessage{}
	}
	var parts []string
	for _, item := range answer.Output {
		if item.Type != "message" {
			continue
		}
		for _, content := range item.Content {
			if part := strings.TrimSpace(content.Text.String()); part != "" && (content.Type == "output_text" || content.Type == "text") {
				parts = append(parts, part)
			}
			for _, note := range content.Annotations {
				if note.Type == "url_citation" {
					result.InlineCitations = append(result.InlineCitations,
						citation{URL: note.URL.String(), Title: note.Title.String(), StartIndex: note.StartIndex, EndIndex: note.EndIndex})
				}
			}
		}
	}
	result.Answer = cmp.Or(strings.TrimSpace(answer.OutputText.String()), strings.Join(parts, "\n\n"))
	if len(filters) > 0 && len(result.Citations) == 0 && len(result.InlineCitations) == 0 {
		reason := "no citations returned despite filters: " + strings.Join(filters, ", ")
		result.Degraded, result.DegradedReason = true, &reason
	}
	return tools.JSON(result), nil
}

// narrowed validates filter arguments and builds the x_search tool payload and active filter list.
func narrowed(args arguments) (xSearch, []string, error) {
	allowed, err := args.Allowed.clean("allowed_x_handles")
	if err != nil {
		return xSearch{}, nil, err
	}
	excluded, err := args.Excluded.clean("excluded_x_handles")
	if err != nil {
		return xSearch{}, nil, err
	}
	if len(allowed) > 0 && len(excluded) > 0 {
		return xSearch{}, nil, errors.New("allowed_x_handles and excluded_x_handles cannot be used together")
	}
	from, to, err := dates(args.From, args.To)
	if err != nil {
		return xSearch{}, nil, err
	}
	var filters []string
	if len(allowed) > 0 {
		filters = append(filters, "allowed_x_handles")
	}
	if len(excluded) > 0 {
		filters = append(filters, "excluded_x_handles")
	}
	if from != "" {
		filters = append(filters, "from_date")
	}
	if to != "" {
		filters = append(filters, "to_date")
	}
	return xSearch{Type: "x_search", AllowedXHandles: allowed, ExcludedXHandles: excluded, FromDate: from, ToDate: to,
		Images: args.Images, Videos: args.Videos}, filters, nil
}

// dates validates and formats optional from_date and to_date bounds in YYYY-MM-DD format.
func dates(from, to string) (string, string, error) {
	start, hasStart, err := day(from, "from_date")
	if err != nil {
		return "", "", err
	}
	end, hasEnd, err := day(to, "to_date")
	if err != nil {
		return "", "", err
	}
	if hasStart && hasEnd && start.After(end) {
		return "", "", fmt.Errorf("from_date (%s) must be on or before to_date (%s)", start.Format(time.DateOnly), end.Format(time.DateOnly))
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	if hasStart && start.After(today) {
		return "", "", fmt.Errorf("from_date (%s) is in the future, and X Search only indexes past posts (today UTC is %s)",
			start.Format(time.DateOnly), today.Format(time.DateOnly))
	}
	var fromDate, toDate string
	if hasStart {
		fromDate = start.Format(time.DateOnly)
	}
	if hasEnd {
		toDate = end.Format(time.DateOnly)
	}
	return fromDate, toDate, nil
}

// day parses a YYYY-MM-DD date string, returning false when blank.
func day(value, field string) (time.Time, bool, error) {
	if value = strings.TrimSpace(value); value == "" {
		return time.Time{}, false, nil
	}
	parsed, err := time.Parse("2006-1-2", value)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("%s must be YYYY-MM-DD (got %q)", field, value)
	}
	return parsed, true, nil
}

// statusError wraps a non-2xx HTTP response from xAI.
type statusError struct {
	response *web.Response
}

// Error formats the HTTP status line and URL.
func (e *statusError) Error() string {
	class := "Client"
	if e.response.Status >= 500 {
		class = "Server"
	}
	return fmt.Sprintf("%d %s Error: %s for url: %s", e.response.Status, class, http.StatusText(e.response.Status), e.response.URL)
}

// message extracts the code and error from a JSON error body, falling back to plain text or the status line.
func (e *statusError) message() string {
	text := strings.TrimSpace(e.response.Text())
	var detail map[string]web.Text
	if json.Unmarshal([]byte(text), &detail) != nil || detail == nil {
		if text == "" || strings.HasPrefix(text, "<") {
			return e.Error()
		}
		return text
	}
	code := strings.TrimSpace(detail["code"].String())
	message := cmp.Or(strings.TrimSpace(detail["error"].String()), text)
	if code != "" && !strings.Contains(message, code) {
		message = code + ": " + message
	}
	return message
}

// requestError wraps a transport failure classified as ReadTimeout, ConnectTimeout, or ConnectionError.
type requestError struct {
	kind string
	err  error
}

func (e *requestError) Error() string { return e.err.Error() }

func (e *requestError) Unwrap() error { return e.err }

// transport classifies a network error as ConnectTimeout, ReadTimeout, or ConnectionError.
func transport(err error) string {
	if timeout, ok := errors.AsType[net.Error](err); !ok || !timeout.Timeout() {
		return "ConnectionError"
	}
	if dial, ok := errors.AsType[*net.OpError](err); ok && dial.Op == "dial" {
		return "ConnectTimeout"
	}
	return "ReadTimeout"
}

// post sends the HTTP request and retries 5xx responses, timeouts, and connection errors with linear backoff capped at 5s.
func post(ctx context.Context, cfg *config.Config, request web.Request, retries int) (*web.Response, error) {
	for attempt := 0; ; attempt++ {
		response, err := web.Send(ctx, cfg, request)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil && attempt >= retries:
			return nil, &requestError{kind: transport(err), err: err}
		case err == nil && response.Status < 400:
			return response, nil
		case err == nil && (response.Status < 500 || attempt >= retries):
			return nil, &statusError{response}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(min(5, 1.5*float64(attempt+1)) * float64(time.Second))):
		}
	}
}

// failed formats a search error as JSON tool output.
func failed(err error, timeout time.Duration) string {
	if refused, ok := errors.AsType[*statusError](err); ok {
		return failure(mcp.BodyHead(refused.message()), "HTTPError")
	}
	unreached, ok := errors.AsType[*requestError](err)
	switch {
	case !ok:
		return failure(err.Error(), "RuntimeError")
	case unreached.kind == "ReadTimeout":
		return failure("xAI x_search timed out after "+strs.Counted(timeout.Seconds(), "seconds"), unreached.kind)
	}
	return failure(err.Error(), unreached.kind)
}

// failure builds the JSON error payload returned to the caller.
func failure(message, kind string) string {
	return tools.JSON(struct {
		Success   bool   `json:"success"`
		Provider  string `json:"provider"`
		Tool      string `json:"tool"`
		Error     string `json:"error"`
		ErrorType string `json:"error_type"`
	}{Provider: "xai", Tool: "x_search", Error: message, ErrorType: kind})
}

// Groups returns the X search settings group.
func (r registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "X search", Sections: []string{xsearchconfig.Key}, Order: 35}}
}
