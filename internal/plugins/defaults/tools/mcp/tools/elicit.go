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
	// formBatch is how many form fields one set of questions asks, and formAttempts is how many refused answers a field may get before
	// the form is declined
	formBatch    = 5
	formAttempts = 3
)

// elicitor answers a server that asks the user for input. It asks form fields as questions in the session with a call running on the
// server, and asks for a consent through the approvals when no one can answer questions there. It asks whether to open a link, and it
// declines when no one can be asked at all. Text from the server loses its Unicode TAG characters before anyone reads it.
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

// Metrics returns the requests, the accepted and declined answers and the errors, for the server status. A count that never moved is
// zero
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
	message := cmp.Or(term.StripTags(params.Message), fmt.Sprintf("The MCP server %s asks for your approval.", name))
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

// consented answers a form where no one can answer questions: it asks for a consent with the requested fields listed, and an accepted
// consent sends what consentContent builds. A form that a consent cannot answer is declined
func (e *elicitor) consented(ctx context.Context, message string, params *mcp.ElicitParams) *mcp.ElicitResult {
	answer, metric := e.consent(ctx, message, summary(params, e.server.name))
	if answer != "accept" {
		e.count(metric)
		return &mcp.ElicitResult{Action: answer}
	}
	content := consentContent(params.RequestedSchema)
	if content == nil {
		log.Warn().Str("server", e.server.name).Msg("MCP server elicitation needs form input that no one in this session can give, so it is declined")
		e.count("declined")
		return &mcp.ElicitResult{Action: "decline"}
	}
	e.count(metric)
	return &mcp.ElicitResult{Action: "accept", Content: content}
}

// consentContent returns the content that an accepted consent sends for a requested schema. A schema with no required field gets
// empty content, a single required boolean field gets true, and a single required field that offers allow_once gets allow_once. Every
// other schema needs real form input and gets nil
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

// summary returns the text under a consent: a line for each property in the requested schema with its name, its type and its
// description, without Unicode TAG characters, or a plain request for approval when the schema has no properties
func summary(params *mcp.ElicitParams, server string) string {
	props, _ := params.RequestedSchema["properties"].(map[string]any)
	if len(props) == 0 {
		return fmt.Sprintf("The MCP server %s asks for your approval.", server)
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
	return fmt.Sprintf("The MCP server %s asks for:\n%s", server, strings.Join(lines, "\n"))
}

// shownValue returns a schema value as text: a string unchanged, an empty text when the value is missing, false, zero or empty, and
// any other value printed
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

// Property names in the order the server wrote them, any it left out of that order last by name
func order(props map[string]any, written []string) []string {
	out := slices.DeleteFunc(slices.Clone(written), func(n string) bool { _, ok := props[n]; return !ok })
	rest := slices.DeleteFunc(slices.Sorted(maps.Keys(props)), func(n string) bool { return slices.Contains(out, n) })
	return append(out, rest...)
}

// ask asks the user for a consent and counts the answer
func (e *elicitor) ask(ctx context.Context, message, detail string) string {
	answer, metric := e.consent(ctx, message, detail)
	e.count(metric)
	return answer
}

// consent asks the user with a call running on the server to accept or decline, and returns the answer with the metric it counts
// under. The question goes to the session when it can ask questions, otherwise to the approvals. The answer is decline when no one can
// be asked, and cancel when the user dismissed the question or the time ran out
func (e *elicitor) consent(ctx context.Context, message, detail string) (string, string) {
	base, env := e.server.callContext(ctx)
	if env == nil || env.Clarify == nil && env.Gate == nil {
		log.Info().Str("server", e.server.name).Msg("MCP server elicitation declined: no one can answer in this session")
		return "decline", "declined"
	}
	askCtx, cancel := context.WithTimeout(base, e.config.Timeout)
	defer cancel()
	if env.Clarify == nil {
		// The approvals fire their own hooks for the consent and the answer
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
	// Like any approval, the consent asked and the answer go to the approval hooks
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

// formField is one field in a form from a server. Its choices are the labels a user reads, without Unicode TAG characters, and its
// constants are the exact values the server gets back
type formField struct {
	name     string
	spec     map[string]any
	required bool
	choices  []string
	consts   []any
	multi    bool
	pattern  *regexp2.Regexp
}

// formFields returns the fields in a flat requested schema in the order the server wrote them, or an invalid params error for a schema
// outside the primitive subset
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

// titled returns the titles and the constants in a titled enum. A title loses its Unicode TAG characters, and an option without a
// title shows its constant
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

// question returns the question for a field: its label, whether it is required, its description, limits and default, and why the last
// answer was refused. Every text from the server in it loses its Unicode TAG characters
func (f *formField) question(problem string) string {
	label := term.StripTags(f.name)
	if title, _ := f.spec["title"].(string); term.StripTags(title) != "" {
		label = term.StripTags(title) + ", the field " + label
	}
	if f.required {
		label += ", which is needed"
	}
	parts := []string{label + "."}
	if description, _ := f.spec["description"].(string); term.StripTags(description) != "" {
		parts = append(parts, strs.Full(term.StripTags(description)))
	}
	var limits []string
	for _, rule := range []struct{ key, words string }{{"minLength", "at least %v characters"}, {"maxLength", "at most %v characters"},
		{"minimum", "at least %v"}, {"maximum", "at most %v"}, {"minItems", "at least %v choices"}, {"maxItems", "at most %v choices"},
		{"format", "in the format %v"}} {
		if v, ok := f.spec[rule.key]; ok {
			limits = append(limits, term.StripTags(fmt.Sprintf(rule.words, v)))
		}
	}
	if pattern, _ := f.spec["pattern"].(string); pattern != "" {
		limits = append(limits, "matching "+term.StripTags(pattern))
	}
	switch f.spec["type"] {
	case "integer":
		limits = append([]string{"a whole number"}, limits...)
	case "number":
		limits = append([]string{"a number"}, limits...)
	}
	if len(limits) > 0 {
		parts = append(parts, "It must be "+strings.Join(limits, ", ")+".")
	}
	if def, ok := f.spec["default"]; ok {
		parts = append(parts, term.StripTags(fmt.Sprintf("Skip it to use %v.", def)))
	}
	if problem != "" {
		parts = append(parts, "Your last answer was refused, because "+problem+".")
	}
	return strings.Join(parts, " ")
}

// value returns the answer checked against the field schema, or why it does not fit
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
			return nil, fmt.Sprintf("it needs at least %s", strs.Count(n, "choice"))
		}
		if n, ok := f.limit("maxItems"); ok && len(out) > n {
			return nil, fmt.Sprintf("it allows at most %s", strs.Count(n, "choice"))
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
			return nil, fmt.Sprintf("“%s” is not a whole number", text)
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
		return nil, fmt.Sprintf("it needs at least %s", strs.Count(n, "character"))
	}
	if n, ok := f.limit("maxLength"); ok && length > n {
		return nil, fmt.Sprintf("it allows at most %s", strs.Count(n, "character"))
	}
	if f.pattern != nil {
		if matched, err := f.pattern.MatchString(text); err != nil || !matched {
			return nil, "it does not match the pattern " + term.StripTags(fmt.Sprint(f.spec["pattern"]))
		}
	}
	return text, format(fmt.Sprint(f.spec["format"]), text)
}

// constOf returns the constant for a shown choice, in any casing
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

// within returns why a number is below the field minimum or above its maximum, and nothing when it fits
func (f *formField) within(n float64) string {
	if v, ok := seconds(f.spec["minimum"]); ok && n < v {
		return "it must be at least " + strs.Number(v)
	}
	if v, ok := seconds(f.spec["maximum"]); ok && n > v {
		return "it must be at most " + strs.Number(v)
	}
	return ""
}

// format returns why a text does not fit its email, uri, date or date-time format, and nothing when it fits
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

// form asks every field in a form, a few at a time, and asks a refused field again. Then it shows the answers for the user to send or
// keep back
func (e *elicitor) form(ctx context.Context, message string, fields []*formField) (*mcp.ElicitResult, *mcp.RPCError) {
	base, env := e.server.callContext(ctx)
	name := e.server.name
	if env == nil || env.Clarify == nil {
		log.Info().Str("server", name).Msg("MCP server form elicitation declined: no one can answer questions in this session")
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
	review := []string{fmt.Sprintf("Your answers for the MCP server %s:", name)}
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

// link asks whether to open the link in a URL mode elicitation. The question shows the whole link, its domain and the warnings that a
// spoofed or unsafe link earns. An accepted step is waited on until the server reports it finished
func (e *elicitor) link(ctx context.Context, params *mcp.ElicitParams) (*mcp.ElicitResult, *mcp.RPCError) {
	name := e.server.name
	u, err := url.Parse(strings.TrimSpace(params.URL))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" {
		e.count("errors")
		log.Warn().Str("server", name).Str("url", strs.Head(mcp.Redact(params.URL), 200)).
			Msg("MCP server sent a url mode elicitation with an unusable url")
		return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams,
			Message: fmt.Sprintf("Invalid params: a url mode elicitation needs an absolute http or https url with a host, got %q", params.URL)}
	}
	message := cmp.Or(term.StripTags(params.Message), fmt.Sprintf("The MCP server %s asks you to open a link.", name))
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

// linkText returns the consent text for a link: the whole link through mcp.ShownLink, its registrable domain, and warnings for a site
// name with invisible characters or international letters, a user name before the host, or no encryption
func linkText(u *url.URL, server string) string {
	host := strings.ToLower(u.Hostname())
	// A site name with characters that show nothing is shown with every character outside printable ASCII escaped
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
	lines := []string{fmt.Sprintf("The MCP server %s asks you to open this link:", server), "  " + mcp.ShownLink(u), "Site: " + domain}
	if ascii != domain {
		lines[2] += ", at " + ascii
	}
	switch {
	case invisible:
		lines = append(lines, fmt.Sprintf("⚠ The site name has characters that do not show, written here as escapes: %s. Check that it is the site you expect.", host))
	case strings.Contains(ascii, "xn--") || ascii != host:
		shown, err := idna.Display.ToUnicode(ascii)
		if err != nil {
			shown = host
		}
		lines = append(lines, fmt.Sprintf("⚠ The site name uses letters from other alphabets. It reads %s and is really %s, so check that it is the site you expect.", shown, ascii))
	}
	if u.User != nil {
		lines = append(lines, fmt.Sprintf("⚠ The link puts a user name before the site, so the site it really opens is %s.", ascii))
	}
	if u.Scheme == "http" && !httpx.Loopback(ascii) {
		lines = append(lines, "⚠ The link is not encrypted (it starts with http://).")
	}
	return strings.Join(append(lines, "Accept, then finish the step on that page. What you enter there goes to the site and never through icebath."), "\n")
}

// Complete marks a browser step that the server reported finished
func (e *elicitor) Complete(id string) {
	e.mu.Lock()
	done, ok := e.pending[id]
	delete(e.pending, id)
	e.mu.Unlock()
	if !ok {
		log.Debug().Str("server", e.server.name).Str("id", strs.Head(term.StripTags(id), 80)).
			Msg("MCP server reported an unknown or finished elicitation, which is ignored")
		return
	}
	close(done)
	log.Info().Str("server", e.server.name).Str("id", strs.Head(term.StripTags(id), 80)).
		Msg("MCP server reports that an elicitation's browser step finished")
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
