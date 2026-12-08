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

	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// What wrote a dump
type Trigger string

const (
	// A user asked for it with /heapdump, or Dump at start did
	Manual Trigger = "manual"
	// The memory watch at its high level
	High Trigger = "high"
	// The memory watch at its last level, before the process ended
	Last Trigger = "last"
)

// Start and endings of the files of a dump: the heap profile and the memory facts written beside it
const (
	dumpPrefix    = "icebath-"
	profileSuffix = ".pprof"
	factsSuffix   = ".facts.json"
)

// Space the dumps may take where Dump space holds no positive number
const spaceDefault = 2 << 30

// One memory dump: the memory facts and the heap profile beside them, either missing where it was not written
type Dump struct {
	Facts, Profile string
	At             time.Time
	Trigger        Trigger
	// Process that wrote it, and the bytes its files take
	PID  int
	Size int64
}

// File a user opens first of the dump: its heap profile, otherwise its facts
func (d Dump) Main() string {
	return cmp.Or(d.Profile, d.Facts)
}

// Writes a dump of this process: the memory facts first, which explain a dump where the profile of a very large heap could not be written,
// then the heap profile after a collection, so it shows what is live. An automatic dump writes the profile only while Heap profiles is on,
// as profiles written at every level can fill a disk. The oldest dumps past Dump space go after it
func (d *Diagnostics) Dump(trigger Trigger) (Dump, error) {
	gathered := d.facts(trigger)
	folder := d.Folder()
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return Dump{}, fmt.Errorf("The memory dump folder, %s, could not be created: %w", folder, err)
	}
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(gathered.Timestamp)
	base := filepath.Join(folder, fmt.Sprintf("%s%s-%d-%s", dumpPrefix, stamp, gathered.PID, trigger))
	dump := Dump{Facts: base + factsSuffix, At: gathered.at, Trigger: trigger, PID: gathered.PID}
	body, err := json.MarshalIndent(gathered, "", "  ")
	if err == nil {
		err = fsx.Write(dump.Facts, append(body, '\n'), 0o600)
	}
	if err != nil {
		return Dump{}, fmt.Errorf("The memory facts could not be written to %s: %w", dump.Facts, err)
	}
	if trigger == Manual || d.config.GetBool(diagnosticsconfig.DumpProfiles) {
		if err := writeHeap(base + profileSuffix); err != nil {
			d.prune(folder)
			return dump, fmt.Errorf("The memory facts are in %s, but the heap profile could not be written: %w", dump.Facts, err)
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

// The newest dump this process wrote, the zero Dump for none
func (d *Diagnostics) Newest() Dump {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.newest
}

// Writes the heap profile of the process after a collection, so it shows what is live rather than what waits to be swept
func writeHeap(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	runtime.GC()
	return errors.Join(pprof.WriteHeapProfile(file), file.Close())
}

// The dumps in the folder, every process's, newest first. A file icebath did not write is left out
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

// What the name of a dump says: icebath-<time>-<process>-<trigger>
func parseDump(base string) *Dump {
	dump := &Dump{}
	parts := strings.Split(strings.TrimPrefix(base, dumpPrefix), "-")
	if n := len(parts); n >= 2 {
		dump.Trigger = Trigger(parts[n-1])
		dump.PID, _ = strconv.Atoi(parts[n-2])
	}
	return dump
}

// Deletes the oldest files of the dumps of the folder until what is left fits Dump space, the newest dump always kept and every file
// icebath did not write left alone. A file that does not go is passed over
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

// Memory facts written beside a heap profile: the numbers that explain a dump, even one whose profile could not be written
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
	// When they were gathered
	at time.Time
}

// Gathers the memory facts of the process for a dump, with the signs of a leak its numbers show
func (d *Diagnostics) facts(trigger Trigger) memoryFacts {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	s, l, self, now := measured(), d.Levels(), proc.ReadSelf(), time.Now()
	f := memoryFacts{Timestamp: now.UTC().Format("2006-01-02T15:04:05.000Z"), Trigger: trigger, Version: cmp.Or(install.Running().Shown(), "dev"),
		Platform: runtime.GOOS + "/" + runtime.GOARCH, GoVersion: runtime.Version(), PID: os.Getpid(),
		UptimeSeconds: now.Sub(d.started).Seconds(), Goroutines: runtime.NumGoroutine(), SmapsRollup: smapsRollup(), at: now}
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
		leaks = append(leaks, fmt.Sprintf("%d goroutines, which may be goroutines that never end", f.Goroutines))
	}
	// Only memory no file backs is compared, as the pages of the program itself are resident without being held
	if held := int64(stats.Sys - stats.HeapReleased); self.Anonymous > held && uint64(self.Anonymous-held) > stats.HeapAlloc {
		leaks = append(leaks, "More memory outside the Go runtime than in its heap, which may be held by mappings or by C code")
	}
	if sustained {
		leaks = append(leaks, fmt.Sprintf("Memory grows by %.1f MB an hour", f.MemoryGrowthRate.MBPerHour))
	}
	if f.OpenFileDescriptors > 500 {
		leaks = append(leaks, fmt.Sprintf("%d files and connections open, which may be ones never closed", f.OpenFileDescriptors))
	}
	f.Analysis.PotentialLeaks = leaks
	f.Analysis.Recommendation = "Nothing points to a leak. The heap profile shows what holds the memory."
	if len(leaks) > 0 {
		f.Analysis.Recommendation = fmt.Sprintf("%d possible leaks, listed above. The heap profile shows where the memory is used.", len(leaks))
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
