package doctor

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the doctor checks of this computer, which no feature brings: the disk, the temporary folder, the trust of certificates, the file
// system the icebath folder is on, and what this operating system asks of icebath
type system struct{}

func (system) Checks(*config.Config) []Check {
	return []Check{
		{Name: "system.disk", Title: "Disk space", Area: AreaSystem, Order: 10, Run: disk},
		{Name: "system.temp", Title: "Temporary folder", Area: AreaSystem, Order: 20, Run: temp},
		{Name: "system.certificates", Title: "Certificates", Area: AreaSystem, Order: 30, Run: certificates},
		{Name: "system.filesystem", Title: "File system", Area: AreaSystem, Order: 40, Run: filesystem},
		{Name: "system.platform", Title: platformTitle, Area: AreaSystem, Order: 50, Run: platform},
	}
}

// Free space below which a volume icebath keeps files on is low, and below which it is full enough that writes fail soon
const (
	lowDisk  = 2 << 30
	fullDisk = 200 << 20
)

// Free space on the volumes of the icebath folder and of the profile's, said once for a volume both are on
func disk(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	// Volumes said already, by what they hold
	seen := map[[2]int64]bool{}
	for _, dir := range []string{cfg.Dir(), cfg.ProfileDir(cfg.Profile()), os.TempDir()} {
		free, total, ok := fsx.Disk(existing(dir))
		if !ok || seen[[2]int64{free, total}] {
			continue
		}
		seen[[2]int64{free, total}] = true
		said := strs.Size(float64(free)) + " free of " + strs.Size(float64(total))
		switch {
		case free < fullDisk:
			out = append(out, Finding{Status: Fail, Text: "The disk holding " + dir + " is nearly full", Detail: said, Key: "full:" + dir,
				Fix: "Free some space on that disk: sessions, caches and downloads stop being written once it fills."})
		case free < lowDisk:
			out = append(out, Finding{Status: Warn, Text: "The disk holding " + dir + " is low", Detail: said, Key: "low:" + dir,
				Fix: "Free some space on that disk, or let icebath delete old sessions in /autoprune."})
		}
	}
	if len(out) == 0 {
		out = append(out, Finding{Status: Good, Text: "The disks icebath writes to have room"})
	}
	return out, nil
}

// The folder itself, or the nearest folder above it that is there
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

// Whether a file can be made and taken away in the temporary folder, which programs icebath runs write to
func temp(_ context.Context, _ *config.Config) ([]Finding, error) {
	dir := os.TempDir()
	file, err := os.CreateTemp(dir, "icebath-doctor-*")
	if err != nil {
		return []Finding{{Status: Fail, Text: "Files can't be made in the temporary folder", Detail: Said(err), Key: "unwritable",
			Fix: "Make " + dir + " writable by the user icebath runs as, or point TMPDIR at a folder that is."}}, nil
	}
	name := file.Name()
	file.Close()
	if err := os.Remove(name); err != nil {
		return []Finding{{Status: Warn, Text: "Files made in the temporary folder can't be taken away", Detail: Said(err), Key: "sticky",
			Fix: "Give the user icebath runs as the right to delete its own files in " + dir + "."}}, nil
	}
	return []Finding{{Status: Good, Text: "The temporary folder takes files", Detail: dir}}, nil
}

// Variables naming files of certificates to trust, as Go, OpenSSL, Python's requests, curl and Node read them
var authorityFiles = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// Whether this system's authorities can be read and every file and folder of certificates the profile's environment names holds some, as
// every request over TLS trusts them
func certificates(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	if runtime.GOOS != "windows" {
		if _, err := x509.SystemCertPool(); err != nil {
			out = append(out, Finding{Status: Fail, Text: "The certificates of this system can't be read", Detail: Said(err), Key: "system",
				Fix: "Install the certificates of the system, such as the ca-certificates package, or point SSL_CERT_FILE at a PEM bundle."})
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
			out = append(out, Finding{Status: Fail, Text: name + " names a file that can't be read", Detail: Said(err), Key: "unread:" + name,
				Fix: "Point " + name + " at a PEM bundle of certificates, or take it out of the environment."})
		case !pemCertificates(data):
			out = append(out, Finding{Status: Fail, Text: name + " names a file that holds no certificate", Detail: path, Key: "empty:" + name,
				Fix: "Point " + name + " at a PEM bundle of certificates, or take it out of the environment."})
		}
	}
	for _, dir := range filepath.SplitList(cfg.Getenv("SSL_CERT_DIR")) {
		if dir = strings.TrimSpace(dir); dir == "" {
			continue
		}
		if _, err := os.ReadDir(dir); err != nil {
			out = append(out, Finding{Status: Fail, Text: "SSL_CERT_DIR names a folder that can't be read", Detail: Said(err), Key: "dir:" + dir,
				Fix: "Point SSL_CERT_DIR at a folder of PEM certificates, or take it out of the environment."})
		}
	}
	if len(out) == 0 {
		out = append(out, Finding{Status: Good, Text: "The certificates every request trusts can be read"})
	}
	return out, nil
}

// Whether the data holds at least one PEM certificate that parses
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

// Whether the icebath folder is on a file system where databases are safe, and, in a container, outlives the container
func filesystem(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	dir := cfg.Dir()
	if kind := Shared(existing(dir)); kind != "" {
		out = append(out, Finding{Status: Warn, Text: "The icebath folder is on a " + kind + " file system", Detail: dir, Key: "shared",
			Fix: "Keep the icebath folder on a disk of this computer, set with ICEBATH_HOME: the databases of sessions, jobs and boards can " +
				"be damaged where locks of files do not hold across computers."})
	}
	if layered(existing(dir)) {
		out = append(out, Finding{Status: Warn, Text: "The icebath folder is inside the container itself", Detail: dir, Key: "container",
			Fix: "Mount a volume at " + dir + ", or set ICEBATH_HOME to a folder on one: what is kept inside the container goes when it is " +
				"made again."})
	}
	if len(out) == 0 {
		out = append(out, Finding{Status: Good, Text: "The icebath folder is on a file system that keeps it safe"})
	}
	return out, nil
}
