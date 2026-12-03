package terminal

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	sshconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type registrant struct {
	// Host whose environment of a profile the ssh client runs in
	host   *terminal.Terminal
	skills *skills.Registry
	// What the test of a connection last came to for the page of the place, by what it asked
	tests *terminal.Probes[reached]
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	host := registry.Host()
	registry.Register(registrant{host: host, skills: skillset, tests: terminal.NewProbes[reached](host)})
}

// What a test of the connection came to: whether it worked, and why not
type reached struct {
	ok     bool
	detail string
}

func (r registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:    "ssh",
		Title:   "SSH",
		About:   "Another computer that commands reach over SSH",
		Where:   "a remote host reached over SSH (likely Linux)",
		Remote:  true,
		Home:    "~/.icebath",
		Cwd:     "~",
		Remap:   remap,
		Check:   r.check,
		Doctor:  r.doctor,
		Prepare: r.prepare,
		Readies: "Tests the connection with your key, the way commands make it.",
		Streams: true,
		Create: func(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return create(ctx, spec, r.skills)
		},
	}}
}

// Machine and account commands run as, from the settings
type target struct {
	host, user string
	port       int
	// Private key file, empty for the SSH agent and default keys
	key string
	// Machine, account and port as the settings write them, every ${NAME} kept: what a person is told of the target, never the value of a
	// variable they name
	shownHost, shownUser, shownPort string
}

func targetOf(cfg *config.Config) (target, error) {
	// A port or host the settings can't take would connect to their default in its place
	if err := tools.Unusable(cfg, sshconfig.Host, sshconfig.User, sshconfig.Port, sshconfig.KeyFile); err != nil {
		return target{}, err
	}
	written := func(key string) string { return strings.TrimSpace(cast.ToString(cfg.Written(key))) }
	port, err := cast.ToIntE(cfg.Get(sshconfig.Port))
	if err != nil {
		said := fmt.Sprintf("Port on the SSH page of /sandbox is set to %q, which is not a whole number.", written(sshconfig.Port))
		if _, setting, ok := cfg.Setting(sshconfig.Port); ok {
			if unset := cfg.Unset(setting, cfg.Written(sshconfig.Port)); unset != "" {
				said += " " + unset
			}
		}
		return target{}, errors.New(said + " Change it there.")
	}
	if port < 1 || port > 65535 {
		return target{}, fmt.Errorf("Port on the SSH page of /sandbox is %s, which is not a port from 1 to 65,535. Change it there.",
			written(sshconfig.Port))
	}
	t := target{host: strings.TrimSpace(cfg.GetString(sshconfig.Host)), user: strings.TrimSpace(cfg.GetString(sshconfig.User)), port: port,
		shownHost: written(sshconfig.Host), shownUser: written(sshconfig.User), shownPort: written(sshconfig.Port)}
	t.key = cfg.GetPath(sshconfig.KeyFile)
	return t, nil
}

func (t target) login() string { return t.user + "@" + t.host }

// Account and machine as a person is told them, as the settings write them
func (t target) shown() string { return t.shownUser + "@" + t.shownHost }

// The ssh client of a profile and the environment it runs in, the profile's own, whose agent it signs in with
type client struct {
	ssh string
	env map[string]string
}

// The ssh program on the PATH of the profile's environment, or why it can't run
func (r registrant) client(cfg *config.Config) (client, error) {
	return clientOf(r.host.ChildEnv(cfg, nil))
}

// The ssh program on the PATH of the environment, or why it can't run
func clientOf(env map[string]string) (client, error) {
	ssh := packages.Lookup("ssh", env)
	if ssh == "ssh" {
		return client{}, &terminal.MissingError{Reason: "The ssh program is not installed or not on your PATH. " + installClient()}
	}
	return client{ssh: ssh, env: env}, nil
}

// How a person installs the OpenSSH client: Termux packages it as openssh
func installClient() string {
	if proc.Termux() {
		return "Install the OpenSSH client with `pkg install openssh`."
	}
	return "Install the OpenSSH client, such as with `apt install openssh-client`."
}

func (r registrant) check(cfg *config.Config) error {
	if _, err := r.client(cfg); err != nil {
		return err
	}
	return incomplete(targetOf(cfg))
}

// Why the machine the settings name can't be reached, its port wrong or its host or user not set; nil when every one is set
func incomplete(t target, err error) error {
	if err != nil {
		return err
	}
	if t.host == "" || t.user == "" {
		return errors.New("The SSH host and user are not set. Enter them on the SSH page of /sandbox, or choose another place to run commands there.")
	}
	return nil
}

// The SSH client, the host and user, and a connection made the way commands make it; and why SSH can't run as check says it
func (r registrant) doctor(cfg *config.Config, _ string, recent bool) ([]terminal.Check, error) {
	c, err := r.client(cfg)
	if err != nil {
		return []terminal.Check{{Label: "Client", State: "Not installed", Detail: "The ssh program is not on your PATH.",
			Fix: installClient()}}, err
	}
	checks := []terminal.Check{{OK: true, Label: "Client", State: "Installed"}}
	t, err := targetOf(cfg)
	verdict := incomplete(t, err)
	switch {
	case err != nil:
		return append(checks, terminal.Check{Label: "Connection", State: "Not tried", Detail: "The port is not a number from 1 to 65,535.",
			Fix: "Set Port to the port the SSH server listens on, 22 for most.", Setting: sshconfig.Port}), verdict
	case t.host == "":
		return append(checks, terminal.Check{Label: "Connection", State: "Not tried", Detail: "The computer that commands run on is not set.",
			Fix: "Set Host to the name or address of the computer, and User to your account there.", Setting: sshconfig.Host}), verdict
	case t.user == "":
		return append(checks, terminal.Check{Label: "Connection", State: "Not tried", Detail: "The account that commands sign in as is not set.",
			Fix: "Set User to your account on " + t.shownHost + ".", Setting: sshconfig.User}), verdict
	}
	if test := r.test(c, t, recent); !test.ok {
		return append(checks, terminal.Check{Label: "Connection", State: "Failed", Detail: "Could not connect to " + t.shownHost +
			" over SSH. It said: " + reason(test.detail) + ".", Fix: "Check Host, User and Key, and that " + t.shownHost + " takes your key.",
			Setting: sshconfig.Host}), verdict
	}
	checks = append(checks, terminal.Check{OK: true, Label: "Connection", State: "Connected",
		Detail: "Connected to " + t.shown() + " over SSH."})
	return append(checks, terminal.Check{OK: true, Label: "Secrets", State: "Sent", Detail: "Secret variables reach " + t.shownHost +
		" only when its SSH server accepts their names with AcceptEnv."}), verdict
}

// A test of the connection the way commands make it for the page of the place, an answer a few seconds old taken where recent allows
func (r registrant) test(c client, t target, recent bool) reached {
	return r.tests.Ask(terminal.ProbeKey(probeArgv(c, t), c.env), recent, func(ctx context.Context) reached {
		ok, detail := probe(ctx, c, t)
		return reached{ok: ok, detail: detail}
	})
}

// Tests the connection the way commands make it
func (r registrant) prepare(ctx context.Context, cfg *config.Config, _ string, say func(string)) error {
	if err := r.check(cfg); err != nil {
		return err
	}
	c, err := r.client(cfg)
	if err != nil {
		return err
	}
	t, _ := targetOf(cfg)
	say("Testing the SSH connection to " + t.shownHost + "…")
	if ok, detail := probe(ctx, c, t); !ok {
		return fmt.Errorf("Could not connect to %s over SSH: %s. Check Host, User and Key on the SSH page of /sandbox.", t.shownHost,
			reason(detail))
	}
	say("Connected to " + t.shownHost + " over SSH.")
	return nil
}

// Why a connection failed as the middle of a sentence: one line, no closing period, and words for no answer at all
func reason(detail string) string {
	detail = strings.TrimRight(strs.Line(detail), ".")
	if detail == "" {
		return "no answer came"
	}
	return detail
}

// Command that runs echo ok over a fresh batch mode connection that takes a new host's key as commands do
func probeArgv(c client, t target) []string {
	argv := []string{c.ssh, "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=5"}
	if httpx.IPv4() {
		argv = append(argv, "-o", "AddressFamily=inet")
	}
	if t.key != "" {
		argv = append(argv, "-i", t.key)
	}
	if t.port != 22 {
		argv = append(argv, "-p", strconv.Itoa(t.port))
	}
	login := t.host
	if t.user != "" {
		login = t.login()
	}
	return append(argv, login, "echo ok")
}

// Runs echo ok over a fresh batch mode connection that takes a new host's key as commands do, answering whether it worked and why not
func probe(ctx context.Context, c client, t target) (bool, string) {
	result, err := terminal.Capture(ctx, probeArgv(c, t), 15*time.Second, proc.Environ(c.env))
	if err != nil {
		return false, err.Error()
	}
	if result.Code != 0 {
		return false, strings.TrimSpace(result.Stderr)
	}
	return true, ""
}

// Remote folder for a host folder: one under the home commands get here becomes the same place under the remote home
func remap(cfg *config.Config, cwd string) string {
	text := strings.TrimSpace(cwd)
	if text == "" {
		return "~"
	}
	if strings.HasPrefix(text, "~") {
		return text
	}
	env := cfg.Environ()
	home := terminal.SubprocessHome(cfg, env)
	if home == "" || !path.IsAbs(text) || path.Clean(home) == path.Clean(terminal.RealHome(cfg, env)) {
		return text
	}
	rel, err := filepath.Rel(path.Clean(home), path.Clean(text))
	if err != nil {
		return text
	}
	switch rel = filepath.ToSlash(rel); {
	case rel == ".":
		return "~"
	case rel == ".." || strings.HasPrefix(rel, "../"):
		return text
	}
	return "~/" + rel
}
