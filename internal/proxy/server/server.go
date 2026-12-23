package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/proxy"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/proxy/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	proxyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/proxy/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/proxy/v1/proxyv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs runs the sign-in proxy actions, for SignInProxyService and for /signin-proxy.
type Verbs struct {
	proxy  *proxy.Proxy
	runner *runner.Runner
}

type service struct {
	config *config.Config
	verbs  *Verbs
}

// Register adds SignInProxyService to srv and returns its verbs, which /signin-proxy runs too.
func Register(srv *server.Server, cfg *config.Config, px *proxy.Proxy, rn *runner.Runner) *Verbs {
	verbs := &Verbs{proxy: px, runner: rn}
	srv.Register(&service{config: cfg, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	proxyv1connect.RegisterSignInProxyServiceHandler(services, s)
}

// Guards keeps to the user turning the proxy on and choosing its upstream, which let apps use the profile's provider sign-in through
// it. ConfigService writes to its settings are kept to the user the same way. Turning it off only takes that away.
func (s *service) Guards() map[string]string {
	return map[string]string{
		proxyv1connect.SignInProxyServiceStartProcedure:  server.CanLower,
		proxyv1connect.SignInProxyServiceChooseProcedure: server.CanLower,
	}
}

// Wide refuses a connection with a ticket that reaches one profile alone, because the proxy is a service for the whole server.
func Wide(ctx context.Context) error {
	if _, scoped := server.Scoped(ctx); scoped {
		return connect.NewError(connect.CodePermissionDenied, "The sign-in proxy is server-wide, but this connection's ticket is "+
			"scoped to a single profile. Change it from a client on this computer.")
	}
	return nil
}

func refuse(err error) error {
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Status(ctx context.Context, request *proxyv1.StatusRequest) (*proxyv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetReveal() {
		if err := server.Demand(ctx, server.CanLower, "Reading the sign-in proxy access key"); err != nil {
			return nil, err
		}
	}
	return s.verbs.Status(cfg, request.GetReveal()), nil
}

func (s *service) Start(ctx context.Context, request *proxyv1.StartRequest) (*proxyv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !request.GetConsented() && !cfg.GetBool(proxyconfig.Enabled) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Turning the sign-in proxy on needs the user to confirm "+
			"this first: "+proxyconfig.Notice)
	}
	lines, err := s.verbs.Start(cfg, request.GetUpstream())
	if err != nil {
		return nil, refuse(err)
	}
	return &proxyv1.ChangeResponse{Lines: lines, Status: s.verbs.Status(cfg, false)}, nil
}

func (s *service) Stop(ctx context.Context, request *proxyv1.StopRequest) (*proxyv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	lines, err := s.verbs.Stop(cfg)
	if err != nil {
		return nil, refuse(err)
	}
	return &proxyv1.ChangeResponse{Lines: lines, Status: s.verbs.Status(cfg, false)}, nil
}

func (s *service) Choose(ctx context.Context, request *proxyv1.ChooseRequest) (*proxyv1.ChangeResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	lines, err := s.verbs.Choose(cfg, request.GetUpstream())
	if err != nil {
		return nil, refuse(err)
	}
	return &proxyv1.ChangeResponse{Lines: lines, Status: s.verbs.Status(cfg, false)}, nil
}

// profile resolves the profile a change applies to, refusing a ticket scoped to one profile.
func (s *service) profile(ctx context.Context, name string) (*config.Config, error) {
	if err := Wide(ctx); err != nil {
		return nil, err
	}
	return server.Profile(ctx, s.config, name)
}

// Check returns the upstream name to save for name: "auto" or a registered upstream.
func (v *Verbs) Check(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == proxyconfig.Automatic {
		return name, nil
	}
	if _, ok := v.proxy.Upstream(name); ok {
		return name, nil
	}
	var names []string
	for _, upstream := range v.proxy.Upstreams() {
		names = append(names, upstream.Name)
	}
	if len(names) == 0 {
		return "", errors.New("No provider offers a sign-in the sign-in proxy can use.")
	}
	return "", fmt.Errorf("No upstream is called %q. Choose %s.", name, strs.Or(append([]string{proxyconfig.Automatic}, names...)))
}

// Choose saves the upstream forwarded requests carry and says what it chose.
func (v *Verbs) Choose(cfg *config.Config, name string) ([]string, error) {
	name, err := v.Check(name)
	if err != nil {
		return nil, err
	}
	if err := cfg.Set(proxyconfig.Upstream, name); err != nil {
		return nil, err
	}
	standing := v.proxy.Standing(cfg)
	said := "The sign-in proxy forwards with " + standing.Upstream.Title + "."
	if !standing.On {
		said += " Turn it on with /" + proxyconfig.Name + " start."
	}
	return []string{said + v.unready(cfg, standing.Upstream)}, nil
}

// Start turns the proxy on, choosing the upstream called name first when name is not empty, brings its service back when it was stopped,
// and says where apps reach it, with the access key a non-loopback address requires.
func (v *Verbs) Start(cfg *config.Config, name string) ([]string, error) {
	if name != "" {
		chosen, err := v.Check(name)
		if err != nil {
			return nil, err
		}
		if err := cfg.Set(proxyconfig.Upstream, chosen); err != nil {
			return nil, err
		}
	}
	if err := cfg.Set(proxyconfig.Enabled, true); err != nil {
		return nil, err
	}
	if v.runner != nil {
		for _, standing := range v.runner.Services() {
			if standing.Name == proxyconfig.Name && (standing.Held || standing.Gone != "") {
				if _, err := v.runner.Control(proxyconfig.Name, runner.VerbUp, 0); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	standing := v.proxy.Standing(cfg)
	if standing.Upstream.Name == "" {
		return nil, errors.New(strs.Full(standing.Problem))
	}
	authHint := "Point apps there with any key."
	if !standing.Local {
		if standing.Key != "" {
			authHint = "Send access key " + standing.Key + " as Authorization: Bearer <key> or X-Api-Key: <key>."
		} else {
			authHint = "An access key will be generated in " + proxyconfig.KeyVariable + " when the proxy opens. Run /" +
				proxyconfig.Name + " status to view it."
		}
	}
	return []string{"The sign-in proxy will listen at " + BaseURL(standing.Address) + " within a few seconds and forward with " +
		standing.Upstream.Title + ". " + authHint + v.unready(cfg, standing.Upstream), proxyconfig.Notice}, nil
}

// Stop turns the proxy off.
func (v *Verbs) Stop(cfg *config.Config) ([]string, error) {
	if err := cfg.Set(proxyconfig.Enabled, false); err != nil {
		return nil, err
	}
	return []string{"The sign-in proxy will stop within a few seconds."}, nil
}

// BaseURL is the base URL an app is configured with for a proxy listening at address.
func BaseURL(address string) string {
	return "http://" + address + "/v1"
}

// remedy tells the user how to make offer ready, or "" when it is.
func remedy(offer proxy.Offer) string {
	if offer.Ready {
		return ""
	}
	return "Sign in to " + offer.Label + " in /providers."
}

// unready returns a leading-space prompt to sign in when upstream is not ready, or "".
func (v *Verbs) unready(cfg *config.Config, upstream proxy.Upstream) string {
	for _, offer := range v.proxy.Offers(cfg) {
		if offer.Name == upstream.Name && !offer.Ready {
			return " Sign in to " + offer.Label + " in /providers first."
		}
	}
	return ""
}

// upstreamOf converts an upstream to its message, or nil when upstream is empty.
func upstreamOf(upstream proxy.Upstream) *proxyv1.Upstream {
	if upstream.Name == "" {
		return nil
	}
	return &proxyv1.Upstream{Name: upstream.Name, Title: upstream.Title, About: upstream.About, Provider: upstream.Provider,
		Paths: upstream.Paths}
}

// Status reports the profile's proxy, with the access key itself when reveal is true.
func (v *Verbs) Status(cfg *config.Config, reveal bool) *proxyv1.StatusResponse {
	standing := v.proxy.Standing(cfg)
	response := &proxyv1.StatusResponse{Enabled: standing.On, Listening: standing.Listening, Here: standing.Here, Local: standing.Local,
		Address: standing.Address, BaseUrl: BaseURL(standing.Address), Upstream: upstreamOf(standing.Upstream), Problem: standing.Problem,
		KeyVariable: proxyconfig.KeyVariable, Keyed: !standing.Local && standing.Key != "", Notice: proxyconfig.Notice,
		Lines: v.Lines(cfg, reveal)}
	if reveal {
		response.Key = standing.Key
	}
	for _, offer := range v.proxy.Offers(cfg) {
		out := &proxyv1.Offer{Upstream: upstreamOf(offer.Upstream), Ready: offer.Ready, Label: offer.Label, Remedy: remedy(offer)}
		if !offer.Expires.IsZero() {
			out.Expires = timestamppb.New(offer.Expires)
		}
		response.Offers = append(response.Offers, out)
	}
	return response
}

// Lines words the profile's proxy and every upstream it can forward to, with the access key itself when reveal is true.
func (v *Verbs) Lines(cfg *config.Config, reveal bool) []string {
	standing := v.proxy.Standing(cfg)
	var lines []string
	switch {
	case !standing.On:
		lines = append(lines, "The sign-in proxy is off. Start it with /"+proxyconfig.Name+" start.")
	case standing.Listening:
		lines = append(lines, "The sign-in proxy listens at "+BaseURL(standing.Address)+" and forwards with "+standing.Upstream.Title+".")
		if !standing.Local {
			switch {
			case standing.Key != "" && reveal:
				lines = append(lines, "Access key ("+proxyconfig.KeyVariable+"): "+standing.Key,
					"Send it as Authorization: Bearer <key> or X-Api-Key: <key>.")
			case standing.Key != "":
				lines = append(lines, "Protected by access key "+proxyconfig.KeyVariable+" (run /"+proxyconfig.Name+
					" status from a client on this computer to view it).")
			default:
				lines = append(lines, "Non-loopback requests require an access key ("+proxyconfig.KeyVariable+"), generated when the proxy opens.")
			}
		}
		if standing.Problem != "" {
			lines = append(lines, strs.Full(standing.Problem))
		}
	default:
		lines = append(lines, "The sign-in proxy is on but not listening. "+strs.Full(standing.Problem))
	}
	offers := v.proxy.Offers(cfg)
	if len(offers) == 0 {
		lines = append(lines, "No provider offers a sign-in the proxy can use.")
	}
	for _, offer := range offers {
		line := "- " + offer.Name + ": " + offer.Title
		switch {
		case !offer.Ready:
			line += ", needs a sign-in to " + offer.Label + " in /providers"
		case !offer.Expires.IsZero():
			line += ", ready, current token valid until " + offer.Expires.Local().Format(time.DateTime)
		default:
			line += ", ready"
		}
		if standing.On && offer.Name == standing.Upstream.Name {
			line += " (in use)"
		}
		lines = append(lines, line)
	}
	return append(lines, proxyconfig.Notice)
}
