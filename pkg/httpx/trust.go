package httpx

import (
	"cmp"
	"crypto/tls"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Trust is how a connection to a provider checks the provider's server, as the provider's settings say
type Trust struct {
	// CA is the PEM file of the authorities the provider adds to those the environment trusts, read from its setting, and Shown is the
	// setting as written, which a warning names the file by, so no warning shows the value of a variable the setting names
	CA, Shown string
	// Insecure leaves the server's certificate unchecked
	Insecure bool
}

// Config returns the TLS settings of a connection to the provider: the server checked against the authorities the environment trusts
// (Roots) with those of the CA file added, or not checked at all while Insecure, which reads no file. A ~ at the start of the file's path
// stands for the HOME of the environment. A CA file that can't be read or holds no certificate is left out with a warning in the log, and
// the server is then checked against the authorities the environment trusts alone: the settings returned serve either way, and the error
// says why the file was left out, naming it as Shown writes it, for a caller that tells a person
func (t Trust) Config(env Env) (*tls.Config, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: t.Insecure, RootCAs: Roots(env)}
	ca := strings.TrimSpace(t.CA)
	if t.Insecure || ca == "" {
		return config, nil
	}
	path := fsx.ExpandFrom(ca, env)
	raw, err := os.ReadFile(path)
	if err == nil {
		pool := Pool(env)
		if pool.AppendCertsFromPEM(raw) {
			config.RootCAs = pool
			return config, nil
		}
		err = errors.New("it has no certificates")
	}
	// The file is named by the setting text, never by the value of a variable in that text
	shown := cmp.Or(strings.TrimSpace(t.Shown), ca)
	why := strings.ReplaceAll(err.Error(), path, shown)
	log.Warn().Str("file", shown).Str("error", why).
		Msg("A provider's CA certificate file could not be used, so its server is checked against the authorities the profile trusts")
	return config, &said{err: err, text: "The CA certificate file " + shown + " can't be used, so the server is checked against the " +
		"authorities the profile trusts alone: " + strings.TrimRight(why, ".") + "."}
}

// trusted lists the variables a client reads its proxy and its certificate authorities from: the proxy variables, NO_PROXY in either case,
// and the variables of certificate files and folders
var trusted = slices.Concat(proxyNames, []string{"NO_PROXY", "no_proxy"}, authorityFiles, []string{authorityDirs})

// Untrusted returns env's value for every name but those a client reads its proxy and its certificate authorities from, for which it
// answers nothing: what a connection that must not use the inherited proxy is built from, which goes direct and checks its server against
// the system's authorities. A name is compared as the system compares it, in any case on Windows
func Untrusted(env Env) Env {
	return func(name string) string {
		if slices.ContainsFunc(trusted, func(held string) bool {
			return held == name || runtime.GOOS == "windows" && strings.EqualFold(held, name)
		}) {
			return ""
		}
		return env(name)
	}
}
