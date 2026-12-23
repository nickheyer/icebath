package terminal

import (
	"bytes"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Descriptors a shell with a secret channel inherits: the pipe the snapshot dump writes secret exports to, the snapshot file opened for
// this command, and the pipe carrying that snapshot's secret declarations.
const (
	secretFd  = "3"
	sourceFd  = "4"
	restoreFd = "5"
)

// One dump's ceiling, so a runaway export cannot grow icebath without bound.
const maxHandoff = 16 * 1024 * 1024

// Unpublished dumps kept per snapshot besides the one it names: with overlapping commands the last to report need not be the last to
// publish, and a failed publish leaves one that never will.
const pendingKept = 8

// How long a finished command waits for its dump's secret declarations to arrive.
const handoffJoin = 2 * time.Second

// generationPrefix starts the first line of a snapshot written with a secret channel.
var generationPrefix = []byte("__icebath_sgen=")

// Names whose value is a credential by convention. A false positive costs nothing: the export still reaches the next command through
// the channel, it only stays out of the file on disk.
var secretShaped = []string{"*_TOKEN", "*_TOKENS", "TOKEN", "*AUTHTOKEN", "*_KEY", "KEY", "*APIKEY", "*PRIVATEKEY", "*_KEY_ID",
	"*_ACCESS_KEY*", "*_CLIENT_ID", "*_SECRET", "*_SECRET_*", "SECRET", "*PASSWORD", "*_PASSWD", "PASSWD", "*_PASS", "PASS", "*_PWD",
	"*_AUTH", "*_BEARER", "*_DSN", "*_CREDENTIAL*", "*_CREDS*", "*COOKIE*", "*_WEBHOOK*"}

// Names whose value may embed user:pass@ (a database URL); only these have their value checked.
var urlShaped = []string{"*URL*", "*URI*", "*_DSN*", "*PROXY*", "*DATABASE*", "*CONN*", "*_HOST*"}

// A cheap superset of both lists for compgen -X, which tests every export against every pattern; the loop then applies the exact lists
// to the few names it lets through.
var candidateShaped = []string{"*TOKEN*", "*KEY*", "*SECRET*", "*PASS*", "*PWD*", "*AUTH*", "*BEARER*", "*DSN*", "*CRED*", "*COOKIE*",
	"*WEBHOOK*", "*_CLIENT_ID", "*UR[LI]*", "*PROXY*", "*DATABASE*", "*CONN*", "*_HOST*"}

var globLetter = lazyRegexp(`\[([^]]*)\]|([A-Za-z])`)

// anyCase returns glob with every letter as a [Xx] class, so compgen -X matches a name in any case: bash 3.2's compgen ignores
// nocasematch, which case honours on every version.
func anyCase(glob string) string {
	return globLetter().ReplaceAllStringFunc(glob, func(m string) string {
		if strings.HasPrefix(m, "[") {
			var b strings.Builder
			b.WriteByte('[')
			seen := map[rune]bool{}
			for _, ch := range m[1 : len(m)-1] {
				for _, c := range []rune{[]rune(strings.ToUpper(string(ch)))[0], []rune(strings.ToLower(string(ch)))[0]} {
					if !seen[c] {
						seen[c] = true
						b.WriteRune(c)
					}
				}
			}
			return b.String() + "]"
		}
		return "[" + strings.ToUpper(m) + strings.ToLower(m) + "]"
	})
}

// handoffSnippet returns the dump-subshell lines that send each secret export to the channel and drop it, so the export -p after them
// never writes the value to disk. Each record is NAME=<declare -p NAME> followed by a NUL, so arrays and attributes survive; one empty
// record closes the set. The snapshot's first line names the dump's generation, which ties the file to its declarations. A failed write
// still drops the value and withholds the closing record, so nothing from that dump is kept: lost, never on disk.
func handoffSnippet(names []string, generation string) string {
	secret := slices.Concat(secretShaped, names)
	candidates := make([]string, 0, len(candidateShaped)+len(names))
	// Managed names are kept uppercase while the export may be lowercase or mixed case, so they are widened like the shaped globs.
	for _, glob := range slices.Concat(candidateShaped, names) {
		candidates = append(candidates, anyCase(glob))
	}
	return "builtin set +e; builtin trap '' PIPE; builtin shopt -s extglob; " +
		"__icebath_ifs=${IFS-}; IFS=$'\\n'; __icebath_bad=; " +
		"builtin printf '__icebath_sgen=%s\\n' " + generation + "; " +
		"__icebath_c=$(builtin compgen -A export -X '!@(" + strings.Join(candidates, "|") + ")'); builtin shopt -s nocasematch; " +
		"for __icebath_v in $__icebath_c; do " +
		`case "$__icebath_v" in ` + strings.Join(secret, "|") + `) ;; ` + strings.Join(urlShaped, "|") + `) ` +
		`case "${!__icebath_v-}" in *://*:*@*) ;; *) continue ;; esac ;; *) continue ;; esac; ` +
		`{ builtin printf '%s=' "$__icebath_v" && builtin declare -p "$__icebath_v" && builtin printf '\0'; } ` +
		">&" + secretFd + " 2>/dev/null || __icebath_bad=1; " +
		`builtin export -n "$__icebath_v"; builtin unset "$__icebath_v" 2>/dev/null; done; ` +
		`[ -z "$__icebath_bad" ] && builtin printf '\0' >&` + secretFd + " 2>/dev/null; " +
		"IFS=$__icebath_ifs; builtin unset __icebath_v __icebath_c __icebath_ifs __icebath_bad; "
}

// restoreLines reads the secret declarations from the restore pipe right after the snapshot is sourced and evaluates them. read with an empty delimiter
// plus eval works on bash 3.2, which sources nothing from a pipe; read returns 1 at the EOF it always reaches, hence || :.
func restoreLines() string {
	return "IFS= builtin read -r -d '' __icebath_d <&" + restoreFd + ` || :; builtin eval "${__icebath_d-}"; builtin unset __icebath_d __icebath_sgen`
}

// secretPlan describes how one script uses the secret channel.
type secretPlan struct {
	// Dump secret exports to the channel under this generation; empty disables the channel.
	generation string
	names      []string
	// Source the snapshot from the opened descriptor and restore its declarations from the pipe.
	restore bool
}

// declaration is one secret export as bash re-reads it.
type declaration struct {
	name, decl string
}

// dumps holds the declarations of one snapshot path's dumps by generation, oldest first.
type dumps struct {
	order []string
	by    map[string][]declaration
}

// secretHandoff keeps a shell's secret exports in memory between commands, by snapshot path and dump generation, so they never reach
// the snapshot file on disk and never ride a process environment, where one oversize entry would fail every later spawn.
type secretHandoff struct {
	mu    sync.Mutex
	paths map[string]*dumps
	// Every name a dump ever handed off stays a secret for the environment's lifetime, so a later export never lands on disk.
	held map[string]bool
}

// names returns every name a dump ever handed off.
func (h *secretHandoff) names() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.held))
	for name := range h.held {
		out = append(out, name)
	}
	return out
}

// forget drops every kept declaration.
func (h *secretHandoff) forget() {
	h.mu.Lock()
	h.paths, h.held = nil, nil
	h.mu.Unlock()
}

// openSource opens the snapshot the next command sources (the first that exists, in the wrapper's order) and a pipe carrying the
// declarations of the dump that file names, both for the child. Choosing both from one open file means a newer publish cannot slip
// between them. With no snapshot the child gets the null device and an empty pipe.
func (h *secretHandoff) openSource(paths []string, skip map[string]bool) (*os.File, *os.File, error) {
	var script strings.Builder
	var src *os.File
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		src = f
		generation := fileGeneration(f)
		h.mu.Lock()
		if kept := h.paths[path]; kept != nil && generation != "" {
			for _, d := range kept.by[generation] {
				if !skip[d.name] {
					script.WriteString(d.decl)
					script.WriteByte('\n')
				}
			}
		}
		h.mu.Unlock()
		break
	}
	if src == nil {
		f, err := os.Open(os.DevNull)
		if err != nil {
			return nil, nil, err
		}
		src = f
	}
	r, w, err := os.Pipe()
	if err != nil {
		src.Close()
		return nil, nil, err
	}
	data := []byte(script.String())
	feed := func() {
		defer w.Close()
		w.Write(data)
	}
	// A set that fits the pipe buffer is written at once; a larger one is fed while the child reads it.
	if len(data) <= 4096 {
		feed()
	} else {
		go feed()
	}
	return src, r, nil
}

// fileGeneration returns the generation on the open snapshot's first line, read at offset zero without moving the shared offset.
func fileGeneration(f *os.File) string {
	head := make([]byte, 64)
	n, _ := f.ReadAt(head, 0)
	head = head[:n]
	if !bytes.HasPrefix(head, generationPrefix) {
		return ""
	}
	line, _, _ := bytes.Cut(head[len(generationPrefix):], []byte("\n"))
	return string(line)
}

// pathGeneration returns the generation the snapshot file at path names, or "".
func pathGeneration(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	return fileGeneration(f)
}

// startReader opens the channel for one spawn: it returns the write end to hand the child and a channel closed once the declarations
// that arrive are kept as generation of snapshot. The reader runs while the child does, since a pipe holds only so much before the
// writer blocks.
func (h *secretHandoff) startReader(snapshot, generation string) (*os.File, <-chan struct{}, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.Close()
		var data []byte
		buf := make([]byte, 65536)
		for len(data) <= maxHandoff && !(len(data) == 1 && data[0] == 0 || bytes.HasSuffix(data, []byte{0, 0})) {
			n, err := r.Read(buf)
			data = append(data, buf[:n]...)
			if err != nil {
				if err != io.EOF {
					return
				}
				break
			}
		}
		decls, ok := parseRecords(data)
		if !ok {
			return
		}
		h.keep(snapshot, generation, decls)
	}()
	return w, done, nil
}

// keep records decls as generation of snapshot. Eviction never drops the generation the file on disk names, so failed publishes cannot
// push out the dump the next command needs.
func (h *secretHandoff) keep(snapshot, generation string, decls []declaration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.paths == nil {
		h.paths, h.held = map[string]*dumps{}, map[string]bool{}
	}
	kept := h.paths[snapshot]
	if kept == nil {
		kept = &dumps{by: map[string][]declaration{}}
		h.paths[snapshot] = kept
	}
	if _, ok := kept.by[generation]; !ok {
		kept.order = append(kept.order, generation)
	}
	kept.by[generation] = decls
	for _, d := range decls {
		h.held[d.name] = true
	}
	if len(kept.order) <= pendingKept+1 {
		return
	}
	published := pathGeneration(snapshot)
	excess := len(kept.order) - pendingKept - 1
	order := kept.order[:0]
	for _, g := range kept.order {
		if excess > 0 && g != published {
			delete(kept.by, g)
			excess--
			continue
		}
		order = append(order, g)
	}
	kept.order = order
}

// parseRecords splits NAME=<declaration> NUL records closed by one empty record. It returns false when the dump never closed them
// (killed mid-write, a failed write, or it did not run), so a cut-off record never plants a partial value.
func parseRecords(data []byte) ([]declaration, bool) {
	var body []byte
	if !bytes.HasPrefix(data, []byte{0}) {
		end := bytes.Index(data, []byte{0, 0})
		if end < 0 {
			return nil, false
		}
		body = data[:end]
	}
	var out []declaration
	if len(body) == 0 {
		return out, true
	}
	named := envName()
	for _, record := range bytes.Split(body, []byte{0}) {
		name, decl, ok := strings.Cut(string(record), "=")
		if ok && named.MatchString(name) {
			out = append(out, declaration{name: name, decl: decl})
		}
	}
	return out, true
}

// newGeneration returns a fresh dump generation id.
func newGeneration() string {
	return strs.Random(16)
}

// joinHandoff waits for a spawn's secret reader, logging when the declarations did not arrive in time.
func joinHandoff(done <-chan struct{}) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(handoffJoin):
		log.Debug().Msg("Secret exports of the last command did not arrive in time, so they are not carried to the next one")
	}
}
