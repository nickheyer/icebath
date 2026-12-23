package skills

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// agentCreated is the scan source identifier for agent-authored skills.
const agentCreated = "agent-created"

// FindingKey uniquely identifies a scan finding by file, rule, severity, and full source-line SHA-256 hash.
// Hashing the full line instead of line numbers or truncated matches prevents false negatives from line shifts or long-line edits.
type FindingKey struct{ File, PatternID, Severity, Line string }

// asciiSpace matches the whitespace characters stripped by Python's bytes.strip.
const asciiSpace = " \t\n\r\v\f"

// Keys computes FindingKey entries for findings, reading full source lines from dir when available.
func Keys(dir string, findings []Finding) []FindingKey {
	lines := map[string][][]byte{}
	keys := make([]FindingKey, len(findings))
	for i, f := range findings {
		if _, read := lines[f.File]; f.Line > 0 && !read {
			// Fall back to Match if the source file cannot be read.
			lines[f.File] = nil
			if data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f.File))); err == nil {
				lines[f.File] = splitLines(data)
			}
		}
		text := []byte(f.Match)
		if source := lines[f.File]; f.Line > 0 && f.Line <= len(source) {
			text = bytes.Trim(source[f.Line-1], asciiSpace)
		}
		sum := sha256.Sum256(text)
		keys[i] = FindingKey{File: f.File, PatternID: f.PatternID, Severity: f.Severity, Line: hex.EncodeToString(sum[:])}
	}
	return keys
}

// Introduced returns findings not accounted for by baseline occurrence counts, preserving order.
func Introduced(dir string, findings []Finding, baseline map[FindingKey]int) []Finding {
	remaining := maps.Clone(baseline)
	var out []Finding
	for i, key := range Keys(dir, findings) {
		if remaining[key] > 0 {
			remaining[key]--
			continue
		}
		out = append(out, findings[i])
	}
	return out
}

// splitLines splits data on \r\n, \r, and \n boundaries, matching the scanner's line splitter.
func splitLines(data []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '\n':
			out = append(out, data[start:i])
			start = i + 1
		case '\r':
			out = append(out, data[start:i])
			if i+1 < len(data) && data[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	return append(out, data[start:])
}

type replayKey struct{}

// replay marks a context as replaying a staged background review write after user approval.
// The mandatory security scan remains active while interactive review guards are skipped.
func replay(ctx context.Context) context.Context {
	return context.WithValue(ctx, replayKey{}, true)
}

// replaying reports whether ctx is applying a staged background review write.
func replaying(ctx context.Context) bool {
	replayed, _ := ctx.Value(replayKey{}).(bool)
	return replayed
}

// background reports whether ctx originates from a background review or a replayed review write.
func background(ctx context.Context) bool {
	return reviewing(ctx) != nil || replaying(ctx)
}

// scanScope collects target, all symlinks and hard links within dir pointing to the same destination, and dangling link targets.
// Fails on symlink loops or dangling links pointing outside dir.
func (s *Scope) scanScope(dir, target string) ([]string, error) {
	real, err := landing(target)
	if err != nil {
		return nil, err
	}
	// Nil when target does not exist yet (cannot have hard links).
	var file os.FileInfo
	if info, err := os.Stat(target); err == nil {
		file = info
	}
	target = filepath.Clean(target)
	root := filepath.Clean(dir)
	scope := []string{target}
	// Append a trailing separator so WalkDir enters dir even if dir itself is a symlink.
	err = filepath.WalkDir(root+string(filepath.Separator), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == target {
			return nil
		}
		same, err := aliases(p, real, file)
		if same {
			scope = append(scope, p)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(target); err == nil && info.Mode()&fs.ModeSymlink != 0 && !fsx.Exists(real) {
		rel, err := filepath.Rel(fsx.Resolved(root), real)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("%s links to %s outside the skill", target, real)
		}
		scope = append(scope, filepath.Join(root, rel))
	}
	return scope, nil
}

// aliases reports whether p resolves to the same destination or hard-linked file as target.
func aliases(p, real string, file os.FileInfo) (bool, error) {
	at, err := landing(p)
	if err != nil {
		return false, err
	}
	if at == real {
		return true, nil
	}
	if file == nil {
		return false, nil
	}
	info, err := os.Stat(p)
	return err == nil && os.SameFile(info, file), nil
}

// landing resolves symlinks from p to its final target path (even if dangling), returning an error on loops.
func landing(p string) (string, error) {
	p = filepath.Join(fsx.Resolved(filepath.Dir(p)), filepath.Base(p))
	seen := map[string]bool{}
	for {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			return p, nil
		}
		if seen[p] {
			return "", fmt.Errorf("symlink loop at %s", p)
		}
		seen[p] = true
		dest, err := os.Readlink(p)
		if err != nil {
			return p, nil
		}
		if !filepath.IsAbs(dest) {
			// Join directly so parent traversal after a symlink resolves like the OS.
			dest = filepath.Dir(p) + string(filepath.Separator) + dest
		}
		p = fsx.Resolved(dest)
	}
}

// scanBaseline captures pre-write findings for background writes so only newly introduced findings block the edit.
func (s *Scope) scanBaseline(ctx context.Context, dir, target string) ([]string, map[FindingKey]int, string) {
	if !background(ctx) {
		return nil, nil, ""
	}
	scope, err := s.scanScope(dir, target)
	if err != nil {
		return nil, nil, unscanned(dir, err)
	}
	verdict, err := s.registry.mustScan(ctx, s.Config, ScanRequest{Dir: dir, Source: agentCreated, Files: scope, Skill: true})
	if err != nil {
		return nil, nil, unscanned(dir, err)
	}
	baseline := map[FindingKey]int{}
	for _, key := range Keys(dir, verdict.Findings) {
		baseline[key]++
	}
	return scope, baseline, ""
}
