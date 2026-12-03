package security

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Checks of this computer the host brings itself: who icebath runs as, whether SSH takes passwords, a container that keeps the data of
// icebath nowhere lasting, and whether others can change the program
func system() []Check {
	return []Check{
		{Name: "system.root", Title: "Who icebath runs as", Global: true, Run: root},
		{Name: "system.ssh", Title: "SSH sign-ins", Global: true, Run: sshd},
		{Name: "system.volume", Title: "Data in a container", Global: true, Run: volume},
		{Name: "system.program", Title: "Who can change icebath", Global: true, Run: program},
	}
}

// Whether icebath runs with every right on this computer: as root, or as an administrator whose rights Windows raised. In its own container
// image icebath becomes the account of the image as it starts, and the server's check server.root says why one stayed root
func root(context.Context, *config.Config) ([]Finding, error) {
	who, ok := superuser()
	if _, imaged, _ := install.Marker(); !ok || imaged {
		return nil, nil
	}
	finding := Finding{Severity: High, Title: "icebath runs as " + who,
		About: "The agent's commands and the tools that write files run with every right on this computer, so one prompt that tricks " +
			"the agent, or one stranger let in on a chat app, can take the whole computer over.",
		Fix: "Run icebath as an ordinary user, or have the agent's commands run in a sandbox in /sandbox."}
	if terminal.InContainer() {
		finding.Severity = Medium
		finding.About = "The agent's commands run with every right inside this container, so a prompt that tricks the agent can change " +
			"everything in it and anything of the computer the container was given."
		finding.Fix = "Run the container as an ordinary user, such as with --user, and give it no folder of the computer it does not need."
	}
	return []Finding{finding}, nil
}

// How the SSH server of this computer is set up, as its settings files say
type sshSetup struct {
	// Values of the keywords, the first one given winning as the server reads them
	values map[string]string
	// Addresses it listens at, none for every one
	listen []string
}

// Value of the keyword, the server's own default when the settings give none
func (s sshSetup) value(keyword, fallback string) string {
	if value, ok := s.values[strings.ToLower(keyword)]; ok {
		return strings.ToLower(value)
	}
	return fallback
}

// Whether the SSH server of this computer takes passwords where others reach it: settings that let passwords in, or keyboard sign-ins that
// ask for one, while the server listens on an address of a network
func sshd(ctx context.Context, _ *config.Config) ([]Finding, error) {
	path := sshdConfig()
	if !fsx.IsFile(path) {
		return nil, nil
	}
	setup := sshSetup{values: map[string]string{}}
	if err := setup.read(path, 0); err != nil {
		return nil, fmt.Errorf("The settings of the SSH server could not be read: %w", err)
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
	finding := Finding{Severity: Medium, Title: "The SSH server of this computer takes passwords",
		About: "Anyone who reaches the computer can try password after password until one works, and an SSH sign-in reaches everything " +
			"icebath keeps, its keys too.",
		Fix: "Sign in with SSH keys and set PasswordAuthentication no and KbdInteractiveAuthentication no in " + path +
			", then restart the SSH server."}
	if setup.value("PermitRootLogin", "prohibit-password") == "yes" {
		finding.Severity = High
		finding.Title = "The SSH server of this computer lets root sign in with a password"
		finding.Fix += " Set PermitRootLogin no as well."
	}
	return []Finding{finding}, nil
}

// Most files of settings an SSH server includes one inside another
const includes = 8

// Reads the settings file of the SSH server into the setup, the files it includes read where they are included, as the server reads
// them: the first value of a keyword wins, and what a Match block sets holds only for some sign-ins, so it is left out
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
					if err := s.read(match, depth+1); err != nil && !os.IsNotExist(err) {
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

// Whether the server listens on an address of a network and answers there: the addresses it is set to listen at, each tried, or this
// computer's own when it listens at every one
func (s sshSetup) reached(ctx context.Context) bool {
	port := s.value("Port", "22")
	if fields := strings.Fields(port); len(fields) > 0 {
		port = fields[0]
	}
	addresses := s.listen
	if len(addresses) == 0 {
		addresses = []string{"0.0.0.0"}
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
		if host == "0.0.0.0" || host == "::" || host == "" {
			host = "127.0.0.1"
		}
		conn, err := dial(ctx, "tcp", net.JoinHostPort(host, own))
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// Whether the folder icebath keeps its data in lasts beyond the container it runs in: a container whose data folder is in the container's
// own files loses every session, key and memory once the container is made again
func volume(_ context.Context, cfg *config.Config) ([]Finding, error) {
	if !terminal.InContainer() || mounted(cfg.Dir()) {
		return nil, nil
	}
	return []Finding{{Severity: Low, Title: "The data of icebath is lost when its container is made again",
		About: "icebath runs in a container whose own files hold " + cfg.Dir() + ", so its sessions, memory, skills and keys go with the " +
			"container, and keys set up again by hand tend to end up in places others read.",
		Fix: "Mount a folder of the computer or a volume over " + cfg.Dir() + " when you start the container."}}, nil
}

// Whether others can change the icebath program, or put another program in its place, which then runs as whoever starts icebath
func program(context.Context, *config.Config) ([]Finding, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("The program file of icebath could not be found: %w", err)
	}
	return Swappable(path, "", "the icebath program")
}
