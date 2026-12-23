package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironpackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/packages"
	ironterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/lotekrelay/icebath/v2/internal/server"
	egressv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// turn tracks a single proxy setup or disable operation and streams progress events.
type turn struct {
	*service
	ctx context.Context
	cfg *config.Config
	// tell emits a turn progress or completion event.
	tell func(event *egressv1.TurnEvent) error
	// sent stores the first stream send error.
	sent error
	// ended stores the final TurnDone event.
	ended *egressv1.TurnDone
}

func (s *service) Turn(ctx context.Context, request *egressv1.TurnRequest, stream egressv1connect.EgressServiceTurnServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	return s.turn(ctx, cfg, request, stream.Send).sent
}

// turn enables or disables the key proxy for EgressService.Turn, for the /egress verbs and for every write to its switch.
func (s *service) turn(ctx context.Context, cfg *config.Config, request *egressv1.TurnRequest, tell func(*egressv1.TurnEvent) error) *turn {
	t := &turn{service: s, ctx: ctx, cfg: cfg, tell: tell}
	if request.GetOn() {
		t.on(request)
	} else {
		t.off()
	}
	return t
}

// guard validates and applies direct config writes to the Enabled setting.
func (s *service) guard(cfg *config.Config, key string, value any) (bool, error) {
	// Preserve ${VAR} references while applying the expanded boolean state.
	on := cast.ToBool(cfg.Expanded(value))
	t := s.turn(context.Background(), cfg, &egressv1.TurnRequest{On: on}, func(*egressv1.TurnEvent) error { return nil })
	if t.ended != nil && !t.ended.GetOk() {
		return true, errors.New(t.ended.GetNote())
	}
	if text, ok := value.(string); ok && config.Referencing(text) {
		return true, cfg.Set(key, text)
	}
	return true, nil
}

func (t *turn) send(event *egressv1.TurnEvent) {
	if done := event.GetDone(); done != nil {
		t.ended = done
	}
	if t.sent == nil {
		t.sent = t.tell(event)
	}
}

func (t *turn) say(text string, tone egressv1.Tone) {
	t.send(&egressv1.TurnEvent{Kind: &egressv1.TurnEvent_Line{Line: &egressv1.TurnLine{Text: text, Tone: tone}}})
}

// done emits the final TurnDone event with the current proxy status.
func (t *turn) done(ok bool, note string) {
	status := t.egress.Status(t.ctx, t.cfg)
	t.send(&egressv1.TurnEvent{Kind: &egressv1.TurnEvent_Done{Done: &egressv1.TurnDone{Ok: ok, Note: note, On: t.cfg.GetBool(ironconfig.Enabled),
		Running: status.PID != 0 && status.Listening, Pid: int32(status.PID), Port: int32(status.Port)}}})
}

// off disables key hiding and stops the proxy.
func (t *turn) off() {
	was := t.cfg.GetBool(ironconfig.Enabled)
	if was {
		if err := t.cfg.Set(ironconfig.Enabled, false); err != nil {
			t.done(false, "Failed to disable Hide: "+strs.Sentence(err.Error()))
			return
		}
	}
	stopped, err := t.stop(t.ctx, t.cfg)
	switch {
	case err != nil:
		t.done(false, "Hide is Off, but failed to stop the proxy: "+strs.Sentence(err.Error()))
	case !was && !stopped:
		t.done(true, "Hide is already Off.")
	case stopped:
		t.done(true, "Hide is Off and the proxy stopped.")
	default:
		t.done(true, "Hide is Off.")
	}
}

// on enables key hiding, running setup if needed and starting the proxy unless Stopped is true.
func (t *turn) on(request *egressv1.TurnRequest) {
	if t.egress.Docker(t.cfg) == "" {
		t.done(false, "The key proxy requires Docker or Podman, which is not installed on this machine. Install Docker or Podman first, then enable it.")
		return
	}
	status := t.egress.Status(t.ctx, t.cfg)
	if request.GetAgain() || !status.Configured() || len(t.egress.Mappings(t.cfg)) == 0 {
		if !t.setup(request) {
			return
		}
	} else if !t.cfg.GetBool(ironconfig.Enabled) {
		if err := t.cfg.Set(ironconfig.Enabled, true); err != nil {
			t.done(false, "Failed to enable Hide: "+strs.Sentence(err.Error()))
			return
		}
	}
	if request.GetStopped() {
		t.done(true, "Key proxy is configured and stopped. Start it with /egress start before launching Docker sandboxes.")
		return
	}
	t.say("Start the proxy", egressv1.Tone_TONE_STEP)
	started, err := t.start(t.ctx, t.cfg)
	switch {
	case err != nil:
		t.done(false, "Hide is On, but the proxy failed to start. "+strs.Full(err.Error()))
		return
	case started.GetRefusal() != "":
		for _, note := range started.GetNotes() {
			t.say(note, egressv1.Tone_TONE_WARN)
		}
		t.done(false, "Hide is On, but the proxy failed to start. "+started.GetRefusal()+" "+started.GetHint())
		return
	}
	for _, note := range started.GetNotes() {
		t.say(note, egressv1.Tone_TONE_WARN)
	}
	t.say(fmt.Sprintf("Proxy running (PID %d, port %d).", started.GetPid(), started.GetPort()), egressv1.Tone_TONE_GOOD)
	t.done(true, fmt.Sprintf("Hide is On. Docker sandboxes reach providers through the proxy on port %d.", started.GetPort()))
}

// setup discovers provider keys, installs iron-proxy, generates a CA certificate, mints tokens, and writes proxy.yaml.
func (t *turn) setup(request *egressv1.TurnRequest) bool {
	cfg := t.cfg
	port := int(request.GetTunnelPort())
	if port != 0 && (port < 1 || port > 65533) {
		t.done(false, "Port must be between 1 and 65,533 because the proxy also listens on port+1 and port+2.")
		return false
	}
	t.say("Docker sandboxes reach providers through iron-proxy, a local proxy that puts your real API keys on outbound requests, so an "+
		"agent never sees them.", egressv1.Tone_TONE_DETAIL)
	t.say("Find your provider keys", egressv1.Tone_TONE_STEP)
	var names []string
	if request.GetFromBitwarden() {
		var refusal []string
		if names, refusal = t.bitwardenNames(); names == nil {
			t.done(false, strings.Join(refusal, " "))
			return false
		}
		t.say("Found "+strs.Count(len(names), "secret")+" in Bitwarden.", egressv1.Tone_TONE_DETAIL)
	}
	existing := t.egress.Mappings(cfg)
	minted := ironterminal.Merge(existing, ironterminal.Discover(cfg, names), request.GetRotate())
	if len(minted) == 0 {
		t.done(false, "No supported provider API keys are configured. Set one of "+strs.Or(ironterminal.ProviderKeyNames())+
			", then enable again.")
		return false
	}
	if request.GetRotate() && len(existing) > 0 {
		t.say(RotateWarning, egressv1.Tone_TONE_WARN)
		if backup, err := t.egress.Backup(cfg); err != nil {
			t.say("Failed to back up old tokens before rotation: "+strs.Sentence(err.Error()), egressv1.Tone_TONE_WARN)
		} else if backup != "" {
			t.say("Backed up old tokens to "+backup+".", egressv1.Tone_TONE_DETAIL)
		}
	}
	shown := &egressv1.Minted{Uncovered: ironterminal.Uncovered(cfg, names)}
	for _, m := range minted {
		shown.Mappings = append(shown.Mappings, mapping(m))
	}
	t.send(&egressv1.TurnEvent{Kind: &egressv1.TurnEvent_Minted{Minted: shown}})
	if note := UncoveredNote(shown.GetUncovered()); note != "" {
		t.say(note, egressv1.Tone_TONE_WARN)
	}
	t.say("Install iron-proxy", egressv1.Tone_TONE_STEP)
	binary := t.egress.Find(t.ctx, cfg, false)
	if binary == "" {
		t.say("iron-proxy is not on PATH, downloading...", egressv1.Tone_TONE_DETAIL)
		var err error
		if binary, err = t.egress.Install(t.ctx, cfg); err != nil {
			t.done(false, "Failed to install iron-proxy. "+strs.Full(err.Error())+" You can install it manually from "+
				ironpackages.Releases+".")
			return false
		}
	}
	t.say("iron-proxy installed at "+binary+". "+version(t.egress.Version(t.ctx, binary)), egressv1.Tone_TONE_GOOD)
	t.say("iron-proxy: "+ironpackages.Repository+" (Apache 2.0 license)", egressv1.Tone_TONE_DETAIL)
	t.say("Make a CA certificate", egressv1.Tone_TONE_STEP)
	certificate, key, err := t.egress.Authority(t.ctx, cfg, false)
	if err != nil {
		t.done(false, "Failed to create CA certificate. "+strs.Full(err.Error()))
		return false
	}
	t.say("CA certificate: "+certificate+".", egressv1.Tone_TONE_GOOD)
	t.say("Write proxy.yaml and save the tokens", egressv1.Tone_TONE_STEP)
	if t.egress.Status(t.ctx, cfg).PID != 0 {
		if _, err := t.stop(t.ctx, cfg); err != nil {
			t.done(false, "Failed to stop the running proxy before writing settings. "+strs.Full(err.Error()))
			return false
		}
		t.say("Stopped running proxy while writing settings.", egressv1.Tone_TONE_DETAIL)
	}
	if !t.write(request, minted, certificate, key, port) {
		return false
	}
	return true
}

// write writes proxy.yaml, tokens, and the audit log, then saves the updated settings.
func (t *turn) write(request *egressv1.TurnRequest, minted []ironterminal.Mapping, certificate, key string, port int) bool {
	cfg := t.cfg
	if port == 0 {
		port = cfg.GetInt(ironconfig.TunnelPort)
	}
	hosts := slices.Clone(ironterminal.DefaultHosts)
	for _, h := range cfg.GetStringSlice(ironconfig.ExtraHosts) {
		if !slices.Contains(ironterminal.DefaultHosts, h) {
			hosts = append(hosts, h)
		}
	}
	audit := filepath.Join(t.egress.Dir(cfg), ironterminal.AuditFile)
	if err := ironterminal.Audit(audit); err != nil {
		t.say("Failed to create audit log: "+err.Error(), egressv1.Tone_TONE_WARN)
		audit = ""
	}
	plan := ironterminal.Plan{Mappings: minted, CA: certificate, Key: key, Port: port, Hosts: hosts,
		DenyCIDRs: cfg.GetStringSlice(ironconfig.DenyCIDRs), DenySet: cfg.Stored(ironconfig.DenyCIDRs) != nil,
		Docker: t.egress.Docker(cfg), DockerEnv: t.egress.DockerEnv(cfg), Enforce: cfg.GetBool(ironconfig.Enforce)}
	written, err := t.egress.WriteConfig(cfg, t.egress.Build(t.ctx, plan))
	if err != nil {
		t.done(false, "Failed to write proxy.yaml. "+strs.Full(err.Error()))
		return false
	}
	t.say("Settings: "+written, egressv1.Tone_TONE_GOOD)
	tokens, err := t.egress.WriteMappings(cfg, plan.Mappings)
	if err != nil {
		t.done(false, "Failed to save tokens. "+strs.Full(err.Error()))
		return false
	}
	t.say("Tokens: "+tokens, egressv1.Tone_TONE_GOOD)
	if audit != "" {
		t.say("Audit log: "+audit+". iron-proxy 0.39 does not write to it yet. Requests are logged to iron-proxy.log.", egressv1.Tone_TONE_DETAIL)
	}
	if _, err := t.egress.Management(cfg, false); err != nil {
		t.done(false, "Failed to create proxy management key. "+strs.Full(err.Error()))
		return false
	}
	existing := cfg.GetString(ironconfig.Source)
	source := ironconfig.FromEnv
	switch {
	case request.GetFromBitwarden():
		source = ironconfig.FromBitwarden
	case request.GetNoBitwarden():
		if existing == ironconfig.FromBitwarden {
			t.say("Source changed from Bitwarden to Environment.", egressv1.Tone_TONE_WARN)
		}
	case existing == ironconfig.FromBitwarden:
		source = existing
		t.say("Source remains Bitwarden.", egressv1.Tone_TONE_WARN)
	}
	for key, value := range map[string]any{ironconfig.TunnelPort: port, ironconfig.Enabled: true, ironconfig.Source: source} {
		if kept(cfg, key, value) {
			continue
		}
		if err := cfg.Set(key, value); err != nil {
			t.done(false, "Failed to save key proxy settings. "+strs.Full(err.Error()))
			return false
		}
	}
	return true
}

// kept reports whether key is stored as a variable reference that already expands to value.
func kept(cfg *config.Config, key string, value any) bool {
	held, ok := cfg.Stored(key).(string)
	return ok && config.Referencing(held) && fmt.Sprint(cfg.Expanded(held)) == fmt.Sprint(value)
}

// bitwardenNames fetches secret names from Bitwarden, or returns user-facing error lines.
func (t *turn) bitwardenNames() ([]string, []string) {
	host := t.secrets.Host()
	source, ok := host.Source(t.cfg, ironterminal.Bitwarden)
	if !ok || !host.Enabled(t.cfg, ironterminal.Bitwarden) {
		return nil, []string{"Credential source is Bitwarden, but Bitwarden is turned off or not set up.",
			"Set it up with /bitwarden setup <project> and turn it on with /secrets on bitwarden, or run /egress source env."}
	}
	// Look up the variable using its expanded name, and display the written reference in messages.
	if strings.TrimSpace(host.Existing(t.cfg)[host.TokenEnv(t.cfg, source.Spec())]) == "" {
		shown := host.WrittenTokenEnv(t.cfg, source.Spec())
		return nil, []string{"Credential source is Bitwarden, but " + shown + " is not set in the environment.",
			"Export the Bitwarden access token as " + shown + ", then run setup again."}
	}
	result := host.Fetch(t.ctx, t.cfg, source, true)
	if !result.OK() {
		return nil, []string{"Failed to list Bitwarden secrets: " + strs.Sentence(result.Error),
			"Check Bitwarden with /bitwarden status and try again, or run /egress source env."}
	}
	if len(result.Secrets) == 0 {
		return nil, []string{"Bitwarden sent back an empty list of secrets.", "Check the project with /bitwarden projects, and that the access token can read it."}
	}
	names := make([]string, 0, len(result.Secrets))
	for name := range result.Secrets {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

// version formats the installed iron-proxy version string.
func version(text string) string {
	if text == "" {
		return "Version unknown."
	}
	return "Version " + strings.TrimPrefix(text, "v") + "."
}
