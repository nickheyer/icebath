package monitoring

import (
	"bytes"
	"context"
	"crypto/subtle"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Route of the server the measures are served at, in the Prometheus text format
const ScrapePath = "/metrics"

// Content type of the Prometheus text format
const scrapeContent = "text/plain; version=0.0.4; charset=utf-8"

// Fewest characters of a token /metrics takes: one short enough to guess is no token
const tokenLength = 16

// Marks a name of Prometheus can't hold
var unnamed = regexp.MustCompile(`[^a-zA-Z0-9_:]`)

// The name of a measure as Prometheus names it: marks it can't hold as underscores, its unit at its end, and a total ending in _total
func scrapeName(metric Metric) string {
	name := unnamed.ReplaceAllString(metric.Name, "_")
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

// A number as the text format writes it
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

// A text of HELP and of a label value as the format escapes them
var (
	helpEscape  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
	valueEscape = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
)

// Labels as the text format writes them, each opaque value as its id, and the more given after them; empty for none
func (m *Monitoring) scrapeLabels(labels []Pair, more ...string) string {
	var parts []string
	for _, label := range labels {
		parts = append(parts, unnamed.ReplaceAllString(label.Name, "_")+`="`+valueEscape.Replace(m.Leaving(label))+`"`)
	}
	for i := 0; i+1 < len(more); i += 2 {
		parts = append(parts, more[i]+`="`+valueEscape.Replace(more[i+1])+`"`)
	}
	if len(parts) == 0 {
		return ""
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// The measures as Prometheus reads them, in its text format 0.0.4: what every request to the collector says of the process as target_info,
// then every measure with its HELP and TYPE, each opaque label as its id
func (m *Monitoring) Scrape(ctx context.Context) []byte {
	var out bytes.Buffer
	attributes, _ := m.Resource()
	info := make([]string, 0, 2*len(attributes))
	for _, attribute := range attributes {
		info = append(info, unnamed.ReplaceAllString(attribute.Key, "_"), attribute.Value)
	}
	out.WriteString("# HELP target_info What every measure of this process is of\n# TYPE target_info gauge\n")
	out.WriteString("target_info" + m.scrapeLabels(nil, info...) + " 1\n")
	for _, measure := range m.Measure(ctx) {
		if len(measure.Points) == 0 {
			continue
		}
		name := scrapeName(measure.Metric)
		out.WriteString("# HELP " + name + " " + helpEscape.Replace(measure.About) + "\n# TYPE " + name + " " + measure.Kind.String() + "\n")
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

// The token /metrics takes: ICEBATH_METRICS_TOKEN of the profile the server runs on, its environment or a secret store, made and kept in
// the .env of that profile when none is set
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

// Whether the request may read /metrics as the settings say, and when it may not the status to answer and why, a sentence: served at all,
// then open to anyone, to this computer, or to whoever gives the token as Bearer or as the password of Basic
func (m *Monitoring) Admits(r *http.Request) (bool, int, string) {
	cfg := m.config
	if !cfg.GetBool(monitoringconfig.Scrape) {
		return false, http.StatusNotFound, "The measures are not served here. Turn on Served in /settings monitoring to serve them."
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
		return false, http.StatusServiceUnavailable, "The token of /metrics could not be kept: " + err.Error() + "."
	}
	if len(token) < tokenLength {
		return false, http.StatusUnauthorized, "The token of /metrics is shorter than " + strconv.Itoa(tokenLength) + " characters, so it lets " +
			"nobody in. Set " + monitoringconfig.TokenVariable + " to a longer one in the .env of the profile the server runs on."
	}
	given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer {
		_, given, _ = r.BasicAuth()
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(given)), []byte(token)) != 1 {
		return false, http.StatusUnauthorized, "The token is wrong. It is " + monitoringconfig.TokenVariable + ", shown in /monitoring."
	}
	return true, 0, ""
}

// Whether the address a request came from is this computer
func local(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	return httpx.Loopback(host)
}

// Answers a request of /metrics: the measures in the text format to a request the settings let in, else the status and why
func (m *Monitoring) Serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Ask with GET or HEAD.", http.StatusMethodNotAllowed)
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
