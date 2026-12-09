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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Source a skill the agent writes is scanned as
const agentCreated = "agent-created"

// A finding as the scans around a write compare it: its file, rule, severity and the digest of its whole source line, or of its match
// when it has no line. Not the line's number, which an edit above it moves, nor the match, which the scan cuts short on a long line so a
// kept start with a new end would pass. The severity counts because the scan judges a line by what is around it: a finding an edit nearby
// raises is one the write brought in
type FindingKey struct{ File, PatternID, Severity, Line string }

// Whitespace Python's bytes.strip takes off both ends of a line
const asciiSpace = " \t\n\r\v\f"

// Keys of the findings in order, each line read from the skill folder as it is now
func Keys(dir string, findings []Finding) []FindingKey {
	lines := map[string][][]byte{}
	keys := make([]FindingKey, len(findings))
	for i, f := range findings {
		if _, read := lines[f.File]; f.Line > 0 && !read {
			// A file that can't be read has no lines, so its findings key on their match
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

// The findings the write brought in, in order: each one whose key the baseline still counts takes one count and is left out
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

// Lines of a file's bytes, split where the scan splits them: at \r\n, \r and \n, the text after the last break a line of its own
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

// Context of a write a background review held for approval, applied once the user allowed it: its scan stays required as when the review
// made it, while none of the review's other guards follow it, since the user who allowed it read nothing in the review
func replay(ctx context.Context) context.Context {
	return context.WithValue(ctx, replayKey{}, true)
}

// Whether the context applies a write a background review held for approval
func replaying(ctx context.Context) bool {
	replayed, _ := ctx.Value(replayKey{}).(bool)
	return replayed
}

// Whether a write of the context has a background origin, made by a background review or held by one and applied since: its scan is
// required whatever the settings say, as nobody watched it being made
func background(ctx context.Context) bool {
	return reviewing(ctx) != nil || replaying(ctx)
}

// Files the scans before and after a write read: the target, every path in the skill that is the same file, which is a link leading where
// the write lands or a hard link of the file there, and the file a write through a dangling link makes. Every other file reads the same
// before and after, so its findings would cancel out; the structure checks still cover the whole skill. A loop of links fails it, and so
// does a dangling link leading out of the skill
func (s *Scope) scanScope(dir, target string) ([]string, error) {
	real, err := landing(target)
	if err != nil {
		return nil, err
	}
	// None for a new file, which nothing can be hard linked to yet
	var file os.FileInfo
	if info, err := os.Stat(target); err == nil {
		file = info
	}
	target = filepath.Clean(target)
	root := filepath.Clean(dir)
	scope := []string{target}
	// The separator at the end walks a skill folder that is itself a link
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
			return nil, fmt.Errorf("%s is a link to %s, which is outside the skill", target, real)
		}
		scope = append(scope, filepath.Join(root, rel))
	}
	return scope, nil
}

// Whether the path in the skill is the file a write lands on: a link leading there, or a hard link of the file there, which the stat of
// the target gives, nil for one not there yet. A loop of links is an error, which fails the scan closed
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

// Where a write to the path lands: the path with the links of its folders followed, and when it is a link, the file the link leads to,
// there or not, as a write through a dangling link makes that file. A loop of links is an error
func landing(p string) (string, error) {
	p = filepath.Join(fsx.Resolved(filepath.Dir(p)), filepath.Base(p))
	seen := map[string]bool{}
	for {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			return p, nil
		}
		if seen[p] {
			return "", fmt.Errorf("the links at %s lead round in a loop", p)
		}
		seen[p] = true
		dest, err := os.Readlink(p)
		if err != nil {
			return p, nil
		}
		if !filepath.IsAbs(dest) {
			// Joined as written, so a .. after a link in it leads where the system leads it
			dest = filepath.Dir(p) + string(filepath.Separator) + dest
		}
		p = fsx.Resolved(dest)
	}
}

// Findings the files a write reaches hold before it, for a write of a background origin, so only the findings the write brings in block
// it: a skill may carry findings nobody wrote now, as a bundled skill with flagged examples does. The files both scans read, and the count
// of each finding's key. Nothing outside a background origin, where the scan after the write reads the whole skill. When the scan can't
// finish or there is no guard to scan with, the refusal that keeps the write from happening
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
