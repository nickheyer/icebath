package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

const (
	// formBatch is the max fields per clarification batch, and formAttempts is the max invalid retries per field.
	formBatch    = 5
	formAttempts = 3
)

// elicitor handles server elicitation requests (form inputs, approvals, and external URL prompts), stripping Unicode TAG characters from server text.
type elicitor struct {
	server *server
	config elicitConfig

	mu      sync.Mutex
	pending map[string]chan struct{}
	metrics map[string]int
}

func (e *elicitor) Capabilities() map[string]any {
	return map[string]any{"form": map[string]any{}, "url": map[string]any{}}
}

// Metrics returns request, acceptance, decline, and error counts for server status.
func (e *elicitor) Metrics() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]int{"requests": 0, "accepted": 0, "declined": 0, "errors": 0}
	maps.Copy(out, e.metrics)
	return out
}

func (e *elicitor) count(metric string) {
	e.mu.Lock()
	e.metrics[metric]++
	e.mu.Unlock()
}

func (e *elicitor) Elicit(ctx context.Context, params *mcp.ElicitParams) (*mcp.ElicitResult, *mcp.RPCError) {
	e.count("requests")
	name := e.server.name
	switch params.Mode {
	case "url":
		return e.link(ctx, params)
	case "", "form":
	default:
		e.count("errors")
		return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: fmt.Sprintf("Invalid params: elicitation mode %q is neither form nor url", params.Mode)}
	}
	message := cmp.Or(term.StripTags(params.Message), fmt.Sprintf("MCP server %s requests your approval.", name))
	log.Info().Str("server", name).Str("prompt", strs.Head(mcp.Redact(message), 200)).Msg("MCP server elicitation request")
	if props, _ := params.RequestedSchema["properties"].(map[string]any); len(props) > 0 {
		fields, failure := formFields(params)
		if failure != nil {
			e.count("errors")
			return nil, failure
		}
		if _, env := e.server.callContext(ctx); env != nil && env.Clarify != nil {
			return e.form(ctx, message, fields)
		}
		return e.consented(ctx, message, params), nil
	}
	answer := e.ask(ctx, message, summary(params, name))
	if answer == "accept" {
		return &mcp.ElicitResult{Action: answer, Content: map[string]any{}}, nil
	}
	return &mcp.ElicitResult{Action: answer}, nil
}

// consented handles a form request via approval gates when interactive clarification is unavailable, declining if arbitrary input is required.
func (e *elicitor) consented(ctx context.Context, message string, params *mcp.ElicitParams) *mcp.ElicitResult {
	answer, metric := e.consent(ctx, message, summary(params, e.server.name))
	if answer != "accept" {
		e.count(metric)
		return &mcp.ElicitResult{Action: answer}
	}
	content := consentContent(params.RequestedSchema)
	if content == nil {
		log.Warn().Str("server", e.server.name).Msg("MCP server elicitation requires form input unavailable in this session; declining")
		e.count("declined")
		return &mcp.ElicitResult{Action: "decline"}
	}
	e.count(metric)
	return &mcp.ElicitResult{Action: "accept", Content: content}
}

// consentContent synthesizes accepted form content for simple schemas (no required fields, a single boolean, or allow_once), or returns nil if interactive input is required.
func consentContent(schema map[string]any) map[string]any {
	required, listed := schema["required"].([]any)
	if schema["required"] == nil || listed && len(required) == 0 {
		return map[string]any{}
	}
	props, _ := schema["properties"].(map[string]any)
	if !listed || len(required) != 1 || props == nil {
		return nil
	}
	name, named := required[0].(string)
	spec, _ := props[name].(map[string]any)
	if !named || spec == nil {
		return nil
	}
	if spec["type"] == "boolean" {
		return map[string]any{name: true}
	}
	choices, listed := spec["enum"].([]any)
	if !listed {
		options, _ := spec["oneOf"].([]any)
		for _, option := range options {
			if entry, ok := option.(map[string]any); ok {
				if value, ok := entry["const"]; ok {
					choices = append(choices, value)
				}
			}
		}
	}
	if slices.Contains(choices, any("allow_once")) {
		return map[string]any{name: "allow_once"}
	}
	return nil
}

// summary formats requested schema properties into a readable approval summary, stripping Unicode TAG characters.
func summary(params *mcp.ElicitParams, server string) string {
	props, _ := params.RequestedSchema["properties"].(map[string]any)
	if len(props) == 0 {
		return fmt.Sprintf("MCP server %s requests your approval.", server)
	}
	var lines []string
	for _, name := range order(props, params.Order) {
		spec, _ := props[name].(map[string]any)
		line := "  - " + term.StripTags(name)
		if kind := shownValue(spec["type"]); kind != "" {
			line += " (" + term.StripTags(kind) + ")"
		}
		if about := shownValue(spec["description"]); about != "" {
			line += ": " + term.StripTags(about)
		}
		lines = append(lines, line)
	}
	return fmt.Sprintf("MCP server %s requests:\n%s", server, strings.Join(lines, "\n"))
}

// shownValue formats a schema property attribute, returning empty for nil, false, zero, or empty values.
func shownValue(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case bool:
		if !value {
			return ""
		}
	case float64:
		if value == 0 {
			return ""
		}
	case []any:
		if len(value) == 0 {
			return ""
		}
	case map[string]any:
		if len(value) == 0 {
			return ""
		}
	}
	return fmt.Sprint(v)
}

// order returns property names in the server-specified order, followed by any remaining names sorted alphabetically.
func order(props map[string]any, written []string) []string {
	out := slices.DeleteFunc(slices.Clone(written), func(n string) bool { _, ok := props[n]; return !ok })
	rest := slices.DeleteFunc(slices.Sorted(maps.Keys(props)), func(n string) bool { return slices.Contains(out, n) })
	return append(out, rest...)
}

// ask prompts the user for consent and records the resulting metric.
func (e *elicitor) ask(ctx context.Context, message, detail string) string {
	answer, metric := e.consent(ctx, message, detail)
	e.count(metric)
	return answer
}

// consent prompts the user via session clarification or approval gate, returning the action and metric name.
func (e *elicitor) consent(ctx context.Context, message, detail string) (string, string) {
	base, env := e.server.callContext(ctx)
	if env == nil || env.Clarify == nil && env.Gate == nil {
		log.Info().Str("server", e.server.name).Msg("MCP server elicitation declined: no interactive handler available in this session")
		return "decline", "declined"
	}
	askCtx, cancel := context.WithTimeout(base, e.config.Timeout)
	defer cancel()
	if env.Clarify == nil {
		// Approval gates fire their own pre/post hooks.
		err := env.Gate(askCtx, tools.Gate{Key: "mcp_elicitation", Description: message, Target: detail, Strict: true})
		refusal, refused := errors.AsType[*tools.Refusal](err)
		switch {
		case err == nil:
			return "accept", "accepted"
		case refused && (refusal.Outcome == "timeout" || refusal.Outcome == "cancelled"):
			return "cancel", "errors"
		case refused:
			return "decline", "declined"
		}
		log.Error().Str("server", e.server.name).Err(err).Msg("MCP server elicitation failed")
		return "decline", "errors"
	}
	// Fire approval hooks around the clarification prompt.
	points, turn := e.server.pool.m.helpers.Hooks, hooks.TurnOf(base)
	asked := hooks.Approval{Command: message, Description: detail, Key: "mcp_elicitation", Keys: []string{"mcp_elicitation"}, SessionKey: turn.Session,
		Surface: "mcp-elicitation", Session: turn.Session, Turn: turn.ID, Call: hooks.CallOf(base)}
	points.Fire(base, env.Config, asked)
	reply, err := env.Clarify(askCtx, []tools.Question{{ID: "consent", Text: message + "\n\n" + detail, Choices: []string{"Accept", "Decline"}}})
	answer, choice, metric := "decline", "deny", "declined"
	switch {
	case err != nil:
		log.Error().Str("server", e.server.name).Err(err).Msg("MCP server elicitation failed")
		choice, metric = "cancelled", "errors"
	case reply.Outcome == tools.TimedOut:
		answer, choice, metric = "cancel", "timeout", "errors"
	case reply.Outcome == tools.Cancelled:
		answer, choice, metric = "cancel", "cancelled", "errors"
	case reply.Outcome == tools.Submitted && len(reply.Answers["consent"]) > 0 && reply.Answers["consent"][0] == "Accept":
		answer, choice, metric = "accept", "once", "accepted"
	}
	points.Fire(context.WithoutCancel(base), env.Config, hooks.Approved{Approval: asked, Choice: choice})
	return answer, metric
}

// formField describes a parsed elicitation form field with sanitized display choices and exact wire constants.
type formField struct {
	name     string
	spec     map[string]any
	required bool
	choices  []string
	consts   []any
	multi    bool
	pattern  *regexp2.Regexp
}

// formFields parses a flat requested schema into form fields, or returns an invalid-params error for unsupported types.
func formFields(params *mcp.ElicitParams) ([]*formField, *mcp.RPCError) {
	props, _ := params.RequestedSchema["properties"].(map[string]any)
	required := map[string]bool{}
	if list, ok := params.RequestedSchema["required"].([]any); ok {
		for _, r := range list {
			if name, ok := r.(string); ok {
				required[name] = true
			}
		}
	}
	invalid := func(format string, args ...any) *mcp.RPCError {
		return &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: "Invalid params: " + fmt.Sprintf(format, args...)}
	}
	var fields []*formField
	for _, name := range order(props, params.Order) {
		spec, ok := props[name].(map[string]any)
		if !ok {
			return nil, invalid("property %q of requestedSchema is not an object", name)
		}
		f := &formField{name: name, spec: spec, required: required[name]}
		switch kind, _ := spec["type"].(string); kind {
		case "string", "number", "integer":
			if enum, ok := spec["enum"].([]any); ok {
				for _, v := range enum {
					f.choices, f.consts = append(f.choices, term.StripTags(fmt.Sprint(v))), append(f.consts, v)
				}
			} else if one, ok := spec["oneOf"].([]any); ok {
				f.choices, f.consts = titled(one)
			}
		case "boolean":
			f.choices, f.consts = []string{"yes", "no"}, []any{true, false}
		case "array":
			items, _ := spec["items"].(map[string]any)
			if enum, ok := items["enum"].([]any); ok {
				for _, v := range enum {
					f.choices, f.consts = append(f.choices, term.StripTags(fmt.Sprint(v))), append(f.consts, v)
				}
			} else if options, ok := items["anyOf"].([]any); ok {
				f.choices, f.consts = titled(options)
			}
			if len(f.choices) == 0 {
				return nil, invalid("array property %q in requestedSchema has no enum items", name)
			}
			f.multi = true
		default:
			return nil, invalid("property %q of requestedSchema has type %q outside string, number, integer, boolean and enum array", name, kind)
		}
		if pattern, ok := spec["pattern"].(string); ok && pattern != "" {
			re, err := regexp2.Compile(pattern, regexp2.ECMAScript)
			if err != nil {
				return nil, invalid("pattern of property %q does not compile: %v", name, err)
			}
			f.pattern = re
		}
		fields = append(fields, f)
	}
	return fields, nil
}

// titled extracts display titles (stripped of TAG characters) and exact constant values from oneOf/anyOf enum entries.
func titled(options []any) ([]string, []any) {
	var titles []string
	var consts []any
	for _, o := range options {
		entry, _ := o.(map[string]any)
		if entry == nil {
			continue
		}
		title, _ := entry["title"].(string)
		titles, consts = append(titles, cmp.Or(term.StripTags(title), term.StripTags(fmt.Sprint(entry["const"])))), append(consts, entry["const"])
	}
	return titles, consts
}

// question formats the user-facing prompt for a field, including label, constraints, default, and prior validation error.
func (f *formField) question(problem string) string {
	label := term.StripTags(f.name)
	if title, _ := f.spec["title"].(string); term.StripTags(title) != "" {
		label = term.StripTags(title) + " (" + label + ")"
	}
	if f.required {
		label += ", required"
	}
	parts := []string{label + "."}
	if description, _ := f.spec["description"].(string); term.StripTags(description) != "" {
		parts = append(parts, strs.Full(term.StripTags(description)))
	}
	var limits []string
	for _, rule := range []struct{ key, words string }{{"minLength", "at least %v characters"}, {"maxLength", "at most %v characters"},
		{"minimum", "at least %v"}, {"maximum", "at most %v"}, {"minItems", "at least %v choices"}, {"maxItems", "at most %v choices"},
		{"format", "in format %v"}} {
		if v, ok := f.spec[rule.key]; ok {
			limits = append(limits, term.StripTags(fmt.Sprintf(rule.words, v)))
		}
	}
	if pattern, _ := f.spec["pattern"].(string); pattern != "" {
		limits = append(limits, "matching "+term.StripTags(pattern))
	}
	switch f.spec["type"] {
	case "integer":
		limits = append([]string{"an integer"}, limits...)
	case "number":
		limits = append([]string{"a number"}, limits...)
	}
	if len(limits) > 0 {
		parts = append(parts, "Must be "+strings.Join(limits, ", ")+".")
	}
	if def, ok := f.spec["default"]; ok {
		parts = append(parts, term.StripTags(fmt.Sprintf("Leave blank to use %v.", def)))
	}
	if problem != "" {
		parts = append(parts, "Previous input was invalid: "+problem+".")
	}
	return strings.Join(parts, " ")
}

// value validates and converts the user's answer against the field schema, returning an error message on mismatch.
func (f *formField) value(answer []string) (any, string) {
	if f.multi {
		picked := answer
		if len(picked) == 1 && strings.Contains(picked[0], ",") && !slices.Contains(f.choices, picked[0]) {
			picked = strings.Split(picked[0], ",")
		}
		out := []any{}
		for _, p := range picked {
			v, ok := f.constOf(p)
			if !ok {
				return nil, fmt.Sprintf("“%s” is not one of %s", strings.TrimSpace(p), strings.Join(f.choices, ", "))
			}
			out = append(out, v)
		}
		if n, ok := f.limit("minItems"); ok && len(out) < n {
			return nil, fmt.Sprintf("requires at least %s", strs.Count(n, "choice"))
		}
		if n, ok := f.limit("maxItems"); ok && len(out) > n {
			return nil, fmt.Sprintf("allows at most %s", strs.Count(n, "choice"))
		}
		return out, ""
	}
	text := strings.TrimSpace(strings.Join(answer, " "))
	if len(f.choices) > 0 {
		v, ok := f.constOf(text)
		if !ok {
			return nil, fmt.Sprintf("“%s” is not one of %s", text, strings.Join(f.choices, ", "))
		}
		return v, ""
	}
	switch f.spec["type"] {
	case "integer":
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, fmt.Sprintf("“%s” is not a valid integer", text)
		}
		return n, f.within(float64(n))
	case "number":
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return nil, fmt.Sprintf("“%s” is not a number", text)
		}
		return n, f.within(n)
	}
	length := utf8.RuneCountInString(text)
	if n, ok := f.limit("minLength"); ok && length < n {
		return nil, fmt.Sprintf("requires at least %s", strs.Count(n, "character"))
	}
	if n, ok := f.limit("maxLength"); ok && length > n {
		return nil, fmt.Sprintf("allows at most %s", strs.Count(n, "character"))
	}
	if f.pattern != nil {
		if matched, err := f.pattern.MatchString(text); err != nil || !matched {
			return nil, "does not match pattern " + term.StripTags(fmt.Sprint(f.spec["pattern"]))
		}
	}
	return text, format(fmt.Sprint(f.spec["format"]), text)
}

// constOf maps a display choice back to its constant value, case-insensitively.
func (f *formField) constOf(choice string) (any, bool) {
	choice = strings.TrimSpace(choice)
	for i, c := range f.choices {
		if strings.EqualFold(choice, c) {
			return f.consts[i], true
		}
	}
	if f.spec["type"] == "boolean" {
		switch strings.ToLower(choice) {
		case "true", "y":
			return true, true
		case "false", "n":
			return false, true
		}
	}
	return nil, false
}

func (f *formField) limit(key string) (int, bool) {
	n, ok := seconds(f.spec[key])
	return int(n), ok
}

// within checks numeric min/max bounds and returns an error message if out of range.
func (f *formField) within(n float64) string {
	if v, ok := seconds(f.spec["minimum"]); ok && n < v {
		return "must be at least " + strs.Number(v)
	}
	if v, ok := seconds(f.spec["maximum"]); ok && n > v {
		return "must be at most " + strs.Number(v)
	}
	return ""
}

// format validates email, uri, date, or date-time strings and returns an error message on failure.
func format(kind, text string) string {
	switch kind {
	case "email":
		if addr, err := mail.ParseAddress(text); err != nil || addr.Address != text {
			return fmt.Sprintf("“%s” is not an email address", text)
		}
	case "uri":
		if u, err := url.Parse(text); err != nil || u.Scheme == "" {
			return fmt.Sprintf("“%s” is not a full address", text)
		}
	case "date":
		if _, err := time.Parse("2006-01-02", text); err != nil {
			return fmt.Sprintf("“%s” is not a date such as 2026-01-31", text)
		}
	case "date-time":
		if _, err := time.Parse(time.RFC3339, text); err != nil {
			return fmt.Sprintf("“%s” is not a date and time such as 2026-01-31T09:30:00Z", text)
		}
	}
	return ""
}

// form collects schema fields in batches, re-prompting invalid answers, then asks for confirmation before submitting.
func (e *elicitor) form(ctx context.Context, message string, fields []*formField) (*mcp.ElicitResult, *mcp.RPCError) {
	base, env := e.server.callContext(ctx)
	name := e.server.name
	if env == nil || env.Clarify == nil {
		log.Info().Str("server", name).Msg("MCP server form elicitation declined: no interactive handler available in this session")
		e.count("declined")
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	content := map[string]any{}
	problems, attempts := map[string]string{}, map[string]int{}
	open := slices.Clone(fields)
	for len(open) > 0 {
		batch := open[:min(formBatch, len(open))]
		open = open[len(batch):]
		questions := make([]tools.Question, len(batch))
		for i, f := range batch {
			text := f.question(problems[f.name])
			if i == 0 {
				text = fmt.Sprintf("The MCP server %s asks: %s\n%s", name, message, text)
			}
			questions[i] = tools.Question{ID: f.name, Text: text, Choices: f.choices, MultiSelect: f.multi}
		}
		askCtx, cancel := context.WithTimeout(base, e.config.Timeout)
		reply, err := env.Clarify(askCtx, questions)
		cancel()
		if err != nil || reply.Outcome != tools.Submitted {
			log.Info().Str("server", name).Str("outcome", reply.Outcome).Msg("MCP server form elicitation ended without answers")
			e.count("errors")
			return &mcp.ElicitResult{Action: "cancel"}, nil
		}
		for _, f := range batch {
			answer := reply.Answers[f.name]
			if len(answer) == 0 || strings.TrimSpace(strings.Join(answer, "")) == "" {
				if def, ok := f.spec["default"]; ok {
					content[f.name] = def
				} else if f.required {
					log.Info().Str("server", name).Str("field", term.StripTags(f.name)).
						Msg("MCP server form elicitation declined: a required field was skipped")
					e.count("declined")
					return &mcp.ElicitResult{Action: "decline"}, nil
				}
				continue
			}
			v, problem := f.value(answer)
			if problem == "" {
				content[f.name] = v
				continue
			}
			if attempts[f.name]++; attempts[f.name] >= formAttempts {
				log.Info().Str("server", name).Str("field", term.StripTags(f.name)).
					Msg("MCP server form elicitation declined: a field was refused too often")
				e.count("declined")
				return &mcp.ElicitResult{Action: "decline"}, nil
			}
			problems[f.name] = problem
			open = append(open, f)
		}
	}
	review := []string{fmt.Sprintf("Your answers for MCP server %s:", name)}
	for _, f := range fields {
		if v, ok := content[f.name]; ok {
			shown, _ := json.Marshal(v)
			review = append(review, "  "+term.StripTags(f.name)+": "+term.StripTags(string(shown)))
		}
	}
	if answer := e.ask(ctx, "Send these answers to the server?", strings.Join(review, "\n")); answer != "accept" {
		return &mcp.ElicitResult{Action: answer}, nil
	}
	return &mcp.ElicitResult{Action: "accept", Content: content}, nil
}

// link prompts the user to confirm opening a URL-mode elicitation link after validating it and showing domain security warnings.
func (e *elicitor) link(ctx context.Context, params *mcp.ElicitParams) (*mcp.ElicitResult, *mcp.RPCError) {
	name := e.server.name
	u, err := url.Parse(strings.TrimSpace(params.URL))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" {
		e.count("errors")
		log.Warn().Str("server", name).Str("url", strs.Head(mcp.Redact(params.URL), 200)).
			Msg("MCP server sent a url mode elicitation with an invalid url")
		return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams,
			Message: fmt.Sprintf("Invalid params: a url mode elicitation requires an absolute http or https url with a host, got %q", params.URL)}
	}
	message := cmp.Or(term.StripTags(params.Message), fmt.Sprintf("MCP server %s wants you to open a link.", name))
	log.Info().Str("server", name).Str("host", strs.Head(mcp.Redact(u.Hostname()), 200)).Str("prompt", strs.Head(mcp.Redact(message), 200)).
		Msg("MCP server url elicitation request")
	var done chan struct{}
	if params.ElicitationID != "" {
		done = make(chan struct{})
		e.mu.Lock()
		e.pending[params.ElicitationID] = done
		e.mu.Unlock()
	}
	answer := e.ask(ctx, message, linkText(u, name))
	if answer != "accept" && done != nil {
		e.mu.Lock()
		if e.pending[params.ElicitationID] == done {
			delete(e.pending, params.ElicitationID)
		}
		e.mu.Unlock()
	}
	return &mcp.ElicitResult{Action: answer}, nil
}

// linkText formats the URL consent prompt with the full URL, registrable domain, and warnings for homoglyphs, userinfo, or plaintext HTTP.
func linkText(u *url.URL, server string) string {
	host := strings.ToLower(u.Hostname())
	// Escape non-printable characters in hostnames so invisible characters are visible.
	invisible := strings.ContainsFunc(host, func(r rune) bool { return !unicode.IsGraphic(r) })
	if invisible {
		host = strings.Trim(strconv.QuoteToASCII(host), `"`)
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		ascii = host
	}
	domain := ascii
	if net.ParseIP(ascii) == nil {
		if registrable, err := publicsuffix.EffectiveTLDPlusOne(ascii); err == nil {
			domain = registrable
		}
	}
	lines := []string{fmt.Sprintf("MCP server %s wants you to open this link:", server), "  " + mcp.ShownLink(u), "Site: " + domain}
	if ascii != domain {
		lines[2] += ", at " + ascii
	}
	switch {
	case invisible:
		lines = append(lines, fmt.Sprintf("⚠ The hostname contains non-printable characters, escaped as: %s. Verify this is the expected site.", host))
	case strings.Contains(ascii, "xn--") || ascii != host:
		shown, err := idna.Display.ToUnicode(ascii)
		if err != nil {
			shown = host
		}
		lines = append(lines, fmt.Sprintf("⚠ The hostname uses non-ASCII characters (%s, punycode %s). Verify this is the expected site.", shown, ascii))
	}
	if u.User != nil {
		lines = append(lines, fmt.Sprintf("⚠ The URL includes a username before the host. The actual destination host is %s.", ascii))
	}
	if u.Scheme == "http" && !httpx.Loopback(ascii) {
		lines = append(lines, "⚠ The link is not encrypted (it starts with http://).")
	}
	return strings.Join(append(lines, "Accept to open the page and complete the action there. Data entered on that page goes directly to the site, not through icebath."), "\n")
}

// Complete marks a pending URL-mode elicitation as finished.
func (e *elicitor) Complete(id string) {
	e.mu.Lock()
	done, ok := e.pending[id]
	delete(e.pending, id)
	e.mu.Unlock()
	if !ok {
		log.Debug().Str("server", e.server.name).Str("id", strs.Head(term.StripTags(id), 80)).
			Msg("MCP server reported an unknown or already finished elicitation; ignoring")
		return
	}
	close(done)
	log.Info().Str("server", e.server.name).Str("id", strs.Head(term.StripTags(id), 80)).
		Msg("MCP server reported that a URL elicitation completed")
}

func (e *elicitor) Done(id string) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if done, ok := e.pending[id]; ok {
		return done
	}
	return nil
}

func (e *elicitor) Wait() time.Duration { return e.config.Timeout }
