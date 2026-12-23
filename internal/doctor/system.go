package doctor

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// system registers host-level checks (disk, temp folder, TLS certificates, filesystem, and OS specifics).
type system struct{}

func (system) Checks(*config.Config) []Check {
	return []Check{
		{Name: "system.disk", Title: "Disk space", Area: AreaSystem, Order: 10, Run: disk},
		{Name: "system.temp", Title: "Temporary folder", Area: AreaSystem, Order: 20, Run: temp},
		{Name: "system.certificates", Title: "Certificates", Area: AreaSystem, Order: 30, Run: certificates},
		{Name: "system.filesystem", Title: "File system", Area: AreaSystem, Order: 40, Run: filesystem},
		{Name: "system.service", Title: "Background service", Area: AreaSystem, Order: 45, Run: service},
		{Name: "system.platform", Title: platformTitle(), Area: AreaSystem, Order: 50, Run: platform},
	}
}

// Disk free-space thresholds for warnings and critical errors.
const (
	lowDisk  = 2 << 30
	fullDisk = 200 << 20
)

// disk checks available space on the volumes hosting config, profile, and temp folders.
func disk(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	seen := map[string]bool{}
	for _, dir := range []string{cfg.Dir(), cfg.ProfileDir(cfg.Profile()), os.TempDir()} {
		target := existing(dir)
		id := volumeID(target)
		if id != "" && seen[id] {
			continue
		}
		free, total, ok := fsx.Disk(target)
		if !ok {
			continue
		}
		if id == "" {
			id = fmt.Sprintf("size:%d:%d", free, total)
			if seen[id] {
				continue
			}
		}
		seen[id] = true
		said := strs.Size(float64(free)) + " free of " + strs.Size(float64(total))
		switch {
		case free < fullDisk:
			out = append(out, Finding{Status: Fail, Text: "Disk hosting " + dir + " is nearly full", Detail: said, Key: "full:" + dir,
				Fix: "Free disk space on that volume because sessions, caches, and downloads fail once full."})
		case free < lowDisk:
			out = append(out, Finding{Status: Warn, Text: "Disk hosting " + dir + " is low on space", Detail: said, Key: "low:" + dir,
				Fix: "Free disk space on that volume or enable automatic session pruning in /autoprune."})
		}
	}
	if len(out) == 0 {
		out = append(out, Finding{Status: Good, Text: "Sufficient disk space available"})
	}
	return out, nil
}

// existing returns dir or its nearest existing ancestor folder.
func existing(dir string) string {
	for dir != "" && !fsx.Exists(dir) {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return dir
}

// temp verifies that files can be created and deleted in the system temporary folder.
func temp(_ context.Context, _ *config.Config) ([]Finding, error) {
	dir := os.TempDir()
	file, err := os.CreateTemp(dir, "icebath-doctor-*")
	if err != nil {
		return []Finding{{Status: Fail, Text: "Cannot create files in temporary folder", Detail: Said(err), Key: "unwritable",
			Fix: "Make " + dir + " writable for the icebath user, or set TMPDIR to a writable folder."}}, nil
	}
	name := file.Name()
	file.Close()
	if err := os.Remove(name); err != nil {
		return []Finding{{Status: Warn, Text: "Cannot delete files in temporary folder", Detail: Said(err), Key: "sticky",
			Fix: "Ensure the icebath user can delete its files in " + dir + "."}}, nil
	}
	return []Finding{{Status: Good, Text: "Temporary folder is writable", Detail: dir}}, nil
}

// Environment variables specifying custom CA certificate bundles.
var authorityFiles = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// certificates verifies system CA roots and any configured custom CA files or folders.
func certificates(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	if runtime.GOOS != "windows" {
		if _, err := x509.SystemCertPool(); err != nil {
			out = append(out, Finding{Status: Fail, Text: "System certificates are unreadable", Detail: Said(err), Key: "system",
				Fix: "Install system CA certificates (such as the ca-certificates package), or set SSL_CERT_FILE to a PEM bundle."})
		}
	}
	for _, name := range authorityFiles {
		path := strings.TrimSpace(cfg.Getenv(name))
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		switch {
		case err != nil:
			out = append(out, Finding{Status: Fail, Text: name + " points to an unreadable file", Detail: Said(err), Key: "unread:" + name,
				Fix: "Point " + name + " to a PEM certificate bundle, or unset it."})
		case !pemCertificates(data):
			out = append(out, Finding{Status: Fail, Text: name + " points to a file with no valid certificates", Detail: path, Key: "empty:" + name,
				Fix: "Point " + name + " to a PEM certificate bundle, or unset it."})
		}
	}
	for _, dir := range filepath.SplitList(cfg.Getenv("SSL_CERT_DIR")) {
		if dir = strings.TrimSpace(dir); dir == "" {
			continue
		}
		if _, err := os.ReadDir(dir); err != nil {
			out = append(out, Finding{Status: Fail, Text: "SSL_CERT_DIR points to an unreadable folder", Detail: Said(err), Key: "dir:" + dir,
				Fix: "Point SSL_CERT_DIR to a folder of PEM certificates, or unset it."})
		}
	}
	if len(out) == 0 {
		out = append(out, Finding{Status: Good, Text: "Trusted certificates are readable"})
	}
	return out, nil
}

// pemCertificates reports whether data contains at least one valid PEM certificate.
func pemCertificates(data []byte) bool {
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return false
		}
		if block.Type == "CERTIFICATE" {
			if _, err := x509.ParseCertificate(block.Bytes); err == nil {
				return true
			}
		}
	}
}

// filesystem warns if the icebath folder resides on a shared network filesystem or inside an ephemeral container layer.
func filesystem(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	dir := cfg.Dir()
	if kind := Shared(existing(dir)); kind != "" {
		out = append(out, Finding{Status: Warn, Text: "icebath folder is on a " + kind + " filesystem", Detail: dir, Key: "shared",
			Fix: "Store the icebath folder on a local disk (via ICEBATH_HOME). Session, job, and board databases can corrupt when file " +
				"locks are unreliable across hosts."})
	}
	if layered(existing(dir)) {
		out = append(out, Finding{Status: Warn, Text: "icebath folder is inside an ephemeral container layer", Detail: dir, Key: "container",
			Fix: "Mount a persistent volume at " + dir + ", or set ICEBATH_HOME to a mounted volume so data survives container restarts."})
	}
	if len(out) == 0 {
		out = append(out, Finding{Status: Good, Text: "icebath folder is on a local persistent filesystem"})
	}
	return out, nil
}

// service warns when two service definitions start the icebath server for this settings folder, which starts it twice at sign-in or
// boot, and offers to remove the one icebath wrote that is not running this process so a single one is left.
func service(ctx context.Context, cfg *config.Config) ([]Finding, error) {
	unit, has, err := install.UnitOf(ctx, cfg.Dir())
	refusal, refused := errors.AsType[*install.Refusal](err)
	switch {
	case !has:
		return nil, nil
	case err == nil:
		return []Finding{{Status: Good, Text: "One background service starts the icebath server", Detail: unit.Said()}}, nil
	case !refused || !refusal.Conflict:
		return []Finding{{Status: Warn, Text: "The background service of this settings folder cannot be used", Key: "unusable",
			Fix: strs.Full(strings.TrimSpace(err.Error()))}}, nil
	}
	finding := Finding{Status: Warn, Text: "Two background services start the icebath server for this settings folder", Key: "twice",
		Detail: refusal.Said, Fix: "Remove one of them so the server starts once."}
	if self := install.Supervised(); unit.Owned && (unit.Kind != self.Kind || unit.Name != self.Name) {
		finding.Fix = "Remove one of them so the server starts once, or let /doctor remove " + unit.Said() + "."
		finding.Repair = func(ctx context.Context) (string, error) {
			lines, err := unit.Remove(ctx)
			if err != nil {
				return "", err
			}
			return strings.Join(lines, " "), nil
		}
	}
	return []Finding{finding}, nil
}
