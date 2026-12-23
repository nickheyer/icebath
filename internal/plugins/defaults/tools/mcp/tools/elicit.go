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
	"github.com/dlclark/regexp2/v2/syntax"
	"github.com/rs/zerolog/log"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	message := cmp.Or(safetext.StripTags(params.Message), fmt.Sprintf("MCP server %s requests your approval.", name))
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
		line := "  - " + safetext.StripTags(name)
		if kind := shownValue(spec["type"]); kind != "" {
			line += " (" + safetext.StripTags(kind) + ")"
		}
		if about := shownValue(spec["description"]); about != "" {
			line += ": " + safetext.StripTags(about)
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
					f.choices, f.consts = append(f.choices, safetext.StripTags(fmt.Sprint(v))), append(f.consts, v)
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
					f.choices, f.consts = append(f.choices, safetext.StripTags(fmt.Sprint(v))), append(f.consts, v)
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
			re, err := schemaPattern(pattern)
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
		titles, consts = append(titles, cmp.Or(safetext.StripTags(title), safetext.StripTags(fmt.Sprint(entry["const"])))), append(consts, entry["const"])
	}
	return titles, consts
}

// question formats the user-facing prompt for a field, including label, constraints, default, and prior validation error.
func (f *formField) question(problem string) string {
	label := safetext.StripTags(f.name)
	if title, _ := f.spec["title"].(string); safetext.StripTags(title) != "" {
		label = safetext.StripTags(title) + " (" + label + ")"
	}
	if f.required {
		label += ", required"
	}
	parts := []string{label + "."}
	if description, _ := f.spec["description"].(string); safetext.StripTags(description) != "" {
		parts = append(parts, strs.Full(safetext.StripTags(description)))
	}
	var limits []string
	for _, rule := range []struct{ key, words string }{{"minLength", "at least %v characters"}, {"maxLength", "at most %v characters"},
		{"minimum", "at least %v"}, {"maximum", "at most %v"}, {"minItems", "at least %v choices"}, {"maxItems", "at most %v choices"},
		{"format", "in format %v"}} {
		if v, ok := f.spec[rule.key]; ok {
			limits = append(limits, safetext.StripTags(fmt.Sprintf(rule.words, v)))
		}
	}
	if pattern, _ := f.spec["pattern"].(string); pattern != "" {
		limits = append(limits, "matching "+safetext.StripTags(pattern))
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
		parts = append(parts, safetext.StripTags(fmt.Sprintf("Leave blank to use %v.", def)))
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
			return nil, "does not match pattern " + safetext.StripTags(fmt.Sprint(f.spec["pattern"]))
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
					log.Info().Str("server", name).Str("field", safetext.StripTags(f.name)).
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
				log.Info().Str("server", name).Str("field", safetext.StripTags(f.name)).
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
			review = append(review, "  "+safetext.StripTags(f.name)+": "+safetext.StripTags(string(shown)))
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
	message := cmp.Or(safetext.StripTags(params.Message), fmt.Sprintf("MCP server %s wants you to open a link.", name))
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
		log.Debug().Str("server", e.server.name).Str("id", strs.Head(safetext.StripTags(id), 80)).
			Msg("MCP server reported an unknown or already finished elicitation; ignoring")
		return
	}
	close(done)
	log.Info().Str("server", e.server.name).Str("id", strs.Head(safetext.StripTags(id), 80)).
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

// schemaPattern compiles a JSON Schema pattern the way regexp2 compiles it with the ECMAScript option. It compiles the narrowed
// rewrite of the pattern, which matches the same strings without making regexp2 visit every code point of a wide character set, and
// compiles the pattern as written when the rewrite does not compile, so an invalid pattern reports the error regexp2 gives for it.
func schemaPattern(pattern string) (*regexp2.Regexp, error) {
	if narrow, ok := narrowed(pattern); ok && narrow != pattern {
		if re, err := regexp2.Compile(narrow, regexp2.ECMAScript); err == nil {
			return re, nil
		}
	}
	return regexp2.Compile(pattern, regexp2.ECMAScript)
}

// wideRunes is the code point count above which narrowed rewrites a character class. Compiling a class makes regexp2 visit each
// code point of its ranges when it folds case, or when it tests whether a loop overlaps the set after it, which stays within
// microseconds below this count.
const wideRunes = 1 << 12

// Negated classes that replace the ECMAScript shorthands \S, \D and \W and the dot outside the s option. Each lists the few code points
// the shorthand leaves out instead of the many it holds. notSpace and notNewline hold the same characters with and without the i
// option, because no space or line break has case variants and folding the shorthand adds every variant inside the ranges it already
// holds. With the i option regexp2 adds to \W the variants k, K, s and S of U+212A and U+017F, so notWordFolded leaves those four
// letters out of the word characters it excludes. notDigit replaces \D only without the i option, and foldedNonDigits with it.
const (
	notSpace      = `[^\s]`
	notDigit      = `[^\d]`
	notWord       = `[^\w]`
	notWordFolded = `[^0-9A-JL-RT-Z_a-jl-rt-z]`
	notNewline    = `[^\n\r]`
)

// foldedNonDigits returns what the ECMAScript \D matches under the i option, written as a case-sensitive class. regexp2 folds \D as
// the two ranges around the digits, walking the upper one from U+003A. The first variant it adds, a for A, makes canonicalize turn the
// set negated with the digits left out, so a stays held and every variant added after it is left out. Every case orbit other than
// {A, a} lies at or above B, so all of its characters are added, and of {A, a} only A is added, when the walk reaches a. The walk
// over the ranges then resumes past the range holding A, so a is never added. \D under the i option therefore matches every character
// outside 0 to 9 that has no case variant, and a.
var foldedNonDigits = sync.OnceValue(func() string {
	var cased []rune
	for _, r := range strs.Folding() {
		if r != 'a' {
			cased = append(cased, r)
		}
	}
	return `(?:(?-i:[^0-9` + runeRanges(cased) + `]))`
})

// patternBlank lists the characters regexp2 skips with the x option.
const patternBlank = "\t\n\v\f\r "

// narrowFlags holds the inline options that change how narrowed reads the rest of a group: i, s, x and u.
type narrowFlags struct{ fold, single, spaced, uni bool }

// narrower rewrites a pattern token by token, tracking the inline options in force the way regexp2's parser does.
type narrower struct {
	src   []rune
	at    int
	out   strings.Builder
	flags narrowFlags
	// Options in force outside each open group, restored at its closing parenthesis.
	saved []narrowFlags
}

// narrowed rewrites pattern, read with the ECMAScript option, into a pattern that matches the same strings and whose character sets
// regexp2 compiles without visiting every code point of a wide range. It reports false when it cannot read the pattern the way
// regexp2 does, which happens only for patterns regexp2 rejects.
func narrowed(pattern string) (string, bool) {
	n := &narrower{src: []rune(pattern)}
	for n.at < len(n.src) {
		if !n.step() {
			return "", false
		}
	}
	return n.out.String(), true
}

// step copies or rewrites the token at n.at.
func (n *narrower) step() bool {
	at, r := n.at, n.src[n.at]
	switch {
	case n.flags.spaced && strings.ContainsRune(patternBlank, r):
		n.copyTo(at + 1)
	case n.flags.spaced && r == '#':
		end := slices.Index(n.src[at:], '\n')
		if end < 0 {
			end = len(n.src) - at
		}
		n.copyTo(at + end)
	case r == '(' && n.is(at+1, '?') && n.is(at+2, '#'):
		end := slices.Index(n.src[at:], ')')
		if end < 0 {
			return false
		}
		n.copyTo(at + end + 1)
	case r == '\\':
		return n.escape()
	case r == '[':
		return n.class()
	case r == '(':
		return n.open()
	case r == ')':
		if len(n.saved) == 0 {
			return false
		}
		n.flags, n.saved = n.saved[len(n.saved)-1], n.saved[:len(n.saved)-1]
		n.copyTo(at + 1)
	case r == '.' && !n.flags.single:
		n.write(notNewline, at+1)
	default:
		n.copyTo(at + 1)
	}
	return true
}

// is reports whether the pattern holds r at offset at.
func (n *narrower) is(at int, r rune) bool {
	return at < len(n.src) && n.src[at] == r
}

// copyTo copies the pattern from n.at up to end.
func (n *narrower) copyTo(end int) {
	n.out.WriteString(string(n.src[n.at:end]))
	n.at = end
}

// write writes text in place of the pattern from n.at up to end.
func (n *narrower) write(text string, end int) {
	n.out.WriteString(text)
	n.at = end
}

// escape copies the escape at n.at, rewriting the shorthands whose ECMAScript classes reach the top of the code space.
func (n *narrower) escape() bool {
	at := n.at
	if at+1 >= len(n.src) {
		return false
	}
	switch n.src[at+1] {
	case 'S':
		n.write(notSpace, at+2)
	case 'D':
		if n.flags.fold {
			n.write(foldedNonDigits(), at+2)
		} else {
			n.write(notDigit, at+2)
		}
	case 'W':
		if n.flags.fold {
			n.write(notWordFolded, at+2)
		} else {
			n.write(notWord, at+2)
		}
	default:
		n.copyTo(escapeEnd(n.src, at))
	}
	return true
}

// escapeEnd returns the offset after the escape at src[at]. An escape is two characters long, except a \c control escape, whose letter
// regexp2 also consumes. Longer escapes such as \x41 end in characters that narrowed reads as ordinary ones.
func escapeEnd(src []rune, at int) int {
	if src[at+1] == 'c' && at+2 < len(src) && controlLetter(src[at+2]) {
		return at + 3
	}
	return at + 2
}

// controlLetter reports whether regexp2 reads r after \c as the letter of a control character.
func controlLetter(r rune) bool {
	return r >= '@' && r <= '_' || r >= 'a' && r <= 'z'
}

// open copies the group opening at n.at. It saves the options in force for the group's closing parenthesis and applies the options
// the opening sets. An opening that only sets options, such as (?i), changes them for the rest of the enclosing group.
func (n *narrower) open() bool {
	at := n.at
	if !n.is(at+1, '?') || n.is(at+2, ')') {
		n.saved = append(n.saved, n.flags)
		n.copyTo(at + 1)
		return true
	}
	if at+2 >= len(n.src) {
		return false
	}
	switch kind := n.src[at+2]; kind {
	case ':', '=', '!', '>':
		n.saved = append(n.saved, n.flags)
		n.copyTo(at + 3)
	case '(':
		// The condition of a conditional opens as a group of its own.
		n.saved = append(n.saved, n.flags)
		n.copyTo(at + 2)
	case '<', '\'':
		if kind == '<' && (n.is(at+3, '=') || n.is(at+3, '!')) {
			n.saved = append(n.saved, n.flags)
			n.copyTo(at + 4)
			return true
		}
		closing := '>'
		if kind == '\'' {
			closing = '\''
		}
		end := slices.Index(n.src[at+3:], closing)
		if end < 0 {
			return false
		}
		n.saved = append(n.saved, n.flags)
		n.copyTo(at + 3 + end + 1)
	default:
		end, flags := optionLetters(n.src, at+2, n.flags)
		switch {
		case n.is(end, ')'):
			n.flags = flags
		case n.is(end, ':'):
			n.saved = append(n.saved, n.flags)
			n.flags = flags
		default:
			return false
		}
		n.copyTo(end + 1)
	}
	return true
}

// optionLetters applies the option letters that start at src[at] to flags the way regexp2's scanOptions does, and returns the offset
// after them with the resulting flags.
func optionLetters(src []rune, at int, flags narrowFlags) (int, narrowFlags) {
	on := true
	for ; at < len(src); at++ {
		switch src[at] {
		case '-':
			on = false
		case '+':
			on = true
		case 'i', 'I':
			flags.fold = on
		case 's', 'S':
			flags.single = on
		case 'x', 'X':
			flags.spaced = on
		case 'u', 'U':
			flags.uni = on
		case 'm', 'M', 'n', 'N':
		default:
			return at, flags
		}
	}
	return at, flags
}

// class copies the character class at n.at, rewritten when compiling it would visit every code point of a wide range.
func (n *narrower) class() bool {
	c, ok := classAt(n.src, n.at, n.flags.uni)
	if !ok {
		return false
	}
	text, ok := c.narrowed(n.src, n.flags)
	if !ok {
		return false
	}
	n.write(text, c.end)
	return true
}

// runeSpan is a half-open range of rune offsets into a pattern.
type runeSpan struct{ from, to int }

// charClass locates a character class in a pattern and the parts narrowed rewrites.
type charClass struct {
	// Offsets of the opening '[' and after the closing ']'.
	start, end int
	negated    bool
	// Body after the opening '[' and any '^', up to a subtraction or the closing ']'.
	main runeSpan
	// Subtraction class with its brackets, when subbed.
	subbed bool
	sub    runeSpan
	// Category escapes inside main.
	cats []runeSpan
}

// classAt reads the class that opens at src[at] the way regexp2's scanCharSet reads it with the ECMAScript option, and reports false
// when the class does not close or holds a category where regexp2 rejects one. u is whether the u option is in force.
func classAt(src []rune, at int, u bool) (charClass, bool) {
	c := charClass{start: at}
	j := at + 1
	if j < len(src) && src[j] == '^' {
		c.negated = true
		j++
	}
	c.main.from = j
	first, inRange := true, false
	for ; j < len(src); first = false {
		r, from := src[j], j
		j++
		translated := false
		if r == ']' {
			// A ']' closes the class, also as its first character, which ECMAScript reads as the empty class.
			if !c.subbed {
				c.main.to = from
			}
			c.end = j
			return c, true
		}
		if r == '\\' && j < len(src) {
			switch letter := src[j]; letter {
			case 'd', 'D', 's', 'S', 'w', 'W':
				j++
				inRange = false
				continue
			case '-':
				j++
				continue
			case 'p', 'P':
				j++
				if !u && letter == 'p' {
					// Without the u option \p is the letter p, which can still open a range ending at the raw character after '-'.
					if inRange {
						inRange = false
					} else if len(src)-j >= 2 && src[j] == '-' && src[j+1] != ']' {
						j += 2
					}
					continue
				}
				end, ok := propertyEnd(src, j, u)
				if !ok || inRange {
					return charClass{}, false
				}
				c.cats = append(c.cats, runeSpan{from, end})
				j = end
				continue
			default:
				j = escapeEnd(src, from)
				translated = true
			}
		} else if r == '[' && j < len(src) && src[j] == ':' && !inRange {
			// regexp2 skips a [:name:] form outside a range and keeps its '[' as a character.
			k := j + 1
			if len(src)-k > 1 && src[k] == '^' {
				k++
			}
			for k < len(src) && syntax.IsWordChar(src[k]) {
				k++
			}
			if len(src)-k >= 2 && src[k] == ':' && src[k+1] == ']' {
				j = k + 2
			}
		}
		subtraction := -1
		switch {
		case inRange:
			inRange = false
			if r == '[' && !translated && !first {
				c.main.to, subtraction = from-1, from
			}
		case len(src)-j >= 2 && src[j] == '-' && src[j+1] != ']':
			inRange = true
			j++
		case len(src)-j >= 1 && r == '-' && !translated && src[j] == '[' && !first:
			c.main.to, subtraction = from, j
		}
		if subtraction >= 0 {
			sub, ok := classAt(src, subtraction, u)
			if !ok {
				return charClass{}, false
			}
			c.subbed, c.sub, j = true, runeSpan{subtraction, sub.end}, sub.end
			if j < len(src) && src[j] != ']' {
				return charClass{}, false
			}
		}
	}
	return charClass{}, false
}

// propertyEnd returns the offset after the name of a \p or \P escape whose letter ends just before src[at], following regexp2's
// parseProperty: one letter, or a name in braces, which is the only form ECMAScript allows with the u option.
func propertyEnd(src []rune, at int, u bool) (int, bool) {
	if at < len(src) && src[at] != '{' && !u {
		return at + 1, true
	}
	if len(src)-at < 3 || src[at] != '{' {
		return 0, false
	}
	k := at + 1
	for k < len(src) && (syntax.IsWordChar(src[k]) || src[k] == '-' || src[k] == '=') {
		k++
	}
	if k >= len(src) || src[k] != '}' {
		return 0, false
	}
	return k + 1, true
}

// narrowed returns the class c as written, or rewritten so that regexp2 meets its ranges only inside a subtraction, which it lowercases
// with one table lookup per range and never walks. The class [^\uD800-[^body]] holds the characters of body, because U+D800 never
// occurs in a decoded string. A class stays as written when regexp2 does not walk it or when the rewrite could not be shown to hold
// exactly the characters regexp2 holds for it.
//
// regexp2 canonicalizes the ranges of a class after every addition. A positive set without a category or a subtraction whose ranges
// leave out one run away from both ends, only U+0000, or only U+10FFFF turns negated there, and every later addition is then left out
// instead of held. narrowed takes the set regexp2 holds after the scan from regexp2's own parser, so a class whose set turned negated
// while scanning is rewritten from the ranges it then holds, and foldedClass rules out a turn while lowercasing or folding.
func (c charClass) narrowed(src []rune, flags narrowFlags) (string, bool) {
	text, main := string(src[c.start:c.end]), string(src[c.main.from:c.main.to])
	if len(c.cats) > 0 {
		// regexp2 never walks the categories of a class, and one in a class decides its case-insensitive membership from category tables.
		return text, true
	}
	listing := `[` + main + `]`
	if c.negated {
		listing = `[^` + main + `]`
	}
	ranges, negated, ok := scannedRanges(listing, flags)
	if !ok || runeCount(ranges) <= wideRunes {
		return text, true
	}
	if !flags.fold {
		// Without the i option regexp2 walks a set only to test a loop for overlap, and never a negated one or one with a subtraction.
		if negated || c.subbed {
			return text, true
		}
		return `[^\uD800-[^` + main + `]]`, true
	}
	body := main
	if negated && !c.negated {
		// The set turned negated while scanning: regexp2 lowercases and folds the ranges it holds from then on.
		body = writtenRanges(ranges)
	}
	held, ok := foldedClass(body, ranges, negated || c.subbed, flags)
	if !ok {
		return text, true
	}
	lead := ""
	if c.subbed {
		// regexp2 lowercases a subtraction without folding it, and [\s\S-[...]] holds every character the subtraction does not remove.
		lead = `(?=[\s\S-` + string(src[c.sub.from:c.sub.to]) + `])`
	}
	switch {
	case negated:
		return `(?:` + lead + `(?!` + held + `)[^\uD800])`, true
	case lead != "":
		return `(?:` + lead + held + `)`, true
	default:
		return held, true
	}
}

// scannedRanges parses listing, a class read with the ECMAScript option and without the i option, and returns the ranges regexp2's
// set holds after scanning it and whether the set is negated. The scan adds the same ranges with the i option. It reports false when
// the set holds every character or its ranges cannot be read.
func scannedRanges(listing string, flags narrowFlags) ([][2]rune, bool, bool) {
	set, ok := parsedSet(listing, ecmaOptions(false, flags.uni))
	if !ok || set.IsAnything() {
		return nil, false, false
	}
	// Each member of a class adds at most eleven ranges, so the set holds fewer ranges than this bound.
	for n := 1; n <= 16*len(listing)+16; n++ {
		if found := set.GetIfNRanges(n); found != nil {
			ranges := make([][2]rune, len(found))
			for i, r := range found {
				ranges[i] = [2]rune{r.First, r.Last}
			}
			return ranges, set.IsNegated(), true
		}
	}
	return nil, false, false
}

// foldedClass returns a matcher for the characters regexp2 holds for a class body under the i option before any negation or
// subtraction, and false when that cannot be shown exact. regexp2 lowercases the ranges of the body, which [^\uD800-[^body]]
// reproduces without walking them, then walks every range and adds the case variants of its characters one at a time, which
// foldedClass lists in a case-sensitive class.
//
// ranges are the ranges regexp2 holds after scanning the class, and steady reports that the set is negated or has a subtraction,
// which keeps it from turning negated. Otherwise every set from the ranges lowercased to the folded result must keep away from the
// shapes that turn it negated (steadyGrowth). Adding a variant whose two neighbours are held merges two ranges while regexp2 walks
// them by position, which skips the range after the one it walks, so a body where that can happen stays as written.
func foldedClass(body string, ranges [][2]rune, steady bool, flags narrowFlags) (string, bool) {
	held := `[^\uD800-[^` + body + `]]`
	lower, ok := parsedSet(held, ecmaOptions(true, flags.uni))
	if !ok {
		return "", false
	}
	var variants []rune
	for _, r := range strs.Folding() {
		if lower.CharIn(r) {
			continue
		}
		for v := unicode.SimpleFold(r); v != r; v = unicode.SimpleFold(v) {
			if lower.CharIn(v) {
				variants = append(variants, r)
				break
			}
		}
	}
	folded := func(r rune) bool {
		if lower.CharIn(r) {
			return true
		}
		_, found := slices.BinarySearch(variants, r)
		return found
	}
	for _, v := range variants {
		if folded(v-1) && folded(v+1) {
			return "", false
		}
	}
	if !steady && !steadyGrowth(lowerSingles(ranges), folded) {
		return "", false
	}
	if len(variants) == 0 {
		return held, true
	}
	return `(?:` + held + `|(?-i:[` + runeRanges(variants) + `]))`, true
}

// steadyGrowth reports whether no set holding every character of kept and held by folded can take a shape regexp2's canonicalize
// turns negated: one run left out away from both ends, which holds U+0000 and U+10FFFF, only U+0000 left out, which holds U+10FFFF,
// or only U+10FFFF left out, which holds U+10FFFE. A positive set grows from kept to folded while regexp2 lowercases and folds it, so
// when folded holds neither U+10FFFF nor U+10FFFE no step can take a shape. Otherwise a character of kept between the first and last
// characters folded leaves out keeps every step from leaving out a single run or a single character.
func steadyGrowth(kept [][2]rune, folded func(rune) bool) bool {
	if !folded(unicode.MaxRune) && !folded(unicode.MaxRune-1) {
		return true
	}
	first, last, ok := excludedBounds(kept, folded)
	return ok && slices.ContainsFunc(kept, func(k [2]rune) bool { return max(k[0], first+1) <= min(k[1], last-1) })
}

// excludedBounds returns the first and last characters that folded leaves out, which all lie outside kept, and false when folded holds
// every character. Outside kept folded holds only case variants and lowercase images, so each scan stops after a few thousand steps.
func excludedBounds(kept [][2]rune, folded func(rune) bool) (rune, rune, bool) {
	gaps := gapsOf(kept)
	first, found := rune(0), false
	for _, gap := range gaps {
		for r := gap[0]; r <= gap[1] && !found; r++ {
			first, found = r, !folded(r)
		}
		if found {
			break
		}
	}
	if !found {
		return 0, 0, false
	}
	for i := len(gaps) - 1; i >= 0; i-- {
		for r := gaps[i][1]; r >= gaps[i][0]; r-- {
			if !folded(r) {
				return first, r, true
			}
		}
	}
	return first, first, true
}

// lowerSingles returns ranges, which are in order, with each single character replaced by its lowercase the way regexp2 starts
// lowercasing a class, sorted and merged.
func lowerSingles(ranges [][2]rune) [][2]rune {
	out := make([][2]rune, 0, len(ranges))
	for _, r := range ranges {
		if r[0] == r[1] {
			lower := unicode.ToLower(r[0])
			r = [2]rune{lower, lower}
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b [2]rune) int { return cmp.Compare(a[0], b[0]) })
	merged := out[:0]
	for _, r := range out {
		if n := len(merged); n > 0 && r[0] <= merged[n-1][1]+1 {
			merged[n-1][1] = max(merged[n-1][1], r[1])
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

// gapsOf returns the runs of characters that ranges, which are in order and apart, leave out.
func gapsOf(ranges [][2]rune) [][2]rune {
	var gaps [][2]rune
	next := rune(0)
	for _, r := range ranges {
		if r[0] > next {
			gaps = append(gaps, [2]rune{next, r[0] - 1})
		}
		next = r[1] + 1
	}
	if next <= unicode.MaxRune {
		gaps = append(gaps, [2]rune{next, unicode.MaxRune})
	}
	return gaps
}

// runeCount returns how many characters ranges cover.
func runeCount(ranges [][2]rune) int {
	n := 0
	for _, r := range ranges {
		n += int(r[1]-r[0]) + 1
	}
	return n
}

// writtenRanges writes ranges as the members of a class.
func writtenRanges(ranges [][2]rune) string {
	var b strings.Builder
	for _, r := range ranges {
		b.WriteString(classRune(r[0]))
		if r[1] > r[0] {
			b.WriteByte('-')
			b.WriteString(classRune(r[1]))
		}
	}
	return b.String()
}

// parsedSet parses pattern with regexp2's parser and returns the first character set in its tree.
func parsedSet(pattern string, options syntax.RegexOptions) (*syntax.CharSet, bool) {
	tree, err := syntax.Parse(pattern, syntax.ParseOptions{RegexOptions: options})
	if err != nil {
		return nil, false
	}
	return firstSet(tree.Root)
}

// firstSet returns the first character set in a depth-first walk from node.
func firstSet(node *syntax.RegexNode) (*syntax.CharSet, bool) {
	if node == nil {
		return nil, false
	}
	if node.Set != nil {
		return node.Set, true
	}
	for _, child := range node.Children {
		if set, ok := firstSet(child); ok {
			return set, true
		}
	}
	return nil, false
}

// ecmaOptions returns the regexp2 parser options for the ECMAScript option with the i and u options as given.
func ecmaOptions(fold, uni bool) syntax.RegexOptions {
	options := syntax.ECMAScript
	if fold {
		options |= syntax.IgnoreCase
	}
	if uni {
		options |= syntax.Unicode
	}
	return options
}

// runeRanges writes ascending runes as character class ranges.
func runeRanges(runes []rune) string {
	var b strings.Builder
	for i := 0; i < len(runes); {
		j := i
		for j+1 < len(runes) && runes[j+1] == runes[j]+1 {
			j++
		}
		b.WriteString(classRune(runes[i]))
		if j > i {
			b.WriteByte('-')
			b.WriteString(classRune(runes[j]))
		}
		i = j + 1
	}
	return b.String()
}

// classRune writes r for a character class: a \u escape inside the Basic Multilingual Plane, which the ECMAScript option reads
// without the u option, and the character itself above it.
func classRune(r rune) string {
	if r <= 0xFFFF {
		return fmt.Sprintf(`\u%04X`, r)
	}
	return string(r)
}
