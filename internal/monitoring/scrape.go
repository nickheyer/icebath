package monitoring

import (
	"bytes"
	"context"
	"crypto/subtle"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ScrapePath is the HTTP path serving Prometheus text metrics.
const ScrapePath = "/metrics"

// scrapeContent is the Content-Type header for Prometheus text exposition.
const scrapeContent = "text/plain; version=0.0.4; charset=utf-8"

// tokenLength is the minimum accepted length for /metrics bearer tokens.
const tokenLength = 16

// unnamed matches characters disallowed in Prometheus metric and label names.
var unnamed = lazyRegexp(`[^a-zA-Z0-9_:]`)

// scrapeName converts a Metric name, unit, and kind to a valid Prometheus metric name.
func scrapeName(metric Metric) string {
	name := unnamed().ReplaceAllString(metric.Name, "_")
	switch metric.Unit {
	case "s":
		if !strings.HasSuffix(name, "_seconds") {
			name += "_seconds"
		}
	case "By":
		if !strings.HasSuffix(name, "_bytes") {
			name += "_bytes"
		}
	}
	if metric.Kind == Counter {
		name += "_total"
	}
	return name
}

// scrapeNumber formats float64 values in Prometheus text format.
func scrapeNumber(n float64) string {
	switch {
	case math.IsInf(n, 1):
		return "+Inf"
	case math.IsInf(n, -1):
		return "-Inf"
	case math.IsNaN(n):
		return "NaN"
	}
	return strconv.FormatFloat(n, 'g', -1, 64)
}

// Escapers for Prometheus HELP text and quoted label values.
var (
	helpEscape  = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer(`\`, `\\`, "\n", `\n`) })
	valueEscape = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`) })
)

// scrapeLabels formats label pairs and extra key-value pairs in Prometheus syntax.
func (m *Monitoring) scrapeLabels(labels []Pair, more ...string) string {
	var parts []string
	namePattern := unnamed()
	escaper := valueEscape()
	for _, label := range labels {
		parts = append(parts, namePattern.ReplaceAllString(label.Name, "_")+`="`+escaper.Replace(m.Leaving(label))+`"`)
	}
	for i := 0; i+1 < len(more); i += 2 {
		parts = append(parts, more[i]+`="`+escaper.Replace(more[i+1])+`"`)
	}
	if len(parts) == 0 {
		return ""
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// Scrape renders resource target_info and all current metrics in Prometheus 0.0.4 text format.
func (m *Monitoring) Scrape(ctx context.Context) []byte {
	var out bytes.Buffer
	attributes, _ := m.Resource()
	info := make([]string, 0, 2*len(attributes))
	namePattern := unnamed()
	for _, attribute := range attributes {
		info = append(info, namePattern.ReplaceAllString(attribute.Key, "_"), attribute.Value)
	}
	out.WriteString("# HELP target_info Target metadata\n# TYPE target_info gauge\n")
	out.WriteString("target_info" + m.scrapeLabels(nil, info...) + " 1\n")
	helpEscaper := helpEscape()
	for _, measure := range m.Measure(ctx) {
		if len(measure.Points) == 0 {
			continue
		}
		name := scrapeName(measure.Metric)
		out.WriteString("# HELP " + name + " " + helpEscaper.Replace(measure.About) + "\n# TYPE " + name + " " + measure.Kind.String() + "\n")
		for _, sample := range measure.Points {
			if measure.Kind != Histogram {
				out.WriteString(name + m.scrapeLabels(sample.Labels) + " " + scrapeNumber(sample.Value) + "\n")
				continue
			}
			var below uint64
			for i, bound := range sample.Bounds {
				if i < len(sample.Buckets) {
					below += sample.Buckets[i]
				}
				out.WriteString(name + "_bucket" + m.scrapeLabels(sample.Labels, "le", scrapeNumber(bound)) + " " + strconv.FormatUint(below, 10) +
					"\n")
			}
			out.WriteString(name + "_bucket" + m.scrapeLabels(sample.Labels, "le", "+Inf") + " " + scrapeNumber(sample.Value) + "\n")
			out.WriteString(name + "_sum" + m.scrapeLabels(sample.Labels) + " " + scrapeNumber(sample.Sum) + "\n")
			out.WriteString(name + "_count" + m.scrapeLabels(sample.Labels) + " " + scrapeNumber(sample.Value) + "\n")
		}
	}
	return out.Bytes()
}

// Token returns ICEBATH_METRICS_TOKEN from the environment or secret store, generating and saving one if missing.
func (m *Monitoring) Token() (string, error) {
	if token := strings.TrimSpace(m.config.Getenv(monitoringconfig.TokenVariable)); token != "" {
		return token, nil
	}
	m.minting.Lock()
	defer m.minting.Unlock()
	if token := strings.TrimSpace(m.config.Getenv(monitoringconfig.TokenVariable)); token != "" {
		return token, nil
	}
	token := strs.Random(32)
	if err := m.config.SaveEnv(monitoringconfig.TokenVariable, token); err != nil {
		return "", err
	}
	return token, nil
}

// Admits authorizes a /metrics request according to scrape access settings, returning an HTTP status and message if denied.
func (m *Monitoring) Admits(r *http.Request) (bool, int, string) {
	cfg := m.config
	if !cfg.GetBool(monitoringconfig.Scrape) {
		return false, http.StatusNotFound, "Metrics endpoint is disabled. Enable Prometheus scraping in /settings monitoring."
	}
	access := cfg.GetString(monitoringconfig.Access)
	switch {
	case access == monitoringconfig.Open:
		return true, 0, ""
	case access == monitoringconfig.Local && local(r.RemoteAddr):
		return true, 0, ""
	}
	token, err := m.Token()
	if err != nil {
		return false, http.StatusServiceUnavailable, "Failed to save the /metrics token: " + err.Error() + "."
	}
	if len(token) < tokenLength {
		return false, http.StatusUnauthorized, "The /metrics token is shorter than " + strconv.Itoa(tokenLength) + " characters, so all " +
			"requests are rejected. Set a longer " + monitoringconfig.TokenVariable + " in the server profile's .env."
	}
	given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer {
		_, given, _ = r.BasicAuth()
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(given)), []byte(token)) != 1 {
		return false, http.StatusUnauthorized, "Invalid token. Send the token stored as " + monitoringconfig.TokenVariable +
			", which /monitoring token gives."
	}
	return true, 0, ""
}

// local reports whether remote is a loopback address.
func local(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	return httpx.Loopback(host)
}

// Serve handles HTTP GET and HEAD requests for /metrics.
func (m *Monitoring) Serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed; use GET or HEAD.", http.StatusMethodNotAllowed)
		return
	}
	if ok, status, why := m.Admits(r); !ok {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="icebath metrics"`)
		}
		http.Error(w, why, status)
		return
	}
	body := m.Scrape(r.Context())
	w.Header().Set("Content-Type", scrapeContent)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		w.Write(body)
	}
}
