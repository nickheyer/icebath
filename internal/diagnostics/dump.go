package diagnostics

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cast"

	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Trigger identifies what initiated a memory dump.
type Trigger string

const (
	// Triggered by /heapdump or startup dump.
	Manual Trigger = "manual"
	// Triggered when the memory monitor crosses the high threshold.
	High Trigger = "high"
	// Triggered when the memory monitor crosses the final threshold before shutdown.
	Last Trigger = "last"
)

// Filename prefix and extensions for memory dump files.
const (
	dumpPrefix    = "icebath-"
	profileSuffix = ".pprof"
	factsSuffix   = ".facts.json"
)

// Default storage cap for dumps when DumpSpace is not positive.
const spaceDefault = 2 << 30

// Dump describes a saved memory dump (facts JSON and optional heap profile).
type Dump struct {
	Facts, Profile string
	At             time.Time
	Trigger        Trigger
	// Writing process PID and total byte size of the dump files.
	PID  int
	Size int64
}

// Main returns the heap profile path if present, or the facts file path.
func (d Dump) Main() string {
	return cmp.Or(d.Profile, d.Facts)
}

// Dump writes memory facts and, when manual or DumpProfiles is enabled, a post-GC heap profile, then prunes old dumps past DumpSpace.
func (d *Diagnostics) Dump(trigger Trigger) (Dump, error) {
	d.dumping.Lock()
	defer d.dumping.Unlock()
	gathered := d.facts(trigger)
	folder := d.Folder()
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return Dump{}, fmt.Errorf("failed to create memory dump directory %s: %w", folder, err)
	}
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(gathered.Timestamp)
	base := filepath.Join(folder, fmt.Sprintf("%s%s-%d-%s", dumpPrefix, stamp, gathered.PID, trigger))
	dump := Dump{Facts: base + factsSuffix, At: gathered.at, Trigger: trigger, PID: gathered.PID}
	body, err := json.MarshalIndent(gathered, "", "  ")
	if err == nil {
		err = fsx.Write(dump.Facts, append(body, '\n'), 0o600)
	}
	if err != nil {
		return Dump{}, fmt.Errorf("failed to write memory facts to %s: %w", dump.Facts, err)
	}
	if trigger == Manual || d.config.GetBool(diagnosticsconfig.DumpProfiles) {
		if err := writeHeap(base + profileSuffix); err != nil {
			d.prune(folder)
			return dump, fmt.Errorf("wrote memory facts to %s, but failed to write heap profile: %w", dump.Facts, err)
		}
		dump.Profile = base + profileSuffix
	}
	for _, path := range []string{dump.Facts, dump.Profile} {
		if info, err := os.Stat(path); path != "" && err == nil {
			dump.Size += info.Size()
		}
	}
	d.mu.Lock()
	d.newest = dump
	d.mu.Unlock()
	d.prune(folder)
	return dump, nil
}

// Newest returns the most recent dump written by this process, or a zero Dump.
func (d *Diagnostics) Newest() Dump {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.newest
}

// writeHeap runs GC and writes a heap profile so only live objects are included.
func writeHeap(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	runtime.GC()
	return errors.Join(pprof.WriteHeapProfile(file), file.Close())
}

// Dumps returns all icebath dumps in the dump folder, sorted newest first.
func (d *Diagnostics) Dumps() []Dump {
	folder := d.Folder()
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil
	}
	byBase := map[string]*Dump{}
	var order []string
	for _, entry := range entries {
		name := entry.Name()
		base, profile := strings.CutSuffix(name, profileSuffix)
		if !profile {
			var ok bool
			if base, ok = strings.CutSuffix(name, factsSuffix); !ok {
				continue
			}
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || !strings.HasPrefix(base, dumpPrefix) {
			continue
		}
		dump, ok := byBase[base]
		if !ok {
			dump = parseDump(base)
			byBase[base] = dump
			order = append(order, base)
		}
		path := filepath.Join(folder, name)
		if profile {
			dump.Profile = path
		} else {
			dump.Facts = path
		}
		dump.Size += info.Size()
		if dump.At.IsZero() || info.ModTime().After(dump.At) {
			dump.At = info.ModTime()
		}
	}
	dumps := make([]Dump, 0, len(order))
	for _, base := range order {
		dumps = append(dumps, *byBase[base])
	}
	slices.SortFunc(dumps, func(a, b Dump) int { return b.At.Compare(a.At) })
	return dumps
}

// parseDump extracts PID and trigger from a dump filename: icebath-<time>-<pid>-<trigger>.
func parseDump(base string) *Dump {
	dump := &Dump{}
	parts := strings.Split(strings.TrimPrefix(base, dumpPrefix), "-")
	if n := len(parts); n >= 2 {
		dump.Trigger = Trigger(parts[n-1])
		dump.PID, _ = strconv.Atoi(parts[n-2])
	}
	return dump
}

// prune deletes oldest dumps until total size fits within DumpSpace, always preserving the newest dump.
func (d *Diagnostics) prune(folder string) {
	space := cast.ToInt64(d.config.Get(diagnosticsconfig.DumpSpace))
	if space <= 0 {
		space = spaceDefault
	}
	dumps := d.Dumps()
	var total int64
	for _, dump := range dumps {
		total += dump.Size
	}
	for i := len(dumps) - 1; i > 0 && total > space; i-- {
		for _, path := range []string{dumps[i].Profile, dumps[i].Facts} {
			if path != "" && filepath.Dir(path) == folder {
				os.Remove(path)
			}
		}
		total -= dumps[i].Size
	}
}

// memoryFacts stores memory statistics and leak heuristics saved alongside a heap profile.
type memoryFacts struct {
	Timestamp     string  `json:"timestamp"`
	Trigger       Trigger `json:"trigger"`
	Version       string  `json:"version"`
	Platform      string  `json:"platform"`
	GoVersion     string  `json:"goVersion"`
	PID           int     `json:"pid"`
	UptimeSeconds float64 `json:"uptimeSeconds"`
	MemoryUsage   struct {
		RSS         int64  `json:"rss"`
		Anonymous   int64  `json:"anonymous,omitempty"`
		HeapLive    int64  `json:"heapLive"`
		HeapUsed    uint64 `json:"heapUsed"`
		HeapTotal   uint64 `json:"heapTotal"`
		HeapObjects uint64 `json:"heapObjects"`
		Stacks      uint64 `json:"stacks"`
		Runtime     uint64 `json:"runtime"`
		Released    uint64 `json:"released"`
	} `json:"memoryUsage"`
	MemoryGrowthRate struct {
		BytesPerSecond float64 `json:"bytesPerSecond"`
		MBPerHour      float64 `json:"mbPerHour"`
	} `json:"memoryGrowthRate"`
	Goroutines          int   `json:"goroutines"`
	OpenFileDescriptors int64 `json:"openFileDescriptors,omitempty"`
	ResourceUsage       struct {
		MaxRSS        int64 `json:"maxRSS,omitempty"`
		UserCPUTime   int64 `json:"userCPUTime,omitempty"`
		SystemCPUTime int64 `json:"systemCPUTime,omitempty"`
	} `json:"resourceUsage"`
	SmapsRollup string `json:"smapsRollup,omitempty"`
	// Linux pressure stall percentages for memory and disk input and output at the time of the dump.
	MemoryStall *Stall `json:"memoryStall,omitempty"`
	IOStall     *Stall `json:"ioStall,omitempty"`
	Collector   struct {
		Cycles        uint32  `json:"cycles"`
		PauseTotalNs  uint64  `json:"pauseTotalNs"`
		CPUFraction   float64 `json:"cpuFraction"`
		NextCycleHeap uint64  `json:"nextCycleHeap"`
		Percent       int64   `json:"percent"`
	} `json:"collector"`
	Limits struct {
		GoMemoryLimit int64  `json:"goMemoryLimit,omitempty"`
		Memory        int64  `json:"memory,omitempty"`
		HeapBudget    int64  `json:"heapBudget"`
		BudgetSource  string `json:"budgetSource"`
		WatchWarn     int64  `json:"watchWarn"`
		WatchHigh     int64  `json:"watchHigh"`
		WatchLast     int64  `json:"watchLast"`
	} `json:"limits"`
	Analysis struct {
		PotentialLeaks []string `json:"potentialLeaks"`
		Recommendation string   `json:"recommendation"`
	} `json:"analysis"`
	// Capture timestamp.
	at time.Time
}

// facts collects runtime memory metrics and leak indicators for a dump.
func (d *Diagnostics) facts(trigger Trigger) memoryFacts {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	s, l, self, now := measured(), d.Levels(), proc.ReadSelf(), time.Now()
	f := memoryFacts{Timestamp: now.UTC().Format("2006-01-02T15:04:05.000Z"), Trigger: trigger, Version: cmp.Or(install.Running().Shown(), "dev"),
		Platform: runtime.GOOS + "/" + runtime.GOARCH, GoVersion: runtime.Version(), PID: os.Getpid(),
		UptimeSeconds: now.Sub(d.started).Seconds(), Goroutines: runtime.NumGoroutine(), SmapsRollup: smapsRollup(), at: now}
	f.MemoryStall, f.IOStall = stall("memory"), stall("io")
	u := &f.MemoryUsage
	u.RSS, u.HeapLive, u.HeapUsed, u.HeapTotal = s.resident, s.heap, stats.HeapAlloc, stats.HeapSys-stats.HeapReleased
	u.HeapObjects, u.Stacks, u.Runtime, u.Released = stats.HeapObjects, stats.StackSys, stats.Sys, stats.HeapReleased
	u.Anonymous = max(self.Anonymous, 0)
	f.OpenFileDescriptors = max(self.Files, 0)
	f.ResourceUsage.MaxRSS = max(self.Peak, 0)
	if self.User >= 0 && self.System >= 0 {
		f.ResourceUsage.UserCPUTime, f.ResourceUsage.SystemCPUTime = int64(self.User*1e6), int64(self.System*1e6)
	}
	c := &f.Collector
	c.Cycles, c.PauseTotalNs, c.CPUFraction, c.NextCycleHeap, c.Percent = stats.NumGC, stats.PauseTotalNs, stats.GCCPUFraction,
		stats.NextGC, l.Percent
	limits := &f.Limits
	limits.GoMemoryLimit, limits.Memory, limits.HeapBudget, limits.BudgetSource = l.GoLimit, l.Memory, l.Budget, l.From
	limits.WatchWarn, limits.WatchHigh, limits.WatchLast = l.Warn, l.High, l.Last
	d.mu.Lock()
	samples := slices.Clone(d.samples)
	d.mu.Unlock()
	resBPS, _, sustained := growthRates(samples, memSample{at: now, heap: s.heap, resident: s.resident})
	if resBPS != 0 {
		f.MemoryGrowthRate.BytesPerSecond = resBPS
		f.MemoryGrowthRate.MBPerHour = resBPS * 3600 / (1 << 20)
	}
	leaks := []string{}
	if f.Goroutines > 1000 {
		leaks = append(leaks, fmt.Sprintf("%d goroutines (possible goroutine leak)", f.Goroutines))
	}
	// Compare anonymous RSS against Go runtime memory excluding executable file mappings.
	if held := int64(stats.Sys - stats.HeapReleased); self.Anonymous > held && uint64(self.Anonymous-held) > stats.HeapAlloc {
		leaks = append(leaks, "More memory outside the Go runtime than in the heap (possible mmap or C allocation leak)")
	}
	if sustained {
		leaks = append(leaks, fmt.Sprintf("Memory growing at %.1f MB/hour", f.MemoryGrowthRate.MBPerHour))
	}
	if f.OpenFileDescriptors > 500 {
		leaks = append(leaks, fmt.Sprintf("%d open file descriptors (possible descriptor leak)", f.OpenFileDescriptors))
	}
	f.Analysis.PotentialLeaks = leaks
	f.Analysis.Recommendation = "No leak indicators detected. Check the heap profile to see what retains memory."
	if len(leaks) > 0 {
		f.Analysis.Recommendation = fmt.Sprintf("%d potential leak(s) listed above. Check the heap profile to see where memory is allocated.", len(leaks))
	}
	return f
}

// growthRates computes the post-warmup ordinary least-squares slope (bytes/second) for resident and heap memory and reports whether
// growth is sustained above threshold rather than a transient spike or warmup artifact.
func growthRates(samples []memSample, now memSample) (resBPS, heapBPS float64, sustained bool) {
	points := make([]memSample, 0, len(samples)+1)
	points = append(points, samples...)
	if now.resident > 0 && (len(points) == 0 || now.at.After(points[len(points)-1].at)) {
		points = append(points, now)
	}
	if len(points) < 3 || points[len(points)-1].at.Sub(points[0].at) < growthBase {
		return 0, 0, false
	}
	t0 := points[0].at
	n := float64(len(points))
	var tSum, resSum, heapSum float64
	for _, p := range points {
		tSum += p.at.Sub(t0).Seconds()
		resSum += float64(p.resident)
		heapSum += float64(p.heap)
	}
	tMean, resMean, heapMean := tSum/n, resSum/n, heapSum/n
	var den, resNum, heapNum float64
	for _, p := range points {
		dt := p.at.Sub(t0).Seconds() - tMean
		den += dt * dt
		resNum += dt * (float64(p.resident) - resMean)
		heapNum += dt * (float64(p.heap) - heapMean)
	}
	if den <= 0 {
		return 0, 0, false
	}
	resBPS = resNum / den
	heapBPS = heapNum / den
	resMBHr := resBPS * 3600 / (1 << 20)
	heapMBHr := heapBPS * 3600 / (1 << 20)
	var peak int64
	for _, p := range points[:len(points)-1] {
		if p.resident > peak {
			peak = p.resident
		}
	}
	latest := points[len(points)-1]
	sustained = resMBHr > 100 && (heapMBHr > 50 || float64(latest.resident) >= float64(peak)*0.95)
	return resBPS, heapBPS, sustained
}
