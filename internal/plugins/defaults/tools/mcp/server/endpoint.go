package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Path of the MCP endpoint, which answers for the server's active profile at Path and for any profile at /p/<profile>/v1/mcp.
const Path = "/v1/mcp"

// What a browser's preflight for the MCP endpoint is told it may send and read.
const (
	allowedMethods = "GET, POST, DELETE, OPTIONS"
	allowedHeaders = "Authorization, Content-Type, Accept, " + mcp.SessionHeader + ", " + mcp.VersionHeader + ", " + mcp.LastEventHeader
	exposedHeaders = mcp.SessionHeader
)

// Routes mounts the MCP endpoint on the server's listener: POST, GET and DELETE behind the profile's API key or a native-http ticket
// (keyed), and a browser's preflight, which carries no key.
func (s *service) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	endpoint := keyed(http.HandlerFunc(s.endpoint))
	for _, path := range []string{Path, "/p/{profile}" + Path} {
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
			mux.Handle(method+" "+path, endpoint)
		}
		mux.Handle(http.MethodOptions+" "+path, http.HandlerFunc(s.preflight))
	}
}

// Attended reports the endpoint's sessions with a running request or an open event stream, and when a request last reached one, so the
// server stays up while an MCP client works through the endpoint (server.Attendant).
func (s *service) Attended() (int, time.Time) {
	return s.serving.Attended()
}

// offering is what a session of the MCP endpoint, or of Serve, gets.
type offering struct {
	// The agent's tools besides the chat app tools, and whether the profile's hooks run without asking during their calls.
	agent, hooks bool
	// Whether the caller asked for hooks without asking, rather than the profile's setting, which the profile's owner already chose.
	asked bool
	// Folder on the server's computer the agent's tools work in.
	directory string
	// Holds the caller to what a ticket allows, as the RPCs do. A request the MCP endpoint let through is the profile owner's.
	guarded bool
}

// endpoint answers a request to the MCP endpoint that keyed let through, which holds the profile it is for and who made it.
func (s *service) endpoint(w http.ResponseWriter, r *http.Request) {
	cfg := server.Routed(r.Context())
	if cfg == nil {
		mcp.Refuse(w, http.StatusUnauthorized, mcp.CodeInvalidRequest, "Send the profile's API key as a bearer token.")
		return
	}
	if !cfg.GetBool(mcpconfig.ServeEnabled) {
		mcp.Refuse(w, http.StatusNotFound, mcp.CodeInvalidRequest, "Profile "+cfg.Profile()+" does not answer MCP clients. Turn it on with "+
			"/mcp serve on, or set "+mcpconfig.ServeEnabled+" to true.")
		return
	}
	if !originAllowed(w, r, cfg) {
		return
	}
	s.serving.Serve(w, r, owner(cfg.Profile(), server.KeyID(r.Context())), func() (*mcp.Server, error) {
		offer, err := s.chosen(cfg, r.URL.Query())
		if err != nil {
			return nil, err
		}
		// An MCP client reads only a refusal's words, while McpService.Serve keeps the refusal's RPC code.
		srv, err := s.session(r.Context(), cfg, offer)
		return srv, plain(err)
	})
}

// owner names who opens a session of the endpoint: the profile and the key or ticket it was opened with, so another key never reaches
// it.
func owner(profile, key string) string {
	return profile + "\x00" + key
}

// ownedBy reports, for an owner, whether it is one of profile.
func ownedBy(profile string) func(owner string) bool {
	return func(owner string) bool { return strings.HasPrefix(owner, profile+"\x00") }
}

// chosen reads what a session of the endpoint gets from the query of the request that starts it: tools and accept_hooks (1 or 0, true
// or false), each the profile's setting when absent, and directory, the profile's folder for new sessions when absent.
func (s *service) chosen(cfg *config.Config, query url.Values) (offering, error) {
	offer := offering{agent: cfg.GetBool(mcpconfig.ServeTools), hooks: cfg.GetBool(mcpconfig.ServeHooks)}
	for name, choice := range map[string]*bool{"tools": &offer.agent, "accept_hooks": &offer.hooks} {
		if given := strings.TrimSpace(query.Get(name)); given != "" {
			value, err := strconv.ParseBool(given)
			if err != nil {
				return offering{}, errors.New("The query parameter " + name + " takes 1 or 0, not " + strconv.Quote(given) + ".")
			}
			*choice = value
		}
	}
	directory, err := s.folder(cfg, query.Get("directory"))
	if err != nil {
		return offering{}, err
	}
	offer.directory = directory
	return offer, nil
}

// originAllowed reports whether a request may reach the endpoint by its Origin, as the MCP specification asks of a server so that a page
// a browser shows cannot reach it through a name that leads to this computer: a request without Origin, which no browser sent, and one
// from an origin api.cors_origins lists. It answers 403 to any other, and gives an allowed browser what it needs to read the answer.
func originAllowed(w http.ResponseWriter, r *http.Request, cfg *config.Config) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	allowed := cfg.GetStringSlice(apiconfig.CORSOrigins)
	if !slices.Contains(allowed, "*") && !slices.Contains(allowed, origin) {
		mcp.Refuse(w, http.StatusForbidden, mcp.CodeInvalidRequest, "Requests from "+origin+" may not reach this MCP endpoint. List the "+
			"origin in "+apiconfig.CORSOrigins+" to let it.")
		return false
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Add("Vary", "Origin")
	w.Header().Set("Access-Control-Expose-Headers", exposedHeaders)
	return true
}

// preflight answers a browser's preflight for the endpoint, which carries no key: the methods and headers the endpoint takes, for an
// origin the profile's api.cors_origins lists.
func (s *service) preflight(w http.ResponseWriter, r *http.Request) {
	cfg := s.config
	if name := r.PathValue("profile"); name != "" {
		found, err := s.config.Of(name)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		cfg = found
	}
	if r.Header.Get("Origin") != "" {
		if !originAllowed(w, r, cfg) {
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", allowedMethods)
		w.Header().Set("Access-Control-Allow-Headers", allowedHeaders)
		w.Header().Set("Access-Control-Max-Age", "600")
	}
	w.WriteHeader(http.StatusNoContent)
}

// session builds the MCP server of one session for cfg's profile: the chat app tools, and the agent's tools working in the offer's folder
// when it offers them. A session that runs hooks without asking approves them first. When the caller may not approve them, session
// returns the refusal with its RPC code, which McpService.Serve keeps and the MCP endpoint turns into plain words. A tool result that
// reports an error reaches the client marked as an error, from a chat app tool and from one of the agent's tools alike.
func (s *service) session(ctx context.Context, cfg *config.Config, offer offering) (*mcp.Server, error) {
	if offer.agent && offer.hooks {
		if err := s.acceptHooks(ctx, cfg, offer.guarded && offer.asked); err != nil {
			return nil, err
		}
	}
	srv := &mcp.Server{Name: serverName, Version: provider.Version(), Instructions: instructions(offer.agent)}
	srv.Tools = func(context.Context) ([]mcp.ServerTool, error) {
		offered := s.offered(cfg, offer.agent)
		out := make([]mcp.ServerTool, 0, len(offered))
		for _, tool := range offered {
			var schema map[string]any
			if err := json.Unmarshal([]byte(tool.GetSchema()), &schema); err != nil || schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			name, agent := tool.GetName(), tool.GetAgent()
			out = append(out, mcp.ServerTool{Name: name, Description: tool.GetDescription(), InputSchema: schema,
				Handler: func(ctx context.Context, arguments map[string]any) (string, error) {
					var result string
					var err error
					if agent {
						result, err = s.callTool(ctx, cfg, name, arguments, offer.directory)
					} else {
						result, err = s.bridged(ctx, cfg, name, arguments, offer.guarded)
					}
					switch {
					case err != nil:
						return "", plain(err)
					case tools.Failed(result):
						return "", errors.New(result)
					}
					return result, nil
				}})
		}
		return out, nil
	}
	// The agent's tools a profile has follow its settings, so a session that gets them hears when they change.
	if offer.agent {
		srv.Follow = cfg.Follow
	}
	return srv, nil
}

// plain returns err with the words of its RPC error alone, as an MCP client reads them, or nil.
func plain(err error) error {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return errors.New(refused.Message())
	}
	return err
}

// Serve carries an MCP session over the stream: the first message chooses the profile and what the session gets, and every message's
// JSON-RPC text goes to the session, whose answers and notices go back one per message.
func (s *service) Serve(ctx context.Context, stream mcpv1connect.McpServiceServeServerStream) error {
	first, err := stream.Receive()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	cfg, err := server.Profile(ctx, s.config, first.GetProfile())
	if err != nil {
		return err
	}
	offer := offering{agent: cfg.GetBool(mcpconfig.ServeTools), hooks: cfg.GetBool(mcpconfig.ServeHooks), guarded: true}
	if first.Tools != nil {
		offer.agent = first.GetTools()
	}
	if first.AcceptHooks != nil {
		offer.hooks, offer.asked = first.GetAcceptHooks(), first.GetAcceptHooks()
	}
	if offer.directory, err = s.folder(cfg, first.GetDirectory()); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	srv, err := s.session(ctx, cfg, offer)
	if err != nil {
		return err
	}
	pending := []byte(first.GetMessage())
	read := func() ([]byte, error) {
		if pending != nil {
			frame := pending
			pending = nil
			return frame, nil
		}
		request, err := stream.Receive()
		if err != nil {
			return nil, err
		}
		return []byte(request.GetMessage()), nil
	}
	write := func(msg *mcp.Message) error {
		data, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		return stream.Send(&mcpv1.ServeResponse{Message: string(data)})
	}
	if err := srv.Exchange(ctx, read, write); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func (s *service) Endpoint(ctx context.Context, request *mcpv1.EndpointRequest) (*mcpv1.EndpointResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.reached(ctx, cfg, ""), nil
}

// reached says how another program reaches the MCP endpoint of cfg's profile. The key goes to a caller that may see it, and is made
// when the profile has none. withheld, when not empty, is why the caller is not given the key, whatever the caller may see otherwise.
func (s *service) reached(ctx context.Context, cfg *config.Config, withheld string) *mcpv1.EndpointResponse {
	out := &mcpv1.EndpointResponse{Enabled: cfg.GetBool(mcpconfig.ServeEnabled), KeyVariable: serverconfig.APIKeyVariable,
		Tools: cfg.GetBool(mcpconfig.ServeTools), AcceptHooks: cfg.GetBool(mcpconfig.ServeHooks),
		Sessions: int32(s.serving.Count(ownedBy(cfg.Profile())))}
	path := "/p/" + url.PathEscape(cfg.Profile()) + Path
	listen := s.host.Address()
	if listen != "" {
		out.LocalUrl = local(listen) + path
	}
	if linked := remote.Link(cfg.GetString(serverconfig.PublicURL), listen, cfg.GetString(serverconfig.Address), ""); linked.Address != "" {
		out.Url = strings.TrimRight(linked.Address, "/") + path
	} else {
		out.Problem = linked.Problem
	}
	if withheld = strs.Filled(withheld, unseen(ctx)); withheld != "" {
		out.Withheld = withheld
		return out
	}
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	if key == "" && cfg.Away() == nil {
		// The first keyed request makes the key too: making it here gives the caller one to connect with at once.
		if err := cfg.SaveEnv(serverconfig.APIKeyVariable, strs.Random(32)); err != nil {
			out.Withheld = "The profile has no API key, and saving a new one in its .env file failed: " + strs.Full(err.Error())
			return out
		}
		key = cfg.Getenv(serverconfig.APIKeyVariable)
	}
	switch {
	case key == "":
		out.Withheld = "The profile runs elsewhere, so its API key is kept there."
	case len(key) < serverconfig.APIKeyLength:
		out.Withheld = "The API key in " + serverconfig.APIKeyVariable + " is shorter than " + strconv.Itoa(serverconfig.APIKeyLength) +
			" characters, so the endpoint refuses every request. Set a longer one in the profile's .env file."
	default:
		out.Key = key
	}
	return out
}

// unseen says why the caller in ctx is not given the profile's API key, empty when it is: the process of an agent never is, nor a command
// another sender wrote, as in a chat app, whose messages are kept where icebath does not decide who reads them.
func unseen(ctx context.Context) string {
	if grant, ok := server.Granted(ctx); ok && grant.Agent {
		return "A process the agent started is not given the profile's API key."
	}
	if tools.AuthorOf(ctx) != (tools.Author{}) {
		return "The API key is not sent into a chat. Send /mcp serve from your icebath client, or read " + serverconfig.APIKeyVariable +
			" in the profile's .env file."
	}
	return ""
}

// local returns the base address a program on the server's computer reaches a listener on listen (host:port) at. A listener on every
// address is reached on the loopback address.
func local(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://" + listen
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}
