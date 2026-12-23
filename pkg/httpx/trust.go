package httpx

import (
	"cmp"
	"crypto/tls"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Trust configures TLS server certificate verification for a provider.
type Trust struct {
	// CA is the PEM CA certificate file path. Shown is the unexpanded setting text used in warnings and errors.
	CA, Shown string
	// Insecure disables server certificate verification.
	Insecure bool
}

// Config builds a *tls.Config using env's Roots plus Trust.CA (with "~" expansion). If the CA file cannot be read or contains no
// certificates, it logs a warning, falls back to env's Roots, and returns an error referencing Shown.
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
		err = errors.New("no certificates found")
	}
	// Report the unexpanded setting path rather than expanded variable values.
	shown := cmp.Or(strings.TrimSpace(t.Shown), ca)
	why := strings.ReplaceAll(err.Error(), path, shown)
	log.Warn().Str("file", shown).Str("error", why).
		Msg("Failed to load provider CA certificate file, falling back to profile trusted authorities")
	return config, &said{err: err, text: "Cannot use CA certificate file " + shown + ", falling back to profile trusted authorities: " +
		strings.TrimRight(why, ".") + "."}
}

// unproxied lists environment variables controlling proxy selection, and trusted adds those controlling CA certificate selection. Both
// are built on first use.
var (
	unproxied = sync.OnceValue(func() []string { return slices.Concat(proxyNames, []string{"NO_PROXY", "no_proxy"}) })
	trusted   = sync.OnceValue(func() []string { return slices.Concat(unproxied(), authorityFiles, []string{authorityDirs}) })
)

// Untrusted returns an Env wrapper that clears proxy and CA variables so connections bypass inherited proxies and use system CAs.
// Variable names match case-insensitively on Windows.
func Untrusted(env Env) Env {
	return cleared(env, trusted())
}

// Unproxied returns an Env wrapper that clears proxy variables so connections bypass inherited proxies while keeping the CA settings
// of env. Variable names match case-insensitively on Windows.
func Unproxied(env Env) Env {
	return cleared(env, unproxied())
}

// cleared returns an Env wrapper that answers "" for each variable in names.
func cleared(env Env, names []string) Env {
	return func(name string) string {
		if slices.ContainsFunc(names, func(held string) bool {
			return held == name || runtime.GOOS == "windows" && strings.EqualFold(held, name)
		}) {
			return ""
		}
		return env(name)
	}
}
