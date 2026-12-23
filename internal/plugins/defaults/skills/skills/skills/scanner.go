package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Source tag used when scanning local project skills; dangerous findings quarantine the skill.
const projectLocal = "project-local"

// Scan runs security checks on a requested skill directory: local project skills are quarantined
// when dangerous, agent-created writes are reverted unless allowed, and non-skill directories
// are scanned without skill-specific rules. When Baseline is provided, prior findings are
// subtracted from the verdict and report while still returned in Findings.
func (h *Hub) Scan(ctx context.Context, cfg *config.Config, req skills.ScanRequest) (skills.Verdict, error) {
	scope := h.registry.Scope(cfg, "")
	key, cache := "", ""
	if req.Source == projectLocal && req.Files == nil && req.Baseline == nil {
		digest, err := h.digestOf(req.Dir)
		if err != nil {
			return skills.Verdict{}, err
		}
		key = verdictKey(req, h.registry.ProviderKeys(cfg), digest)
		h.mu.Lock()
		verdict, ok := h.verdicts[key]
		h.mu.Unlock()
		if ok {
			return verdict, nil
		}
		cache = filepath.Join(scope.Home(), "cache", "project_skill_scans")
	}
	result, _, err := h.run(scope, nil).scan(ctx, req, "", cache)
	if err != nil {
		return skills.Verdict{}, err
	}
	verdict := judge(result, req.Dir, req.Baseline)
	// Cache the verdict only if the directory digest did not change during the scan.
	if key != "" {
		if after, err := h.digestOf(req.Dir); err == nil && key == verdictKey(req, h.registry.ProviderKeys(cfg), after) {
			h.mu.Lock()
			h.verdicts[key] = verdict
			h.mu.Unlock()
		}
	}
	return verdict, nil
}

// judge scores scan results, subtracting any matching baseline findings from the level,
// reason, and report while keeping all raw findings in the returned Verdict.
func judge(result Result, dir string, baseline map[skills.FindingKey]int) skills.Verdict {
	read := result.Findings
	if baseline != nil {
		result.Findings = skills.Introduced(dir, read, baseline)
		result.Verdict = verdictOf(result.Findings)
		result.Summary = summary(result.Skill, result.Verdict, result.Findings)
	}
	decision, reason := decide(result, false)
	if decision == "ask" {
		log.Warn().Msg("Agent-created skill blocked (dangerous findings): " + reason)
	}
	return skills.Verdict{Level: result.Verdict, Allowed: decision == "allow", Reason: reason, Report: report(result), Findings: read}
}

// verdictKey builds the cache key from source, trust, skill mode, provider key digest, resolved path, and content digest.
func verdictKey(req skills.ScanRequest, keys map[string]bool, digest string) string {
	keyed := ""
	if req.Skill {
		keyed = keysDigest(keys)
	}
	return strings.Join([]string{req.Source, req.Trust, strconv.FormatBool(req.Skill), keyed, fsx.Resolved(req.Dir), digest}, "\x00")
}

// Maximum number of directory digests cached in memory before resetting.
const digestsKept = 1024

// keptDigest caches a content digest paired with its directory fingerprint.
type keptDigest struct {
	mark, digest string
}

// digestOf returns a cached content digest when the directory fingerprint is unchanged
// and all files have settled mtimes; errors are never cached.
func (h *Hub) digestOf(dir string) (string, error) {
	mark, settled := folderMark(dir)
	h.mu.Lock()
	known, ok := h.digests[dir]
	h.mu.Unlock()
	if ok && settled && known.mark == mark {
		return known.digest, nil
	}
	digest, err := contentDigest(dir)
	if err != nil || !settled {
		return digest, err
	}
	h.mu.Lock()
	if h.digests == nil || len(h.digests) >= digestsKept {
		h.digests = map[string]keptDigest{}
	}
	h.digests[dir] = keptDigest{mark: mark, digest: digest}
	h.mu.Unlock()
	return digest, nil
}

// folderMark builds a directory state fingerprint from every path, entry type, and file version,
// and reports whether all entries have settled timestamps.
func folderMark(root string) (string, bool) {
	var b strings.Builder
	settled := true
	filepath.WalkDir(fsx.Resolved(root), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			b.WriteString(p)
			b.WriteString("\x00!\x01")
			return nil
		}
		version, still := fsx.Settled(p)
		if version == "" {
			b.WriteString(p)
			b.WriteString("\x00?\x01")
			return nil
		}
		settled = settled && still
		fmt.Fprintf(&b, "%s\x00%d\x00%s\x01", p, d.Type(), version)
		return nil
	})
	return b.String(), settled
}
