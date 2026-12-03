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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Routes of the server that tell whether icebath is well, which ask no password: a container's health check and an orchestrator ask them.
// The first says whether the server serves and every service it wants up is up and ready, the second whether it serves at all
const (
	HealthPath = "/healthz"
	LivePath   = "/livez"
)

// Header of the answers of health naming the settings folder the server serves, as Folder names it
const FolderHeader = "Icebath-Folder"

// Short name of a settings folder that tells two folders apart without saying their path: the start of the digest of the folder with
// its links followed
func Folder(dir string) string {
	sum := sha256.Sum256([]byte(fsx.Resolved(filepath.Clean(dir))))
	return hex.EncodeToString(sum[:8])
}

// Something of icebath that is not well
type Problem struct {
	// What it is, by the name a person controls it by, and what a person calls it
	Name, Title string
	// Why it is not well, a sentence
	Why string
}

// Registrant that keeps something going whose standing the health of icebath counts, such as the services of the runner
type Keeper interface {
	// What it keeps going that is not well in this icebath now, none when everything is
	Unwell(ctx context.Context) []Problem
}

// Something of icebath its health tells beside whether it is well, such as a stop a person put in force on purpose, which leaves it well
type Remark struct {
	// What it is of, by a name of the code, and what a person calls it
	Name, Title string
	// What it says, a sentence
	Says string
}

// Registrant that tells something of this icebath its health answer says beside whether it is well, such as the emergency stop
type Remarker interface {
	// What it tells now, none when nothing
	Remarks(ctx context.Context) []Remark
}

// How well this icebath is
type Health struct {
	// Address it serves at and since when, empty while it does not serve
	At    string
	Since time.Time
	// What of it is not well, none when everything is
	Problems []Problem
	// What it tells beside, none when nothing
	Remarks []Remark
}

// It serves and nothing of it is unwell
func (h Health) Well() bool {
	return h.At != "" && len(h.Problems) == 0
}

// How well this icebath is now: whether it serves, and what every registrant that keeps something going says is not well
func (s *Server) Health(ctx context.Context) Health {
	at, since := s.Serving()
	health := Health{At: at, Since: since}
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

// Answers the routes of health. A stranger learns the status code and one word, nothing more: 200 and ok while it is well (or serves, for
// the second route), 503 and unwell otherwise. Whoever gives the server's password, as the services take it, reads the whole answer
func (s *Server) probe(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Ask with GET or HEAD.", http.StatusMethodNotAllowed)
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
