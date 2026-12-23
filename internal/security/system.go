package security

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// system returns built-in host checks: process privileges, SSH password auth, container storage persistence, and binary permissions.
func system() []Check {
	return []Check{
		{Name: "system.root", Title: "Process privileges", Global: true, Run: root},
		{Name: "system.ssh", Title: "SSH authentication", Global: true, Run: sshd},
		{Name: "system.volume", Title: "Container storage", Global: true, Run: volume},
		{Name: "system.program", Title: "Executable permissions", Global: true, Run: program},
	}
}

// root checks whether icebath runs as root or an elevated Windows administrator.
func root(context.Context, *config.Config) ([]Finding, error) {
	who, ok := superuser()
	if _, imaged, _ := install.Marker(); !ok || imaged {
		return nil, nil
	}
	finding := Finding{Severity: High, Title: "icebath runs as " + who,
		About: "Commands and file tools run with full system privileges, so a prompt injection or unauthorized chat user could " +
			"compromise the entire host.",
		Fix: "Run icebath as an unprivileged user, or choose a sandbox for commands with /sandbox.", Slash: "/sandbox"}
	if terminal.InContainer() {
		finding.Severity = Medium
		finding.About = "Commands run with elevated privileges inside this container, allowing a prompt injection to modify anything " +
			"inside it or in mounted host directories."
		finding.Fix = "Run the container as an unprivileged user, such as with --user, and mount only required host directories."
		finding.Slash = ""
	}
	return []Finding{finding}, nil
}

// sshSetup stores parsed sshd configuration values and listen addresses.
type sshSetup struct {
	// values maps lowercase directive names to their first configured value.
	values map[string]string
	// listen lists configured ListenAddress values, or empty for all interfaces.
	listen []string
}

// value returns the configured keyword value or fallback if unset.
func (s sshSetup) value(keyword, fallback string) string {
	if value, ok := s.values[strings.ToLower(keyword)]; ok {
		return strings.ToLower(value)
	}
	return fallback
}

// sshd checks whether the SSH server accepts password authentication on a reachable non-loopback address.
func sshd(ctx context.Context, _ *config.Config) ([]Finding, error) {
	path := sshdConfig()
	if !fsx.IsFile(path) {
		return nil, nil
	}
	setup := sshSetup{values: map[string]string{}}
	if err := setup.read(path, 0); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			unreadable := path
			if pathErr, ok := errors.AsType[*fs.PathError](err); ok && pathErr.Path != "" {
				unreadable = pathErr.Path
			}
			Looked(ctx, unreadable+" is restricted to its owner and could not be read by this user.")
			return nil, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("Failed to read the SSH server configuration: %w", err)
	}
	if !setup.reached(ctx) {
		return nil, nil
	}
	passwords := setup.value("PasswordAuthentication", "yes") == "yes"
	keyboard := setup.value("KbdInteractiveAuthentication", setup.value("ChallengeResponseAuthentication", "yes")) == "yes" &&
		setup.value("UsePAM", "no") == "yes"
	if !passwords && !keyboard {
		return nil, nil
	}
	finding := Finding{Severity: Medium, Title: "SSH server accepts password authentication",
		About: "Anyone who can reach this host can brute-force SSH passwords to gain access to everything icebath stores, including keys.",
		Fix: "Use SSH key authentication, set PasswordAuthentication no and KbdInteractiveAuthentication no in " + path +
			", and restart sshd."}
	if setup.value("PermitRootLogin", "prohibit-password") == "yes" {
		finding.Severity = High
		finding.Title = "SSH server allows root password login"
		finding.Fix += " Also set PermitRootLogin no."
	}
	return []Finding{finding}, nil
}

// includes bounds recursive sshd_config Include depth.
const includes = 8

// read parses sshd_config and its Include files in order, stopping before Match blocks.
func (s *sshSetup) read(path string, depth int) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		keyword, value, _ := strings.Cut(strings.Join(strings.Fields(strings.ReplaceAll(line, "=", " ")), " "), " ")
		keyword = strings.ToLower(keyword)
		switch keyword {
		case "match":
			return nil
		case "include":
			if depth >= includes {
				continue
			}
			for _, pattern := range strings.Fields(value) {
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join(filepath.Dir(sshdConfig()), pattern)
				}
				matches, _ := filepath.Glob(pattern)
				slices.Sort(matches)
				for _, match := range matches {
					if err := s.read(match, depth+1); err != nil && !errors.Is(err, fs.ErrNotExist) {
						return err
					}
				}
			}
		case "listenaddress":
			if fields := strings.Fields(value); len(fields) > 0 {
				s.listen = append(s.listen, fields[0])
			}
		default:
			if _, set := s.values[keyword]; !set {
				s.values[keyword] = strings.Trim(value, `"`)
			}
		}
	}
	return scanner.Err()
}

// reached reports whether sshd is reachable on a non-loopback address.
func (s sshSetup) reached(ctx context.Context) bool {
	port := s.value("Port", "22")
	if fields := strings.Fields(port); len(fields) > 0 {
		port = fields[0]
	}
	addresses := s.listen
	if len(addresses) == 0 {
		switch s.value("AddressFamily", "any") {
		case "inet":
			addresses = []string{"0.0.0.0"}
		case "inet6":
			addresses = []string{"::"}
		default:
			addresses = []string{"0.0.0.0", "::"}
		}
	}
	dial := httpx.Dialing(&net.Dialer{Timeout: 500 * time.Millisecond})
	for _, address := range addresses {
		host, own, err := net.SplitHostPort(address)
		if err != nil {
			host, own = strings.Trim(address, "[]"), port
		}
		if !Listening(net.JoinHostPort(host, own)) {
			continue
		}
		var targets []string
		switch host {
		case "0.0.0.0":
			targets = []string{"127.0.0.1"}
		case "::":
			targets = []string{"::1"}
		case "", "*":
			targets = []string{"127.0.0.1", "::1"}
		default:
			targets = []string{host}
		}
		for _, target := range targets {
			conn, err := dial(ctx, "tcp", net.JoinHostPort(target, own))
			if err == nil {
				conn.Close()
				return true
			}
		}
	}
	return false
}

// volume checks whether icebath's data directory inside a container is backed by persistent storage.
func volume(_ context.Context, cfg *config.Config) ([]Finding, error) {
	if !terminal.InContainer() || mounted(cfg.Dir()) {
		return nil, nil
	}
	return []Finding{{Severity: Low, Title: "icebath data is lost when the container is recreated",
		About: "icebath is running in a container where " + cfg.Dir() + " uses ephemeral container storage, so sessions, memory, skills, " +
			"and keys will be lost on recreation.",
		Fix: "Mount a host directory or volume at " + cfg.Dir() + " when starting the container."}}, nil
}

// program checks whether non-owners can modify or replace the icebath executable.
func program(context.Context, *config.Config) ([]Finding, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("Failed to locate the icebath program: %w", err)
	}
	return Swappable(path, "", "the icebath executable")
}
