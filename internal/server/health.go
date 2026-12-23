package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// HealthPath and LivePath are unauthenticated readiness and liveness probe endpoints.
const (
	HealthPath = "/healthz"
	LivePath   = "/livez"
)

// FolderHeader identifies the server's configuration directory hash in health responses.
const FolderHeader = "Icebath-Folder"

// Folder returns a short SHA-256 prefix of the resolved configuration directory path.
func Folder(dir string) string {
	sum := sha256.Sum256([]byte(fsx.Resolved(filepath.Clean(dir))))
	return hex.EncodeToString(sum[:8])
}

// Problem describes an unhealthy subsystem reported by a Keeper.
type Problem struct {
	// Subsystem identifier and display title.
	Name, Title string
	// Sentence explaining the failure.
	Why string
}

// Keeper is implemented by registrants reporting subsystem health for /healthz readiness.
type Keeper interface {
	// Unwell returns current problems for the subsystem, or nil when healthy.
	Unwell(ctx context.Context) []Problem
}

// Remark describes a non-failing operational note reported in health responses, such as an intentional stop.
type Remark struct {
	// Subsystem identifier and display title.
	Name, Title string
	// Explanatory sentence for the remark.
	Says string
}

// Remarker is implemented by registrants that surface operational remarks in health responses.
type Remarker interface {
	// Remarks returns active operational remarks, or nil if none.
	Remarks(ctx context.Context) []Remark
}

// Health summarizes server readiness, start time, active problems, and remarks.
type Health struct {
	// Listening address and start time, or zero values when not serving.
	At    string
	Since time.Time
	// Inside is set for a server a program runs in its own process that listens on no address: it serves that program's own clients.
	Inside bool
	// Active subsystem problems, if any.
	Problems []Problem
	// Active operational remarks, if any.
	Remarks []Remark
}

// Well reports whether the server is listening, or serves the clients of the program it runs in, with no active problems.
func (h Health) Well() bool {
	return (h.At != "" || h.Inside) && len(h.Problems) == 0
}

// Health collects current serving status, problems, and remarks from all registrants.
func (s *Server) Health(ctx context.Context) Health {
	at, since := s.Serving()
	health := Health{At: at, Since: since, Inside: at == "" && s.Embedded()}
	for _, registrant := range s.registrants {
		if keeper, ok := registrant.(Keeper); ok {
			health.Problems = append(health.Problems, keeper.Unwell(ctx)...)
		}
		if remarker, ok := registrant.(Remarker); ok {
			health.Remarks = append(health.Remarks, remarker.Remarks(ctx)...)
		}
	}
	return health
}

// probe handles /healthz and /livez requests.
// Unauthenticated callers receive only status code and plain text ("ok" or "unwell"). Authenticated callers receive full JSON details.
func (s *Server) probe(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed. Use GET or HEAD.", http.StatusMethodNotAllowed)
		return
	}
	health := s.Health(r.Context())
	well := health.Well()
	if r.URL.Path == LivePath {
		well = health.At != ""
	}
	status, word := http.StatusOK, "ok"
	if !well {
		status, word = http.StatusServiceUnavailable, "unwell"
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(FolderHeader, Folder(s.config.Dir()))
	if _, password, ok := r.BasicAuth(); ok && subtle.ConstantTimeCompare([]byte(password), []byte(token)) == 1 {
		problems := make([]map[string]string, 0, len(health.Problems))
		for _, problem := range health.Problems {
			problems = append(problems, map[string]string{"name": problem.Name, "title": problem.Title, "why": problem.Why})
		}
		remarks := make([]map[string]string, 0, len(health.Remarks))
		for _, remark := range health.Remarks {
			remarks = append(remarks, map[string]string{"name": remark.Name, "title": remark.Title, "says": remark.Says})
		}
		answer := map[string]any{"status": word, "well": health.Well(), "serving": health.At != "", "address": health.At,
			"problems": problems, "remarks": remarks}
		if !health.Since.IsZero() {
			answer["since"] = health.Since.UTC().Format(time.RFC3339)
		}
		body, _ := json.Marshal(answer)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			w.Write(body)
		}
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		io.WriteString(w, word+"\n")
	}
}
