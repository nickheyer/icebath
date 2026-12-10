// Middlewares the code of the extensions of a profile registers, standing in the path of every request its sessions send the model and of
// every tool call they run: in the order each asks for, each reads what goes out and may change it, refuse it or answer it in its place,
// and reads what comes back and may change it. Made of the transport host's exchangers for every wire and of the tools host's wrappers. A
// middleware whose code stopped is started again as it is asked. One that fails, runs out of time or whose code cannot start is passed
// over, or fails the request in words when it holds requests closed. It never sees a credential, never sets one and never changes where a
// request goes
package middleware

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the middlewares of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.Middleware{})

const (
	// Time one ask gets when the middleware names none, and the most it may name
	askLimit = 5 * time.Second
	mostAsk  = 30 * time.Second
	// Largest body a middleware may put in the place of a request's or an answer's
	mostBody = 32 << 20
	// How long a failure of a middleware is kept for the doctor
	failureLife = time.Hour
)

// Phases of a request a middleware takes part in, and how its part in one ended, as monitoring counts them
const (
	phaseRequest = "request"
	phaseAnswer  = "answer"
	phaseStream  = "stream"
	phaseTool    = "tool"
	phaseResult  = "result"

	endKept     = "kept"
	endChanged  = "changed"
	endRefused  = "refused"
	endAnswered = "answered"
	endFailed   = "failed"
)

// Kind of event of the part a middleware took in one phase
const asked = "icebath.extensions.middleware"

type chain struct {
	host    *extensions.Extensions
	metrics *monitoring.Registry
	mu      sync.Mutex
	// Failures of each middleware of late, by profile, extension and key
	failures map[string]*failure
}

// Failures of one middleware: how many of late, the words of the last and when it was
type failure struct {
	count int
	last  string
	at    time.Time
}

func Register(transports *transport.Registry, toolset *tools.Registry, kinds *extensions.Registry, checks *doctor.Registry,
	reports *status.Registry, metrics *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "request middleware", Spec: &protocolv1.Middleware{}, Grant: "middleware",
		Trust: "Stands in the path of every request to the model: it reads and can change what the agent sends, the session's messages and the " +
			"tools included, what the model answers, and the tool calls the agent makes.", Private: true}}})
	c := &chain{host: kinds.Host(), metrics: metrics, failures: map[string]*failure{}}
	transports.Register(c)
	toolset.Register(c)
	checks.Register(c)
	reports.Register(c)
	metrics.Register(c)
}

// Factories returns nil because middleware does not add any API modes
func (*chain) Factories() map[provider.APIMode]provider.Factory { return nil }

// Tools returns nil because middleware does not add any tools
func (*chain) Tools() []tools.Def { return nil }

// One middleware an extension registered, with the guest of its code
type link struct {
	guest     *extensions.Guest
	extension *extensions.Extension
	key       string
	spec      *protocolv1.Middleware
	name      string
}

func (l link) title() string {
	return cmp.Or(strings.TrimSpace(l.spec.GetTitle()), l.name)
}

// The middleware as a user reads it in words
func (l link) said() string {
	return "the request middleware " + l.title() + " of the extension " + l.extension.Title()
}

// Time one ask of the middleware gets
func (l link) limit() time.Duration {
	given := l.spec.GetTimeout().AsDuration()
	if given <= 0 {
		return askLimit
	}
	return min(max(given, 100*time.Millisecond), mostAsk)
}

// Key of the middleware among those of every profile
func (l link) at(profile string) string {
	return profile + "\x00" + l.extension.Name + "\x00" + l.key
}

// Middlewares of the guests, as their code last registered them, in the order of the chain: by the place each asks for, then by the names
// of their extensions and their own
func links(guests []*extensions.Guest) []link {
	var out []link
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.Middleware](guest) {
			out = append(out, link{guest: guest, extension: guest.Extension(), key: item.Key, spec: item.Spec,
				name: strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))})
		}
	}
	slices.SortStableFunc(out, func(a, b link) int {
		return cmp.Or(cmp.Compare(a.spec.GetOrder(), b.spec.GetOrder()), cmp.Compare(a.extension.Name, b.extension.Name),
			cmp.Compare(a.key, b.key))
	})
	return out
}

// Middlewares of the chain that take a phase of a request of the wire, one of a helper model only when they take those
func taking(chained []link, take func(*protocolv1.Middleware) bool, wire string, helper bool) []link {
	return slices.DeleteFunc(slices.Clone(chained), func(l link) bool {
		wires := l.spec.GetWires()
		return !take(l.spec) || helper && !l.spec.GetHelpers() || wire != "" && len(wires) > 0 && !slices.Contains(wires, wire)
	})
}

// Asks the middleware within its time, its extension's code started again first when it stopped, as after a crash
func (c *chain) ask(ctx context.Context, l link, request, result proto.Message) error {
	return l.guest.Call(ctx, kind, l.key, request, result, l.limit())
}

// Notes how the middleware's part in a phase ended for monitoring, and a failure of it for the doctor and the log. A failure of one that
// holds requests closed is what fails the request, in words
func (c *chain) ended(profile string, l link, phase, end string, err error) error {
	if host := c.metrics.Host(); host != nil {
		host.Tell(monitoring.Event{Name: asked, Labels: map[string]string{"phase": phase, "outcome": end}})
	}
	if err == nil {
		return nil
	}
	c.mu.Lock()
	kept := c.failures[l.at(profile)]
	if kept == nil || time.Since(kept.at) > failureLife {
		kept = &failure{}
		c.failures[l.at(profile)] = kept
	}
	kept.count, kept.last, kept.at = kept.count+1, err.Error(), time.Now()
	c.mu.Unlock()
	log.Warn().Str("profile", profile).Str("extension", l.extension.Name).Str("middleware", l.name).Str("phase", phase).Err(err).
		Msg("A request middleware of an extension failed")
	if !l.spec.GetClosed() {
		return nil
	}
	return &transport.Refusal{Message: strs.Capital(l.said()) + " failed, and it holds requests closed, so this one did not go on: " +
		strs.Lower(strs.Full(err.Error()))}
}

// What the middleware did, as a trace keeps it: its extension, its own name and title, why in its own words when it said, and what it
// changed
func (l link) entry(reason string, did map[string]any) map[string]any {
	entry := map[string]any{"source": "extension", "extension": l.extension.Name, "name": l.name, "title": l.title()}
	if reason = strings.TrimSpace(reason); reason != "" {
		entry["reason"] = reason
	}
	maps.Copy(entry, did)
	return entry
}

// Appends what a middleware did to the request to the exchange's trace, which the attempt carries as it goes out and the hooks of the
// request hear as its middleware trace
func traced(ex *transport.Exchange, entry map[string]any) {
	if ex.Trace != nil {
		*ex.Trace = append(*ex.Trace, entry)
	}
}

// Says in the log why the middleware changed what it took in a phase, when it gave a reason
func reasoned(profile string, l link, phase, reason string) {
	if reason = strings.TrimSpace(reason); reason != "" {
		log.Debug().Str("profile", profile).Str("extension", l.extension.Name).Str("middleware", l.name).Str("phase", phase).
			Str("reason", reason).Msg("A request middleware of an extension changed what it took")
	}
}

// A body a middleware put in place, refused when it is no JSON object or larger than a body may be
func checked(given []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(given)
	switch {
	case len(trimmed) > mostBody:
		return nil, fmt.Errorf("the body it gave is larger than %d MB", mostBody>>20)
	case len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed):
		return nil, errors.New("the body it gave is no JSON object")
	}
	return trimmed, nil
}

// Profile of the settings a request goes out under, empty for one of no profile
func profileOf(ex *transport.Exchange) string {
	if ex.Request == nil || ex.Request.Config == nil {
		return ""
	}
	return ex.Request.Config.Profile()
}

// Every request the sessions of a profile send the model goes through the middlewares of its extensions that take it, in the order of the
// chain: each may change it, refuse it or answer it in its place before it goes, and change what comes back, whole or piece by piece. The
// extensions of the profile are started first, as for its hooks, so a middleware whose code is still starting is waited for, not skipped.
// Each one that changed the request is noted on the exchange's trace
func (c *chain) Exchange(ctx context.Context, ex *transport.Exchange,
	send func(ctx context.Context, call *http.Request, body []byte) (*http.Response, error)) (*http.Response, error) {
	direct := func() (*http.Response, error) { return send(ctx, ex.Call, ex.Body) }
	profile := profileOf(ex)
	if profile == "" {
		return direct()
	}
	turn := hooks.TurnOf(ctx)
	wire, helper := string(ex.Route.Mode), turn.Helper != ""
	chained := links(c.host.Guests(ex.Request.Config))
	before := taking(chained, (*protocolv1.Middleware).GetRequests, wire, helper)
	after := taking(chained, (*protocolv1.Middleware).GetAnswers, wire, helper)
	pieces := taking(chained, (*protocolv1.Middleware).GetStreams, wire, helper)
	if len(before)+len(after)+len(pieces) == 0 {
		return direct()
	}
	content, encoding, ok := transport.Decoded(ex.Call, ex.Body)
	if !ok {
		return direct()
	}
	model := ex.Route.Model
	if ex.Request.Model != "" {
		model = ex.Request.Model
	}
	request := &protocolv1.MiddlewareRequest{Wire: wire, Provider: ex.Route.Provider, Model: model, Session: cmp.Or(turn.Session,
		ex.Request.SessionID), Turn: turn.ID, Helper: turn.Helper, Headers: transport.Visible(ex.Call.Header), Body: content, Stream: ex.Stream}
	set := map[string]string{}
	changed := false
	for _, l := range before {
		change := &protocolv1.MiddlewareChange{}
		if err := c.ask(ctx, l, request, change); err != nil {
			if refusal := c.ended(profile, l, phaseRequest, endFailed, err); refusal != nil {
				return nil, refusal
			}
			continue
		}
		if refuse := strings.TrimSpace(change.GetRefuse()); refuse != "" {
			c.ended(profile, l, phaseRequest, endRefused, nil)
			return nil, &transport.Refusal{Message: strs.Capital(l.said()) + " stopped this request to the model before it went out: " +
				strs.Lower(strs.Full(refuse))}
		}
		if len(change.GetAnswer()) > 0 {
			c.ended(profile, l, phaseRequest, endAnswered, nil)
			return answered(ex, change), nil
		}
		did := map[string]any{}
		if len(change.GetBody()) > 0 {
			given, err := checked(change.GetBody())
			if err != nil {
				if refusal := c.ended(profile, l, phaseRequest, endFailed, err); refusal != nil {
					return nil, refusal
				}
				continue
			}
			if !bytes.Equal(given, request.Body) {
				request.Body, changed, did["body"] = given, true, true
			}
		}
		var named []any
		for _, name := range slices.Sorted(maps.Keys(change.GetHeaders())) {
			key, value := http.CanonicalHeaderKey(name), change.GetHeaders()[name]
			if current, ok := request.Headers[key]; transport.Withheld(key) || ok && current == value {
				continue
			}
			set[key], request.Headers[key] = value, value
			named = append(named, key)
		}
		if len(named) > 0 {
			did["headers"] = named
		}
		end := endKept
		if len(did) > 0 {
			end = endChanged
			traced(ex, l.entry(change.GetReason(), did))
			reasoned(profile, l, phaseRequest, change.GetReason())
		}
		c.ended(profile, l, phaseRequest, end, nil)
	}
	call, sent := ex.Call, ex.Body
	if len(set) > 0 {
		call = call.Clone(ctx)
		for name, value := range set {
			call.Header.Set(name, value)
		}
	}
	if changed {
		encoded, err := transport.Encoded(request.Body, encoding)
		if err != nil {
			return nil, err
		}
		sent = encoded
	}
	response, err := send(ctx, call, sent)
	if err != nil || response.StatusCode < 200 || response.StatusCode > 299 {
		return response, err
	}
	if ex.Stream {
		if len(pieces) == 0 {
			return response, nil
		}
		return c.streamed(ctx, profile, pieces, request, ex, response)
	}
	if len(after) == 0 {
		return response, nil
	}
	data, err := transport.ReadBody(response)
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	for _, l := range after {
		change := &protocolv1.MiddlewareChange{}
		err := c.ask(ctx, l, &protocolv1.MiddlewareAnswer{Request: request, Status: int32(response.StatusCode),
			Headers: transport.Visible(response.Header), Body: data}, change)
		if err != nil {
			if refusal := c.ended(profile, l, phaseAnswer, endFailed, err); refusal != nil {
				return nil, refusal
			}
			continue
		}
		if refuse := strings.TrimSpace(change.GetRefuse()); refuse != "" {
			c.ended(profile, l, phaseAnswer, endRefused, nil)
			return nil, &transport.Refusal{Message: strs.Capital(l.said()) + " stopped the model's answer: " + strs.Lower(strs.Full(refuse))}
		}
		end := endKept
		if len(change.GetBody()) > 0 {
			given, err := checked(change.GetBody())
			if err != nil {
				if refusal := c.ended(profile, l, phaseAnswer, endFailed, err); refusal != nil {
					return nil, refusal
				}
				continue
			}
			if !bytes.Equal(given, data) {
				data, end = given, endChanged
				reasoned(profile, l, phaseAnswer, change.GetReason())
			}
		}
		c.ended(profile, l, phaseAnswer, end, nil)
	}
	return transport.Replaced(response, data), nil
}

// The answer a middleware gave in the place of the provider's, its status 200 when it named none. A streamed request's as a stream of the
// type its wire reads
func answered(ex *transport.Exchange, change *protocolv1.MiddlewareChange) *http.Response {
	header := http.Header{}
	switch {
	case ex.Stream && ex.Route.Mode == provider.ModeBedrockConverse:
		header.Set("Content-Type", "application/vnd.amazon.eventstream")
	case ex.Stream:
		header.Set("Content-Type", "text/event-stream")
	default:
		header.Set("Content-Type", "application/json")
	}
	code := int(change.GetStatus())
	if code == 0 {
		code = http.StatusOK
	}
	return &http.Response{Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), StatusCode: code, Proto: "HTTP/1.1", ProtoMajor: 1,
		ProtoMinor: 1, Header: header, Body: io.NopCloser(bytes.NewReader(change.GetAnswer())), ContentLength: int64(len(change.GetAnswer())),
		Request: ex.Call}
}

// A streamed answer handed to the middlewares that take its pieces, each piece as it comes through each in turn, what they leave written
// to the body the client reads: the provider's own bytes where a piece is as it came
func (c *chain) streamed(ctx context.Context, profile string, links []link, request *protocolv1.MiddlewareRequest, ex *transport.Exchange,
	response *http.Response) (*http.Response, error) {
	pieces, err := transport.NewPieces(response, ex.Route.Mode == provider.ModeAnthropicMessages)
	if err != nil {
		response.Body.Close()
		return nil, err
	}
	reader, writer := io.Pipe()
	go c.pump(ctx, profile, links, request, pieces, response.Body, writer)
	out := *response
	out.Header = response.Header.Clone()
	out.Header.Del("Content-Length")
	out.Header.Del("Content-Encoding")
	out.ContentLength, out.Uncompressed, out.Body = -1, true, reader
	return &out, nil
}

// Hands each piece of the stream through the middlewares in turn and writes what they leave, then asks each for what it held back as the
// stream ended. The stream fails as the provider's failed, or in words where a middleware that holds requests closed failed
func (c *chain) pump(ctx context.Context, profile string, links []link, request *protocolv1.MiddlewareRequest, pieces *transport.Pieces,
	body io.Closer, out *io.PipeWriter) {
	defer body.Close()
	through := func(given [][]byte, done bool) ([][]byte, error) {
		for _, l := range links {
			kept := &protocolv1.MiddlewarePieces{}
			err := c.ask(ctx, l, &protocolv1.MiddlewarePieces{Wire: request.GetWire(), Session: request.GetSession(),
				Turn: request.GetTurn(), Pieces: given, Done: done}, kept)
			if err != nil {
				if refusal := c.ended(profile, l, phaseStream, endFailed, err); refusal != nil {
					return nil, refusal
				}
				continue
			}
			end := endKept
			if !samePieces(given, kept.GetPieces()) {
				end = endChanged
			}
			given = kept.GetPieces()
			c.ended(profile, l, phaseStream, end, nil)
		}
		return given, nil
	}
	write := func(raw []byte, original json.RawMessage, left [][]byte) error {
		if len(left) == 1 && original != nil && transport.Canonical(left[0]) == transport.Canonical(original) {
			_, err := out.Write(raw)
			return err
		}
		for _, piece := range left {
			if _, err := out.Write(pieces.Encode(piece)); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		raw, piece, err := pieces.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				out.CloseWithError(err)
				return
			}
			break
		}
		if piece == nil {
			if _, err := out.Write(raw); err != nil {
				return
			}
			continue
		}
		left, err := through([][]byte{piece}, false)
		if err != nil {
			out.CloseWithError(err)
			return
		}
		if err := write(raw, piece, left); err != nil {
			return
		}
	}
	held, err := through(nil, true)
	if err != nil {
		out.CloseWithError(err)
		return
	}
	if err := write(nil, nil, held); err != nil {
		return
	}
	if tail := pieces.Tail(); len(tail) > 0 {
		out.Write(tail)
	}
	out.Close()
}

// Whether two lists of pieces say the same, each as JSON
func samePieces(a, b [][]byte) bool {
	return slices.EqualFunc(a, b, func(x, y []byte) bool { return transport.Canonical(x) == transport.Canonical(y) })
}

// Every tool call of a session of the profile goes through the middlewares of its extensions that take tool calls and their results: each
// may change the arguments or refuse the call before it runs, and change the result the model reads
func (c *chain) Wrap(ctx context.Context, def tools.Def, call *tools.Call,
	next func(ctx context.Context, args map[string]any) string) string {
	if call.Env == nil || call.Env.Config == nil {
		return next(ctx, nil)
	}
	profile := call.Env.Config.Profile()
	chained := links(c.host.Guests(call.Env.Config))
	before := taking(chained, (*protocolv1.Middleware).GetTools, "", false)
	after := taking(chained, (*protocolv1.Middleware).GetResults, "", false)
	if len(before)+len(after) == 0 {
		return next(ctx, nil)
	}
	turn := hooks.TurnOf(ctx).ID
	args := call.Args
	var given map[string]any
	for _, l := range before {
		held, err := structpb.NewStruct(plain(args))
		if err != nil {
			held = &structpb.Struct{}
		}
		change := &protocolv1.MiddlewareToolChange{}
		if err := c.ask(ctx, l, &protocolv1.MiddlewareTool{Tool: def.Name, Args: held, Session: call.SessionID, Call: call.ToolCallID,
			Turn: turn}, change); err != nil {
			if refusal := c.ended(profile, l, phaseTool, endFailed, err); refusal != nil {
				return tools.ErrorResult(refusal)
			}
			continue
		}
		if refuse := strings.TrimSpace(change.GetRefuse()); refuse != "" {
			c.ended(profile, l, phaseTool, endRefused, nil)
			return tools.ErrorResult(errors.New(strs.Capital(l.said()) + " refused this call: " + strs.Lower(strs.Full(refuse))))
		}
		end := endKept
		if change.GetArgs() != nil {
			args, given, end = change.GetArgs().AsMap(), change.GetArgs().AsMap(), endChanged
			call.Trace = append(call.Trace, l.entry(change.GetReason(), map[string]any{"args": true}))
			reasoned(profile, l, phaseTool, change.GetReason())
		}
		c.ended(profile, l, phaseTool, end, nil)
	}
	result := next(ctx, given)
	for _, l := range after {
		held, err := structpb.NewStruct(plain(call.Args))
		if err != nil {
			held = &structpb.Struct{}
		}
		change := &protocolv1.MiddlewareResultChange{}
		if err := c.ask(ctx, l, &protocolv1.MiddlewareResult{Tool: def.Name, Args: held, Session: call.SessionID, Call: call.ToolCallID,
			Result: result}, change); err != nil {
			if refusal := c.ended(profile, l, phaseResult, endFailed, err); refusal != nil {
				return tools.ErrorResult(refusal)
			}
			continue
		}
		end := endKept
		if change.Result != nil {
			result, end = change.GetResult(), endChanged
			reasoned(profile, l, phaseResult, change.GetReason())
		}
		c.ended(profile, l, phaseResult, end, nil)
	}
	return result
}

// Arguments of a call as JSON reads them, so any value they hold travels as a protocol value
func plain(args map[string]any) map[string]any {
	data, err := json.Marshal(args)
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	json.Unmarshal(data, &out)
	return out
}

func (c *chain) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.middleware", Title: "Request middlewares of extensions", Area: doctor.AreaExtensions, Order: 64,
		Run: c.check}}
}

// The middlewares of the profile's extensions: each one that failed within the hour, and each one in the path of every request as a note,
// since what it does with the requests is its extension's
func (c *chain) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	profile := cfg.Profile()
	var out []doctor.Finding
	for _, l := range links(c.host.Known(profile)) {
		if count, last := c.failing(profile, l); count > 0 {
			level := doctor.Warn
			fix := "Check the " + l.extension.Title() + " log in /extensions. Its middleware is skipped while it fails."
			if l.spec.GetClosed() {
				level = doctor.Fail
				fix = "Check the " + l.extension.Title() + " log in /extensions. Requests fail while its middleware fails, because it fails closed."
			}
			out = append(out, doctor.Finding{Status: level, Text: strs.Capital(l.said()) + " failed " + strs.Count(count, "time") +
				" in the last hour", Detail: strs.Full(last), Fix: fix, Key: "failing:" + l.extension.Name + "/" + l.key})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.Capital(l.said()) + " intercepts " + l.takes(),
			Key: "path:" + l.extension.Name + "/" + l.key})
	}
	return out, nil
}

// How many times the middleware failed within the hour, and the words of the last failure
func (c *chain) failing(profile string, l link) (int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.failures[l.at(profile)]
	if kept == nil || time.Since(kept.at) > failureLife {
		return 0, ""
	}
	return kept.count, kept.last
}

// What the middleware takes, in words
func (l link) takes() string {
	var parts []string
	if l.spec.GetRequests() {
		parts = append(parts, "requests to the model")
	}
	if l.spec.GetAnswers() || l.spec.GetStreams() {
		parts = append(parts, "the model's answers")
	}
	if l.spec.GetTools() {
		parts = append(parts, "tool calls")
	}
	if l.spec.GetResults() {
		parts = append(parts, "tool results")
	}
	if len(parts) == 0 {
		return "nothing yet"
	}
	return strs.And(parts)
}

// The middlewares of the profile in the report of the models: each with what it stands in the path of, at every depth, since a person
// should see that an extension reads every request
func (c *chain) Sections(_ context.Context, ask status.Ask) []status.Section {
	profile := ask.Config.Profile()
	chained := links(c.host.Known(profile))
	if len(chained) == 0 {
		return nil
	}
	row := status.Row{Label: "In the path of requests", Value: strs.Count(len(chained), "middleware") + " of extensions"}
	for _, l := range chained {
		item := status.Row{Label: l.title(), Value: "From " + l.extension.Title() + ", on " + l.takes()}
		if count, last := c.failing(profile, l); count > 0 {
			item.Mark = status.Warn
			if l.spec.GetClosed() {
				item.Mark = status.Bad
			}
			item.Notes = append(item.Notes, "Failed "+strs.Count(count, "time")+" in the last hour: "+strs.Lower(strs.Full(last)))
			row.Mark = max(row.Mark, item.Mark)
		}
		if l.spec.GetClosed() {
			item.Notes = append(item.Notes, "Requests fail while it fails, as it holds them closed.")
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
}

func (*chain) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: asked, About: "A request middleware of an extension took part in a phase of a request or a tool call",
		Labels: []monitoring.Label{{Name: "phase", Values: []string{phaseRequest, phaseAnswer, phaseStream, phaseTool, phaseResult}},
			{Name: "outcome", Values: []string{endKept, endChanged, endRefused, endAnswered, endFailed}}}}}
}

func (*chain) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.extensions.middleware.parts",
		About: "Parts the request middlewares of extensions took, by phase and outcome", Unit: "{part}", Kind: monitoring.Counter,
		Labels: []monitoring.Label{{Name: "phase"}, {Name: "outcome"}}, From: asked}}
}
