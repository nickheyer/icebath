package diagnostics

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"time"

	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Bounds of an on-demand CPU profile.
const (
	// Recording time when none is asked for, and the longest allowed
	profileSpan, profileLongest = 30 * time.Second, 10 * time.Minute
	// Functions listed in a text summary
	busiestKept = 80
	// On-demand profiles kept in the profiles folder, oldest removed first
	profilesKept = 20
)

// profilesFolder is the folder under the logs folder that holds CPU profiles, where a relative profile path also lands.
const profilesFolder = "profiles"

// Busy is one function's share of the sampled CPU time.
type Busy struct {
	// Function name, and the source file and line where it starts (empty when the profile does not say)
	Name, Place string
	// CPU time in the function itself, and in the function with everything it called
	Flat, Cumulative time.Duration
}

// Profiled describes a CPU profile written to disk.
type Profiled struct {
	// The pprof profile and the text summary written beside it
	Path, Text string
	// Wall time the profile covers and CPU time it sampled
	Recorded, Sampled time.Duration
	// Busiest functions by cumulative time
	Busiest []Busy
	// Continuous is set when the continuous profile from settings was summarized instead of a new recording.
	Continuous bool
}

// ErrProfiling is returned when an on-demand CPU profile is already recording.
var ErrProfiling = errors.New("A CPU profile is already recording. Try again when it finishes.")

// ProfilePath returns the file the continuous CPU profile from settings records to, or "" when the setting is blank, and whether the
// setting named a file outside the logs folder that was moved into the profiles folder.
func (d *Diagnostics) ProfilePath() (string, bool) {
	path := strings.TrimSpace(d.config.GetString(diagnosticsconfig.CPUProfile))
	if path == "" {
		return "", false
	}
	return d.profilePath(path)
}

// profilePath keeps the configured CPU profile path inside the logs folder and reports whether it had to move it there. A relative path
// lands in the profiles folder under the logs folder, and an absolute path (a leading ~ is the home folder) is kept when it already lies
// inside the logs folder. Any other path, one in another folder or one that climbs out with .., keeps only its file name in the
// profiles folder, so a setting never points the profile writer at a file elsewhere on the computer.
func (d *Diagnostics) profilePath(path string) (string, bool) {
	root := logs.FolderIn(d.config.Dir())
	folder := filepath.Join(root, profilesFolder)
	path = fsx.ExpandHome(strings.TrimSpace(path))
	if !filepath.IsAbs(path) {
		path = filepath.Join(folder, path)
	}
	if path = filepath.Clean(path); fsx.Below(path, root) && fsx.Inside(path, root) {
		return path, false
	}
	name := filepath.Base(path)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		name = "cpu.pprof"
	}
	return filepath.Join(folder, name), true
}

// ProfileCPU records the CPU use of this process for span (profileSpan when zero, at most profileLongest) and writes a pprof profile and
// a text summary to the profiles folder. While the continuous profile from settings records, Go allows no second profile, so it
// summarizes that profile as it stands instead.
func (d *Diagnostics) ProfileCPU(ctx context.Context, span time.Duration) (Profiled, error) {
	d.mu.Lock()
	cpu := d.cpu
	d.mu.Unlock()
	if cpu != nil {
		return cpu.summary()
	}
	if !d.profiling.TryLock() {
		return Profiled{}, ErrProfiling
	}
	defer d.profiling.Unlock()
	if span <= 0 {
		span = profileSpan
	}
	span = min(span, profileLongest)
	folder := filepath.Join(logs.FolderIn(d.config.Dir()), profilesFolder)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return Profiled{}, fmt.Errorf("Failed to create the profiles folder %s: %w.", folder, err)
	}
	var data bytes.Buffer
	if err := pprof.StartCPUProfile(&data); err != nil {
		return Profiled{}, ErrProfiling
	}
	began := time.Now()
	timer := time.NewTimer(span)
	select {
	case <-timer.C:
	case <-ctx.Done():
		timer.Stop()
	}
	pprof.StopCPUProfile()
	if err := ctx.Err(); err != nil {
		return Profiled{}, errors.New("The CPU profile was canceled before it finished, so nothing was written.")
	}
	recorded := time.Since(began)
	var p profile
	if err := p.readZipped(data.Bytes()); err != nil {
		return Profiled{}, err
	}
	path := filepath.Join(folder, "cpu-"+began.Format("20060102-150405")+".pprof")
	if err := fsx.Write(path, data.Bytes(), 0o600); err != nil {
		return Profiled{}, fmt.Errorf("Failed to write the CPU profile %s: %w.", path, err)
	}
	out, err := writeSummary(&p, path, recorded)
	pruneProfiles(folder)
	return out, err
}

// readZipped decodes a pprof profile that may be gzip compressed.
func (p *profile) readZipped(data []byte) error {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		reader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return err
		}
		if data, err = io.ReadAll(reader); err != nil {
			return err
		}
	}
	if err := p.read(data); err != nil {
		return fmt.Errorf("Failed to read the CPU profile: %w.", err)
	}
	return nil
}

// writeSummary computes the busiest functions of p and writes them as text to path plus ".txt".
func writeSummary(p *profile, path string, recorded time.Duration) (Profiled, error) {
	busiest, sampled := p.busiest(busiestKept)
	out := Profiled{Path: path, Text: path + ".txt", Recorded: recorded, Sampled: sampled, Busiest: busiest}
	var text strings.Builder
	fmt.Fprintf(&text, "CPU profile of icebath (process %d): %s recorded, %s of CPU time sampled.\n", os.Getpid(),
		strs.Rounded(recorded), sampled.Round(time.Millisecond))
	fmt.Fprintf(&text, "Busiest %s by cumulative time. Open %s with go tool pprof for the full call graph.\n\n",
		strs.Count(len(busiest), "function"), filepath.Base(path))
	fmt.Fprintf(&text, "%12s %7s %12s %7s  %s\n", "flat", "flat%", "cum", "cum%", "function")
	share := func(part time.Duration) string {
		if sampled <= 0 {
			return "0.0%"
		}
		return strconv.FormatFloat(100*float64(part)/float64(sampled), 'f', 1, 64) + "%"
	}
	for _, busy := range busiest {
		fmt.Fprintf(&text, "%12s %7s %12s %7s  %s", busy.Flat.Round(time.Microsecond), share(busy.Flat),
			busy.Cumulative.Round(time.Microsecond), share(busy.Cumulative), busy.Name)
		if busy.Place != "" {
			fmt.Fprintf(&text, " (%s)", busy.Place)
		}
		text.WriteString("\n")
	}
	if err := fsx.Write(out.Text, []byte(text.String()), 0o600); err != nil {
		return out, fmt.Errorf("Wrote the CPU profile %s, but failed to write its text summary: %w.", path, err)
	}
	return out, nil
}

// busiest returns up to most functions of p ordered by cumulative CPU time, and the total CPU time sampled.
func (p *profile) busiest(most int) ([]Busy, time.Duration) {
	value := len(p.types) - 1
	for i, kind := range p.types {
		if p.word(kind.kind) == "cpu" {
			value = i
		}
	}
	if value < 0 {
		return nil, 0
	}
	unit := time.Duration(1)
	if p.word(p.types[value].unit) != "nanoseconds" && p.period > 0 {
		unit = time.Duration(p.period)
	}
	functions := make(map[uint64]function, len(p.functions))
	for _, f := range p.functions {
		functions[f.id] = f
	}
	locations := make(map[uint64]location, len(p.locations))
	for _, l := range p.locations {
		locations[l.id] = l
	}
	flat, cumulative := map[uint64]time.Duration{}, map[uint64]time.Duration{}
	var sampled time.Duration
	for _, s := range p.samples {
		if value >= len(s.values) {
			continue
		}
		spent := time.Duration(s.values[value]) * unit
		sampled += spent
		seen := map[uint64]bool{}
		for depth, id := range s.locations {
			for i, ln := range locations[id].lines {
				if depth == 0 && i == 0 {
					flat[ln.function] += spent
				}
				if !seen[ln.function] {
					seen[ln.function] = true
					cumulative[ln.function] += spent
				}
			}
		}
	}
	ids := slices.Collect(maps.Keys(cumulative))
	slices.SortFunc(ids, func(a, b uint64) int {
		return cmp.Or(cmp.Compare(cumulative[b], cumulative[a]), cmp.Compare(flat[b], flat[a]),
			strings.Compare(p.word(functions[a].name), p.word(functions[b].name)))
	})
	out := make([]Busy, 0, min(len(ids), most))
	for _, id := range ids[:min(len(ids), most)] {
		f := functions[id]
		busy := Busy{Name: cmp.Or(p.word(f.name), "unknown"), Flat: flat[id], Cumulative: cumulative[id]}
		if file := p.word(f.file); file != "" {
			busy.Place = file
			if f.starts > 0 {
				busy.Place += ":" + strconv.FormatInt(f.starts, 10)
			}
		}
		out = append(out, busy)
	}
	return out, sampled
}

// word returns the string table entry at i, or empty when i is out of range.
func (p *profile) word(i int64) string {
	if i <= 0 || int(i) >= len(p.strings) {
		return ""
	}
	return p.strings[i]
}

// pruneProfiles removes the oldest on-demand CPU profiles and their summaries beyond profilesKept.
func pruneProfiles(folder string) {
	made, _ := filepath.Glob(filepath.Join(folder, "cpu-*.pprof"))
	slices.Sort(made)
	for _, path := range made[:max(len(made)-profilesKept, 0)] {
		os.Remove(path)
		os.Remove(path + ".txt")
	}
}
