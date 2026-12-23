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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	sshconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type registrant struct {
	// Host terminal providing the profile environment.
	host   *terminal.Terminal
	skills *skills.Registry
	// Cached SSH connection probe results.
	tests *terminal.Probes[reached]
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	host := registry.Host()
	registry.Register(registrant{host: host, skills: skillset, tests: terminal.NewProbes[reached](host)})
}

// reached stores the outcome and error detail of an SSH connection probe.
type reached struct {
	ok     bool
	detail string
}

func (r registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:    "ssh",
		Title:   "SSH",
		About:   "A remote host accessed over SSH",
		Where:   "a remote host reached over SSH (likely Linux)",
		Remote:  true,
		Home:    remoteRoot,
		HomeFor: remoteHome,
		Cwd:     "~",
		Remap:   remap,
		Check:   r.check,
		Doctor:  r.doctor,
		Prepare: r.prepare,
		Readies: "Tests the SSH connection using your configured credentials.",
		Streams: true,
		Create: func(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return create(ctx, spec, r.skills)
		},
	}}
}

// target stores resolved SSH connection settings and their unexpanded display values.
type target struct {
	host, user string
	port       int
	// Private key file; empty uses the SSH agent and default keys.
	key string
	// Unexpanded setting values with ${NAME} placeholders preserved for user-facing messages.
	shownHost, shownUser, shownPort string
}

func targetOf(cfg *config.Config) (target, error) {
	// Reject unusable settings early so invalid values do not fall back to defaults.
	if err := tools.Unusable(cfg, sshconfig.Host, sshconfig.User, sshconfig.Port, sshconfig.KeyFile); err != nil {
		return target{}, err
	}
	written := func(key string) string { return strings.TrimSpace(cast.ToString(cfg.Written(key))) }
	port, err := cast.ToIntE(cfg.Get(sshconfig.Port))
	if err != nil {
		said := fmt.Sprintf("Port in the SSH settings of /sandbox is set to %q, which is not an integer.", written(sshconfig.Port))
		if _, setting, ok := cfg.Setting(sshconfig.Port); ok {
			if unset := cfg.Unset(setting, cfg.Written(sshconfig.Port)); unset != "" {
				said += " " + unset
			}
		}
		return target{}, errors.New(said + " Change it there.")
	}
	if port < 1 || port > 65535 {
		return target{}, fmt.Errorf("Port in the SSH settings of /sandbox is %s, which is not a port from 1 to 65,535. Change it there.",
			written(sshconfig.Port))
	}
	t := target{host: strings.TrimSpace(cfg.GetString(sshconfig.Host)), user: strings.TrimSpace(cfg.GetString(sshconfig.User)), port: port,
		shownHost: written(sshconfig.Host), shownUser: written(sshconfig.User), shownPort: written(sshconfig.Port)}
	t.key = cfg.GetPath(sshconfig.KeyFile)
	return t, nil
}

func (t target) login() string { return t.user + "@" + t.host }

// shown returns the unexpanded user@host display string.
func (t target) shown() string { return t.shownUser + "@" + t.shownHost }

// client pairs the ssh executable path with the profile environment.
type client struct {
	ssh string
	env map[string]string
}

// client locates the ssh executable in the profile environment.
func (r registrant) client(cfg *config.Config) (client, error) {
	return clientOf(r.host.ChildEnv(cfg, nil))
}

// clientOf locates the ssh executable in env or returns a MissingError.
func clientOf(env map[string]string) (client, error) {
	ssh := packages.Lookup("ssh", env)
	if ssh == "ssh" {
		return client{}, &terminal.MissingError{Reason: "The ssh command is not installed or not on your PATH. " + installClient()}
	}
	return client{ssh: ssh, env: env}, nil
}

// installClient returns OS-appropriate instructions for installing the OpenSSH client.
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

// incomplete returns any configuration error or missing host/user error.
func incomplete(t target, err error) error {
	if err != nil {
		return err
	}
	if t.host == "" || t.user == "" {
		return errors.New("SSH host and user are not configured. Set them in the SSH settings of /sandbox, or choose another terminal there.")
	}
	return nil
}

// doctor verifies the ssh client, host/user settings, and live SSH connectivity.
func (r registrant) doctor(cfg *config.Config, _ string, recent bool) ([]terminal.Check, error) {
	c, err := r.client(cfg)
	if err != nil {
		return []terminal.Check{{Label: "Client", State: "Not installed", Detail: "The ssh command is not on your PATH.",
			Fix: installClient()}}, err
	}
	checks := []terminal.Check{{OK: true, Label: "Client", State: "Installed"}}
	t, err := targetOf(cfg)
	verdict := incomplete(t, err)
	switch {
	case err != nil:
		return append(checks, terminal.Check{Label: "Connection", State: "Not tried", Detail: "The port is not a number from 1 to 65,535.",
			Fix: "Set Port to the SSH server port (usually 22).", Setting: sshconfig.Port}), verdict
	case t.host == "":
		return append(checks, terminal.Check{Label: "Connection", State: "Not tried", Detail: "Remote host is not configured.",
			Fix: "Set Host to the remote hostname or IP, and User to your account.", Setting: sshconfig.Host}), verdict
	case t.user == "":
		return append(checks, terminal.Check{Label: "Connection", State: "Not tried", Detail: "Remote username is not configured.",
			Fix: "Set User to your account on " + t.shownHost + ".", Setting: sshconfig.User}), verdict
	}
	if test := r.test(c, t, recent); !test.ok {
		return append(checks, terminal.Check{Label: "Connection", State: "Failed", Detail: "Could not connect to " + t.shownHost +
			" over SSH: " + reason(test.detail) + ".", Fix: "Check Host, User, and Key, and verify that " + t.shownHost + " accepts your key.",
			Setting: sshconfig.Host}), verdict
	}
	checks = append(checks, terminal.Check{OK: true, Label: "Connection", State: "Connected",
		Detail: "Connected to " + t.shown() + " over SSH."})
	return append(checks, terminal.Check{OK: true, Label: "Secrets", State: "Sent", Detail: "Secret variables reach " + t.shownHost +
		" only when its SSH server accepts their names with AcceptEnv."}), verdict
}

// test probes SSH connectivity via the probe cache, reusing recent results when allowed.
func (r registrant) test(c client, t target, recent bool) reached {
	return r.tests.Ask(terminal.ProbeKey(probeArgv(c, t), c.env), recent, func(ctx context.Context) reached {
		ok, detail := probe(ctx, c, t)
		return reached{ok: ok, detail: detail}
	})
}

// prepare verifies SSH configuration and tests live connectivity.
func (r registrant) prepare(ctx context.Context, cfg *config.Config, _ string, say func(string)) error {
	if err := r.check(cfg); err != nil {
		return err
	}
	c, err := r.client(cfg)
	if err != nil {
		return err
	}
	t, _ := targetOf(cfg)
	say("Testing the SSH connection to " + t.shownHost + "...")
	if ok, detail := probe(ctx, c, t); !ok {
		return fmt.Errorf("Could not connect to %s over SSH: %s. Check Host, User, and Key in the SSH settings of /sandbox.", t.shownHost,
			reason(detail))
	}
	say("Connected to " + t.shownHost + " over SSH.")
	return nil
}

// reason formats a connection failure detail as a single line without a trailing period.
func reason(detail string) string {
	detail = strings.TrimRight(strs.Line(detail), ".")
	if detail == "" {
		return "no response received"
	}
	return detail
}

// probeArgv constructs the ssh command arguments to run "echo ok" in batch mode.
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

// probe runs a non-interactive SSH connectivity check and returns whether it succeeded and any error detail.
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

// remap translates local paths under the subprocess home directory to equivalent paths under remote ~.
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
